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

// cmd/sailor-v1 is the Postgres-backed v1 server: internal/api wired to a
// real pgxpool, a loaded PlugManager, and a running reconciler, with
// liveness/readiness/metrics endpoints and a graceful shutdown. This is
// what Phase 10 calls "the real binary" -- the thing a CLI or the SDK can
// be pointed at over real HTTP, as opposed to the in-process harness
// conformance_test.go drives.
//
// Still missing relative to a true cutover: TLS and a bootstrap HTTP flow
// for the very first admin (seeded directly into the store below -- see
// seedBootstrapAdmin).
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/valyala/fasthttp"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.uber.org/zap"
)

// Store backend names for SAILOR_V1_STORE_BACKEND.
const (
	backendPostgres = "postgres"
	backendMongo    = "mongo"
)

// Version is the running build, set via -ldflags "-X main.Version=...", the
// same convention cmd/sailor/main.go uses.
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
	// backend := backendMongo
	port := getenv("SAILOR_V1_PORT", ":7766")
	hostURL := getenv("SAILOR_V1_HOST_URL", "127.0.0.1"+port)

	// Cancelled on SIGINT/SIGTERM -- the one context the reconciler, the
	// plug connections and the HTTP server's shutdown all key off of.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// pgPool is non-nil only for the postgres backend -- it is what
	// reconcile.Run's leader election (pg_try_advisory_lock) needs directly,
	// since that is not abstracted behind store.Store at all. A nil pgPool
	// is this function's own signal, below, to skip starting the reconciler
	// rather than a special case store.Store itself has to know about.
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

	settings, rxSettings, consoleHosts, err := loadSettings(ctx, s, envDefaults{
		accessKey:    getenv("SAILOR_V1_ACCESS_KEY", "sailor-v1-access"),
		secretKey:    getenv("SAILOR_V1_SECRET_KEY", "sailor-v1-secret"),
		tokenKey:     getenv("SAILOR_V1_TOKEN_KEY", "sailor-v1-token"),
		hostURL:      hostURL,
		consoleHosts: splitHosts(getenv("SAILOR_V1_CONSOLE_HOSTS", "")),
	})
	if err != nil {
		log.Fatal("loading instance settings", zap.Error(err))
	}

	if err := seedBootstrapAdmin(ctx, s); err != nil {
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

	// Mirrors cmd/sailor's own handling: CORS is entirely skipped -- not even
	// an empty-passthrough wrapper -- when no console hosts are configured,
	// and wraps the whole router (every route alike) rather than being
	// per-handler.
	var handler fasthttp.RequestHandler = r.Handler
	if len(consoleHosts) > 0 {
		log.Info("enabling CORS for console hosts", zap.Strings("hosts", consoleHosts))
		handler = withCors(r.Handler, consoleHosts)
	}

	srv := &fasthttp.Server{Handler: handler}

	serveErr := make(chan error, 1)
	go func() {
		log.Info("sailor-v1 listening", zap.String("port", port), zap.String("host_url", hostURL))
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

// healthHandler is a pure liveness check: the process is up and answering
// HTTP at all. It never touches the database -- that is /ready's job -- so
// a readiness probe failing (the DB is down) never also fails liveness and
// triggers an unnecessary restart of a process that is otherwise fine.
func healthHandler(ctx *fasthttp.RequestCtx) {
	ctx.SetStatusCode(fasthttp.StatusOK)
	ctx.SetBodyString("ok")
}

// readyHandlerPG reports whether this instance can actually serve a request
// that touches storage, by pinging the pool with a bounded deadline.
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

// readyHandlerMongo is readyHandlerPG's analogue for the mongo backend --
// same contract, pinging the client instead of a pgxpool.Pool.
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

// withCors mirrors cmd/sailor/handlers/cors.go's SailorCore.WithCors exactly:
// the requesting Origin is reflected back only when it is in allowedHosts,
// and an OPTIONS preflight is always short-circuited with a bare 200 --
// including one from a disallowed origin, which gets the empty 200 without
// any CORS headers, same as v0.
func withCors(handler fasthttp.RequestHandler, allowedHosts []string) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		origin := string(ctx.Request.Header.Peek("Origin"))
		if slices.Contains(allowedHosts, origin) {
			ctx.Response.Header.Set("Access-Control-Allow-Origin", origin)
			ctx.Response.Header.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			ctx.Response.Header.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, x-token, x-user, x-pass, If-None-Match")
			ctx.Response.Header.Set("Access-Control-Expose-Headers", "x-resource-version, x-resource-encrypted, ETag")
			ctx.Response.Header.Set("Access-Control-Allow-Credentials", "true")
		}

		if string(ctx.Method()) == "OPTIONS" {
			ctx.SetStatusCode(fasthttp.StatusOK)
			return
		}

		handler(ctx)
	}
}

