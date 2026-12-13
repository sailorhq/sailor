package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/sailorhq/sailor/internal/api"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/internal/store/memstore"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testKey(seed byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = seed + byte(i)
	}
	return k
}

func TestLoadMasterKey_FailsClosedWithoutEnvOrDevFlag(t *testing.T) {
	_, _, err := loadMasterKey("", false)
	assert.Error(t, err)
}

func TestLoadMasterKey_ParsesValidKeyAndSupportsDevInsecure(t *testing.T) {
	raw := base64.StdEncoding.EncodeToString(testKey(1))
	k, ephemeral, err := loadMasterKey(raw, false)
	require.NoError(t, err)
	assert.False(t, ephemeral)
	assert.Equal(t, testKey(1), k)

	// Invalid key must fail even if devInsecure is true.
	_, _, err = loadMasterKey("too-short", true)
	assert.Error(t, err)

	// Empty key + devInsecure generates ephemeral 32-byte key.
	ephKey, ephemeral, err := loadMasterKey("", true)
	require.NoError(t, err)
	assert.True(t, ephemeral)
	assert.Len(t, ephKey, 32)
}

func TestLoadAndVerifySettings_InitializesCanaryAndRejectsMismatch(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	defer s.Close()

	k1 := testKey(10)
	k2 := testKey(99)

	// First boot initializes InstanceID + KeyCanary.
	got, _, _, err := loadAndVerifySettings(ctx, s, envDefaults{
		masterKey: k1,
		hostURL:   "sailor.example.com",
	})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(got.InstanceID, "inst-"))
	assert.Equal(t, "sailor.example.com", got.HostURL)

	// Second boot with the same key succeeds.
	got2, _, _, err := loadAndVerifySettings(ctx, s, envDefaults{
		masterKey: k1,
		hostURL:   "sailor.example.com",
	})
	require.NoError(t, err)
	assert.Equal(t, got.InstanceID, got2.InstanceID)

	// Boot with a different master key fails closed.
	_, _, _, err = loadAndVerifySettings(ctx, s, envDefaults{
		masterKey: k2,
		hostURL:   "sailor.example.com",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "key_canary")
}

func TestLoadAndVerifySettings_RejectsUnmigratedDBWithoutCanary(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	defer s.Close()

	require.NoError(t, s.Begin(ctx, func(tx store.Tx) error {
		return tx.PutSettings(store.InstanceSettings{HostURL: "old.sailor.local"})
	}))

	_, _, _, err := loadAndVerifySettings(ctx, s, envDefaults{masterKey: testKey(1)})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sailor-migrate")
}

func TestSeedBootstrapAdmin_GeneratesRandomPasswordAndHonorsFlags(t *testing.T) {
	ctx := context.Background()

	// Disabled -> creates nothing.
	sDisabled := memstore.New()
	defer sDisabled.Close()
	require.NoError(t, seedBootstrapAdmin(ctx, sDisabled, bootstrapOpts{disable: true}, &bytes.Buffer{}))
	err := sDisabled.Begin(ctx, func(tx store.Tx) error {
		_, err := tx.GetUser(api.SuperAdminEmail)
		return err
	})
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Short explicit password -> rejected.
	sShort := memstore.New()
	defer sShort.Close()
	err = seedBootstrapAdmin(ctx, sShort, bootstrapOpts{password: "admin"}, &bytes.Buffer{})
	assert.Error(t, err)

	// Generated random password -> printed once and verifiable via Argon2id.
	sGen := memstore.New()
	defer sGen.Close()
	var buf bytes.Buffer
	require.NoError(t, seedBootstrapAdmin(ctx, sGen, bootstrapOpts{}, &buf))
	assert.Contains(t, buf.String(), "BOOTSTRAP ADMIN CREATED:")
	assert.Contains(t, buf.String(), "password=")

	var u store.User
	require.NoError(t, sGen.Begin(ctx, func(tx store.Tx) error {
		var err error
		u, err = tx.GetUser(api.SuperAdminEmail)
		return err
	}))
	assert.True(t, strings.HasPrefix(u.PasswordArgon2, "$argon2id$"))
	assert.Equal(t, [32]byte{}, u.PasswordHash)
	assert.Contains(t, u.Permissions, api.PermCreateEncrypted)
	assert.Contains(t, u.Permissions, api.PermDeployEncrypted)
	assert.Contains(t, u.Permissions, api.PermViewEncrypted)

	// Extract generated password from stderr notice and verify it matches Argon2id hash.
	idx := strings.Index(buf.String(), "password=")
	require.Greater(t, idx, 0)
	rest := buf.String()[idx+len("password="):]
	pwd := strings.Fields(rest)[0]
	assert.Len(t, pwd, 24)
	ok, err := vault.VerifyPassword(pwd, u.PasswordArgon2)
	require.NoError(t, err)
	assert.True(t, ok)

	// Second call is a no-op and prints nothing.
	buf.Reset()
	require.NoError(t, seedBootstrapAdmin(ctx, sGen, bootstrapOpts{}, &buf))
	assert.Empty(t, buf.String())
}

