// sailor
// Copyright (C) 2025 SailorHQ and Ashish Shekar (codekidX)

// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.

// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

// cmd/sailor is the v1 Sailor server: internal/api wired to Postgres or
// MongoDB, a loaded PlugManager, and an optional reconciler, with
// liveness/readiness/metrics endpoints, optional native TLS, and graceful
// shutdown.
package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/fasthttp/router"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sailorhq/sailor/internal/api"
	"github.com/sailorhq/sailor/internal/metrics"
	"github.com/sailorhq/sailor/internal/reconcile"
	plugsignal "github.com/sailorhq/sailor/internal/signal"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/internal/store/mongostore"
	"github.com/sailorhq/sailor/internal/store/pgstore"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/valyala/fasthttp"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.uber.org/zap"
)

// Store backend names for SAILOR_STORE_BACKEND.
const (
	backendPostgres = "postgres"
	backendMongo    = "mongo"
)

// Version is the running build, set via -ldflags "-X main.Version=...".
var Version string

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	log, _ := zap.NewDevelopment()
	defer log.Sync()

	backend := getenv("SAILOR_STORE_BACKEND", backendPostgres)
	port := getenv("SAILOR_V1_PORT", ":7766")
	hostURL := getenv("SAILOR_V1_HOST_URL", "127.0.0.1"+port)

	masterKey, ephemeral, err := loadMasterKey(
		os.Getenv("SAILOR_MASTER_KEY"),
		os.Getenv("SAILOR_V1_DEV_INSECURE") == "true",
	)
	if err != nil {
		log.Fatal("master key configuration failed", zap.Error(err))
	}
	if ephemeral {
		log.Warn("SAILOR_V1_DEV_INSECURE=true: generated ephemeral SAILOR_MASTER_KEY; encrypted data will not survive restart")
	}

	tlsCfg, err := buildTLSConfig(os.Getenv("SAILOR_V1_TLS_CERT"), os.Getenv("SAILOR_V1_TLS_KEY"))
	if err != nil {
		log.Fatal("TLS configuration failed", zap.Error(err))
	}

	// Cancelled on SIGINT/SIGTERM -- the one context the reconciler, the
	// plug connections and the HTTP server's shutdown all key off of.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var (
		s      store.Store
		pgPool *pgxpool.Pool
		ready  fasthttp.RequestHandler
	)

	switch backend {
	case backendPostgres:
		dsn := getenv("SAILOR_V1_PG_DSN", "postgres://sailor:sailor@localhost:5433/sailor?sslmode=disable")
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			log.Fatal("connecting to postgres", zap.Error(err))
		}
		defer pool.Close()
		if err := pool.Ping(ctx); err != nil {
			log.Fatal("postgres not reachable", zap.Error(err), zap.String("dsn", dsn))
		}
		if err := pgstore.Migrate(ctx, pool); err != nil {
			log.Fatal("applying schema", zap.Error(err))
		}
		s, pgPool, ready = pgstore.New(pool), pool, readyHandlerPG(pool)

	case backendMongo:
		uri := getenv("SAILOR_MONGO_URI", "mongodb://localhost:27018/?replicaSet=rs0&directConnection=true")
		dbName := getenv("SAILOR_MONGO_DB", "sailor")
		client, err := mongo.Connect(mongostore.ClientOptions(uri))
		if err != nil {
			log.Fatal("connecting to mongodb", zap.Error(err))
		}
		defer func() { _ = client.Disconnect(context.Background()) }()
		pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = client.Ping(pingCtx, nil)
		cancel()
		if err != nil {
			log.Fatal("mongodb not reachable", zap.Error(err), zap.String("uri", uri))
		}
		db := client.Database(dbName)
		if report, err := mongostore.ConnectionPrivileges(ctx, db); err != nil {
			log.Warn("reading mongodb connection privileges", zap.Error(err))
		} else {
			log.Info("mongodb connection privileges",
				zap.String("database", dbName),
				zap.Strings("users", report.Users),
				zap.Any("privileges", report.Privileges),
				zap.Bool("can_create_index", report.CanCreateIndex),
			)
			if !report.CanCreateIndex {
				log.Warn("connection cannot create indexes on target database; Migrate will fail",
					zap.String("database", dbName))
			}
		}
		if err := mongostore.Migrate(ctx, db); err != nil {
			log.Fatal("applying schema", zap.Error(err))
		}
		s, ready = mongostore.New(db), readyHandlerMongo(client)

	default:
		log.Fatal("unknown SAILOR_STORE_BACKEND", zap.String("backend", backend))
	}

	settings, rxSettings, consoleHosts, err := loadAndVerifySettings(ctx, s, envDefaults{
		masterKey:    masterKey,
		hostURL:      hostURL,
		consoleHosts: splitHosts(getenv("SAILOR_V1_CONSOLE_HOSTS", "")),
	})
	if err != nil {
		log.Fatal("loading instance settings", zap.Error(err))
	}

	if err := seedBootstrapAdmin(ctx, s, bootstrapOpts{
		disable:  os.Getenv("SAILOR_V1_DISABLE_BOOTSTRAP_ADMIN") == "true",
		password: os.Getenv("SAILOR_V1_BOOTSTRAP_ADMIN_PASSWORD"),
	}, os.Stderr); err != nil {
		log.Fatal("seeding bootstrap admin", zap.Error(err))
	}

	plugs := plugsignal.NewPlugManager(log)
	plugs.Load(ctx, rxSettings)
	defer plugs.Close()
	log.Info("plugs loaded", zap.Strings("names", plugs.Names()))

	core := api.New(s, log).WithSettings(settings).WithPlugManager(plugs).WithVersion(Version)

	reg := metrics.NewRegistry()
	reg.Gauge("sailor_up", "1 if the process is serving").Set(1)
	reg.Gauge("sailor_plugs_loaded", "number of plugs currently loaded").Set(float64(len(plugs.Names())))
	ticks := reg.Counter("sailor_reconcile_ticks_total", "total reconciler ticks run by this process")

	if pgPool != nil {
		reconciler := &reconcile.Reconciler{
			Store: s, Observer: plugs, Breaker: reconcile.NewBreaker(), Log: log,
			OnTick: ticks.Inc,
		}
		go reconcile.Run(ctx, pgPool, reconciler, reconcile.DefaultLoopConfig())
	} else {
		log.Warn("reconciler not started: leader election (pg_try_advisory_lock) is Postgres-only",
			zap.String("backend", backend))
	}

	r := router.New()
	core.RegisterRoutes(r.Group("/api/v1"))
	r.GET("/health", healthHandler)
	r.GET("/ready", ready)
	r.GET("/metrics", metricsHandler(reg))

	var handler fasthttp.RequestHandler = r.Handler
	if len(consoleHosts) > 0 {
		log.Info("enabling CORS for console hosts", zap.Strings("hosts", consoleHosts))
		handler = withCors(r.Handler, consoleHosts)
	}

	srv := &fasthttp.Server{Handler: handler}

	serveErr := make(chan error, 1)
	go func() {
		if tlsCfg != nil {
			ln, err := net.Listen("tcp", port)
			if err != nil {
				serveErr <- err
				return
			}
			tlsLn := tls.NewListener(ln, tlsCfg)
			log.Info("sailor listening (TLS 1.2+)", zap.String("port", port), zap.String("host_url", hostURL))
			serveErr <- srv.Serve(tlsLn)
			return
		}
		log.Info("sailor listening", zap.String("port", port), zap.String("host_url", hostURL))
		serveErr <- srv.ListenAndServe(port)
	}()

	select {
	case err := <-serveErr:
		if err != nil {
			log.Error("server stopped unexpectedly", zap.Error(err))
		}
	case <-ctx.Done():
		log.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.ShutdownWithContext(shutdownCtx); err != nil {
			log.Error("graceful shutdown did not complete cleanly", zap.Error(err))
		}
	}
}