// splitHosts turns a comma-separated SAILOR_V1_CONSOLE_HOSTS value into a
// host list. Empty entries (a trailing comma, or the var being unset) are
// dropped.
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

// envDefaults are used only when no instance_settings row exists yet --
// the very first boot against an empty database.
type envDefaults struct {
	accessKey, secretKey, tokenKey, hostURL string
	consoleHosts                            []string
}

// loadSettings reads the instance's real settings from the store, falling
// back to env-provided defaults only when none have ever been written.
// Once a settings row exists, it is the sole source of truth -- there is no
// per-field fallback that could mask a field someone meant to configure but
// left empty.
func loadSettings(ctx context.Context, s store.Store, env envDefaults) (api.Settings, []v1.RxSetting, []string, error) {
	var (
		found    bool
		existing store.InstanceSettings
	)
	err := s.Begin(ctx, func(tx store.Tx) error {
		v, err := tx.GetSettings()
		if errors.Is(err, store.ErrNotFound) {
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
			AccessKey: env.accessKey, SecretKey: env.secretKey, TokenKey: env.tokenKey, HostURL: env.hostURL,
		}, nil, env.consoleHosts, nil
	}

	rx, err := rxSettingsFromRaw(existing.Raw)
	if err != nil {
		return api.Settings{}, nil, nil, fmt.Errorf("decoding plug settings: %w", err)
	}

	consoleHosts, err := consoleHostsFromRaw(existing.Raw)
	if err != nil {
		return api.Settings{}, nil, nil, fmt.Errorf("decoding console settings: %w", err)
	}

	return api.Settings{
		AccessKey: existing.AccessKey, SecretKey: existing.SecretKey,
		TokenKey: existing.TokenKey, HostURL: existing.HostURL,
	}, rx, consoleHosts, nil
}

// rxSettingsFromRaw recovers the typed plug list from the instance
// settings' "rxs" block, which v1 otherwise carries verbatim as untyped
// JSON (see store.InstanceSettings.Raw's doc comment).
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

// consoleHostsFromRaw recovers the CORS allow-list from the instance
// settings' "console" block, v0's SailorSetting.Console.Hosts, which v1
// otherwise carries verbatim as untyped JSON -- same technique as
// rxSettingsFromRaw, for the same reason.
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

// seedBootstrapAdmin is a stand-in for the bootstrap HTTP flow this binary
// does not have yet: v1's users are instance-global, and CreateProjectHandler
// no longer seeds a per-project admin the way v0's per-project bbolt DB did
// (see Phase 7's notes), so without this there would be no way to mint the
// very first token over HTTP at all. A no-op once the account exists.
func seedBootstrapAdmin(ctx context.Context, s store.Store) error {
	const bootstrapEmail = "admin@super.sailor"
	const bootstrapPassword = "admin"

	return s.Begin(ctx, func(tx store.Tx) error {
		if _, err := tx.GetUser(bootstrapEmail); err == nil {
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.PutUser(store.User{
			Email:        bootstrapEmail,
			Username:     "admin",
			PasswordHash: sha256.Sum256([]byte(bootstrapPassword)),
			Roles:        []string{"admin", "user"},
			Permissions: []string{
				"super:*", "create_proj", "create_res", "create_dep", "deploy",
				"view_deploy", "view_gatekeeper", "edit_gatekeeper",
				"view_setting", "edit_setting", "edit_signal", "create_encrypted",
			},
			AllowedApps: []string{"*"},
		})
	})
}