func TestBuildTLSConfig_RejectsHalfConfiguredTLS(t *testing.T) {
	cfg, err := buildTLSConfig("", "")
	require.NoError(t, err)
	assert.Nil(t, cfg)

	_, err = buildTLSConfig("/nonexistent/cert.pem", "")
	assert.Error(t, err)

	_, err = buildTLSConfig("", "/nonexistent/key.pem")
	assert.Error(t, err)
}

func TestResolveStoreConfig_AutoSelectsAndValidatesMongoOrPostgres(t *testing.T) {
	mapLookup := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	// Production with no env vars fails closed with clear message.
	_, err := resolveStoreConfig(mapLookup(nil), false)
	require.Error(t, err)

	// Auto-selects mongo when only SAILOR_MONGO_URI is provided.
	mongoCfg, err := resolveStoreConfig(mapLookup(map[string]string{
		"SAILOR_MONGO_URI": "mongodb://user:pass@mongo-0.mongo:27017/?replicaSet=rs0",
	}), false)
	require.NoError(t, err)
	assert.Equal(t, backendMongo, mongoCfg.backend)
	assert.Equal(t, "sailor", mongoCfg.mongoDB)

	// Auto-selects postgres when SAILOR_PG_DSN (or SAILOR_V1_PG_DSN) is provided.
	pgCfg, err := resolveStoreConfig(mapLookup(map[string]string{
		"SAILOR_PG_DSN": "postgres://u:p@pg.sailor.svc:5432/sailor?sslmode=require",
	}), false)
	require.NoError(t, err)
	assert.Equal(t, backendPostgres, pgCfg.backend)
	assert.Contains(t, pgCfg.pgDSN, "pg.sailor.svc")

	// Ambiguous (both URIs set without SAILOR_STORE_BACKEND) fails closed.
	_, err = resolveStoreConfig(mapLookup(map[string]string{
		"SAILOR_MONGO_URI": "mongodb://mongo:27017",
		"SAILOR_PG_DSN":    "postgres://pg:5432/sailor",
	}), false)
	require.Error(t, err)

	// Explicit backend without its required URI fails closed in production.
	_, err = resolveStoreConfig(mapLookup(map[string]string{
		"SAILOR_STORE_BACKEND": "mongo",
	}), false)
	require.Error(t, err)

	_, err = resolveStoreConfig(mapLookup(map[string]string{
		"SAILOR_STORE_BACKEND": "postgres",
	}), false)
	require.Error(t, err)

	// Dev insecure falls back to localhost defaults.
	devCfg, err := resolveStoreConfig(mapLookup(nil), true)
	require.NoError(t, err)
	assert.Equal(t, backendPostgres, devCfg.backend)
	assert.NotEmpty(t, devCfg.pgDSN)
}

func TestRedactConnURI_StripsCredentials(t *testing.T) {
	redacted := redactConnURI("mongodb://admin:supersecret@mongo-0.sailor.svc:27017/sailor?replicaSet=rs0")
	assert.NotContains(t, redacted, "supersecret")
	assert.NotContains(t, redacted, "admin")
	assert.Contains(t, redacted, "mongo-0.sailor.svc:27017")

	pgRedacted := redactConnURI("postgres://sailor:mysecret@pg.sailor.svc:5432/sailor?sslmode=require")
	assert.NotContains(t, pgRedacted, "mysecret")
	assert.Contains(t, pgRedacted, "pg.sailor.svc:5432")

	assert.Equal(t, "<redacted>", redactConnURI("host=localhost user=sailor password=secret dbname=sailor"))
}