// loadMasterKey parses SAILOR_MASTER_KEY or, only when devInsecure is true,
// generates an ephemeral 32-byte key for local development.
func loadMasterKey(raw string, devInsecure bool) (key []byte, ephemeral bool, err error) {
	if strings.TrimSpace(raw) != "" {
		k, err := vault.ParseMasterKey(raw)
		if err != nil {
			return nil, false, fmt.Errorf("invalid SAILOR_MASTER_KEY: %w", err)
		}
		return k, false, nil
	}
	if devInsecure {
		k, err := vault.GenerateMasterKey()
		if err != nil {
			return nil, false, err
		}
		return k, true, nil
	}
	return nil, false, errors.New("SAILOR_MASTER_KEY is required (32-byte base64 or 64-hex key); set SAILOR_V1_DEV_INSECURE=true only for local dev")
}

// buildTLSConfig builds a TLS 1.2+ config when both certFile and keyFile are
// set, returns nil when neither is set, and fails closed if only one is set.
func buildTLSConfig(certFile, keyFile string) (*tls.Config, error) {
	if certFile == "" && keyFile == "" {
		return nil, nil
	}
	if certFile == "" || keyFile == "" {
		return nil, errors.New("both SAILOR_V1_TLS_CERT and SAILOR_V1_TLS_KEY must be set to enable TLS")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("loading TLS keypair: %w", err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}, nil
}

func healthHandler(ctx *fasthttp.RequestCtx) {
	ctx.SetStatusCode(fasthttp.StatusOK)
	ctx.SetBodyString("ok")
}

func readyHandlerPG(pool *pgxpool.Pool) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := pool.Ping(pingCtx); err != nil {
			ctx.SetStatusCode(fasthttp.StatusServiceUnavailable)
			ctx.SetBodyString("not ready: " + err.Error())
			return
		}
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetBodyString("ready")
	}
}

func readyHandlerMongo(client *mongo.Client) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := client.Ping(pingCtx, nil); err != nil {
			ctx.SetStatusCode(fasthttp.StatusServiceUnavailable)
			ctx.SetBodyString("not ready: " + err.Error())
			return
		}
		ctx.SetStatusCode(fasthttp.StatusOK)
		ctx.SetBodyString("ready")
	}
}

func metricsHandler(reg *metrics.Registry) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		ctx.Response.Header.Set("Content-Type", "text/plain; version=0.0.4")
		_ = reg.WriteText(ctx)
	}
}

func withCors(handler fasthttp.RequestHandler, allowedHosts []string) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		origin := string(ctx.Request.Header.Peek("Origin"))
		if slices.Contains(allowedHosts, origin) {
			ctx.Response.Header.Set("Access-Control-Allow-Origin", origin)
			ctx.Response.Header.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			ctx.Response.Header.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, x-token, x-user, x-pass, x-old-pass, X-Sailor-Decrypt, If-None-Match")
			ctx.Response.Header.Set("Access-Control-Expose-Headers", "x-resource-version, x-resource-encrypted, x-resource-decrypted, ETag")
			ctx.Response.Header.Set("Access-Control-Allow-Credentials", "true")
		}

		if string(ctx.Method()) == "OPTIONS" {
			ctx.SetStatusCode(fasthttp.StatusOK)
			return
		}

		handler(ctx)
	}
}

func splitHosts(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, h := range strings.Split(s, ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}

type envDefaults struct {
	masterKey    []byte
	hostURL      string
	consoleHosts []string
}

// loadAndVerifySettings reads instance_settings from the store and verifies
// that SAILOR_MASTER_KEY matches the persisted key_canary. On a brand-new empty
// database it initializes {InstanceID, KeyCanary, HostURL}.
func loadAndVerifySettings(ctx context.Context, s store.Store, env envDefaults) (api.Settings, []v1.RxSetting, []string, error) {
	canary := vault.MasterKeyCanary(env.masterKey)

	var (
		found    bool
		existing store.InstanceSettings
	)
	err := s.Begin(ctx, func(tx store.Tx) error {
		v, err := tx.GetSettings()
		if errors.Is(err, store.ErrNotFound) {
			instID, err := randomHexID("inst", 12)
			if err != nil {
				return err
			}
			initial := store.InstanceSettings{
				InstanceID: instID,
				KeyCanary:  canary,
				HostURL:    env.hostURL,
			}
			if err := tx.PutSettings(initial); err != nil {
				return err
			}
			existing = initial
			return nil
		}
		if err != nil {
			return err
		}
		existing, found = v, true
		return nil
	})
	if err != nil {
		return api.Settings{}, nil, nil, err
	}

	if !found {
		return api.Settings{
			MasterKey:  env.masterKey,
			InstanceID: existing.InstanceID,
			HostURL:    existing.HostURL,
		}, nil, env.consoleHosts, nil
	}

	if existing.KeyCanary == "" {
		return api.Settings{}, nil, nil, errors.New("instance_settings is missing key_canary (database has not been migrated to Ideal v1; run sailor-migrate first)")
	}
	if subtle.ConstantTimeCompare([]byte(existing.KeyCanary), []byte(canary)) != 1 {
		return api.Settings{}, nil, nil, errors.New("SAILOR_MASTER_KEY does not match database key_canary")
	}

	rx, err := rxSettingsFromRaw(existing.Raw)
	if err != nil {
		return api.Settings{}, nil, nil, fmt.Errorf("decoding plug settings: %w", err)
	}

	consoleHosts, err := consoleHostsFromRaw(existing.Raw)
	if err != nil {
		return api.Settings{}, nil, nil, fmt.Errorf("decoding console settings: %w", err)
	}
	if len(consoleHosts) == 0 {
		consoleHosts = env.consoleHosts
	}

	effectiveHostURL := existing.HostURL
	if effectiveHostURL == "" {
		effectiveHostURL = env.hostURL
	}

	return api.Settings{
		MasterKey:  env.masterKey,
		InstanceID: existing.InstanceID,
		HostURL:    effectiveHostURL,
	}, rx, consoleHosts, nil
}

func rxSettingsFromRaw(raw map[string]any) ([]v1.RxSetting, error) {
	v, ok := raw["rxs"]
	if !ok || v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out []v1.RxSetting
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func consoleHostsFromRaw(raw map[string]any) ([]string, error) {
	v, ok := raw["console"]
	if !ok || v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out struct {
		Hosts []string `json:"hosts"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out.Hosts, nil
}

type bootstrapOpts struct {
	disable  bool
	password string
}

const minBootstrapPasswordLen = 12

// seedBootstrapAdmin creates admin@super.sailor on a brand-new database using
// either SAILOR_V1_BOOTSTRAP_ADMIN_PASSWORD (min 12 chars) or a generated
// 24-character random password printed once to errOut, stored as an Argon2id
// hash. A no-op when SAILOR_V1_DISABLE_BOOTSTRAP_ADMIN=true or when the account
// already exists.
func seedBootstrapAdmin(ctx context.Context, s store.Store, opts bootstrapOpts, errOut io.Writer) error {
	if opts.disable {
		return nil
	}

	const bootstrapEmail = api.SuperAdminEmail

	var generated string
	err := s.Begin(ctx, func(tx store.Tx) error {
		if _, err := tx.GetUser(bootstrapEmail); err == nil {
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}

		pwd := opts.password
		if pwd != "" {
			if len(pwd) < minBootstrapPasswordLen {
				return fmt.Errorf("SAILOR_V1_BOOTSTRAP_ADMIN_PASSWORD must be at least %d characters", minBootstrapPasswordLen)
			}
		} else {
			var err error
			pwd, err = randomPassword(24)
			if err != nil {
				return err
			}
			generated = pwd
		}

		argonHash, err := vault.HashPassword(pwd)
		if err != nil {
			return err
		}

		return tx.PutUser(store.User{
			Email:          bootstrapEmail,
			Username:       "admin",
			PasswordArgon2: argonHash,
			Roles:          []string{api.RoleAdmin, api.RoleUser},
			Permissions: []string{
				api.PermSuperAdmin, api.PermCreateProject, api.PermCreateResource,
				api.PermCreateDeployment, api.PermDeploy, api.PermViewDeploy,
				api.PermViewGatekeeper, api.PermEditGatekeeper, api.PermViewSetting,
				api.PermEditSetting, api.PermEditSignal,
				api.PermCreateEncrypted, api.PermDeployEncrypted, api.PermViewEncrypted,
			},
			AllowedApps: []string{"*"},
		})
	})
	if err != nil {
		return err
	}

	if generated != "" && errOut != nil {
		fmt.Fprintf(errOut, "BOOTSTRAP ADMIN CREATED: email=%s password=%s (printed once; store securely and rotate)\n", bootstrapEmail, generated)
	}
	return nil
}

func randomHexID(prefix string, nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(b), nil
}

const pwdCharset = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!@#$%^&*-_"

func randomPassword(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = pwdCharset[int(b[i])%len(pwdCharset)]
	}
	return string(b), nil
}
