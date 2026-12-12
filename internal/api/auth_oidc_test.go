package api_test

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sailorhq/sailor/internal/api/handlertest"
	"github.com/sailorhq/sailor/internal/store"
	jose "gopkg.in/go-jose/go-jose.v2"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// ---------------------------------------------------------------------------
// A fake identity provider.
//
// go-oidc's Verifier insists on an RS256-family signature validated against a
// real JWKS document, and its Provider insists the discovery document's own
// "issuer" field matches the URL it was fetched from -- there is no way to
// exercise AuthCallbackHandler's happy path without standing up something
// that satisfies both, so this is a minimal but genuine OIDC provider, not a
// stub that assumes the client's behaviour.
// ---------------------------------------------------------------------------

const fakeOIDCKeyID = "test-key"

type fakeOIDCProvider struct {
	srv  *httptest.Server
	priv *rsa.PrivateKey

	// respondingIDToken is what /token hands back as "id_token". Set per
	// test via setIDToken, right before the callback is driven, so each
	// test controls exactly what claims the "provider" asserts.
	respondingIDToken string
}

func newFakeOIDCProvider(t *testing.T) *fakeOIDCProvider {
	t.Helper()

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	p := &fakeOIDCProvider{priv: priv}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 p.srv.URL,
			"authorization_endpoint": p.srv.URL + "/authorize",
			"token_endpoint":         p.srv.URL + "/token",
			"jwks_uri":               p.srv.URL + "/keys",
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
			Key: &priv.PublicKey, KeyID: fakeOIDCKeyID, Algorithm: "RS256", Use: "sig",
		}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "fake-access-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     p.respondingIDToken,
		})
	})

	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

// setIDToken signs a fresh ID token as this provider would for email,
// folding in any extra claims a test wants to assert the handler preserves
// or overrides.
func (p *fakeOIDCProvider) setIDToken(t *testing.T, clientID, email string, extra map[string]any) {
	t.Helper()
	claims := jwt.MapClaims{
		"iss":   p.srv.URL,
		"aud":   clientID,
		"sub":   "idp-" + email,
		"email": email,
		"iat":   time.Now().Unix(),
		"exp":   time.Now().Add(time.Hour).Unix(),
	}
	for k, v := range extra {
		claims[k] = v
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = fakeOIDCKeyID
	signed, err := tok.SignedString(p.priv)
	require.NoError(t, err)
	p.respondingIDToken = signed
}

// ---------------------------------------------------------------------------
// Test fixtures
// ---------------------------------------------------------------------------

const (
	fakeOIDCClientID     = "sailor-test-client"
	fakeOIDCClientSecret = "sailor-test-client-secret"
)

func seedOIDCSettings(t *testing.T, c *handlertest.TestCore, issuerURL string) {
	t.Helper()
	c.SeedSettings(t, store.InstanceSettings{
		AccessKey: handlertest.TestAccessKey,
		SecretKey: handlertest.TestSecretKey,
		TokenKey:  handlertest.TestTokenKey,
		HostURL:   handlertest.TestHostURL,
		Raw: map[string]any{
			"oidc": map[string]any{
				"client_id":     fakeOIDCClientID,
				"client_secret": fakeOIDCClientSecret,
				"issuer_url":    issuerURL,
				"redirect_url":  "https://console.example.com/callback",
				"scopes":        []string{"openid", "email"},
			},
		},
	})
}

func ctxOIDCInitiate(fp string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(http.MethodGet)
	uri := "/api/v1/auth/oidc"
	if fp != "" {
		uri += "?fp=" + fp
	}
	ctx.Request.SetRequestURI(uri)
	return ctx
}

func ctxOIDCCallback(state, code, errMsg string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(http.MethodGet)
	uri := "/api/v1/auth/callback?"
	if state != "" {
		uri += "state=" + state + "&"
	}
	if code != "" {
		uri += "code=" + code + "&"
	}
	if errMsg != "" {
		uri += "error=" + errMsg
	}
	ctx.Request.SetRequestURI(uri)
	return ctx
}

// ---------------------------------------------------------------------------
// AuthOIDCHandler
// ---------------------------------------------------------------------------

func TestAuthOIDC_MissingFingerprintIsAnInternalServerError(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := ctxOIDCInitiate("")
	c.AuthOIDCHandler(ctx)

	// v0's own status code for this branch, preserved as-is: a missing
	// caller identifier reads as a client error, but the recorded contract
	// is 500.
	assert.Equal(t, 500, ctx.Response.StatusCode())
}

func TestAuthOIDC_NoInstanceSettingsAtAllIsAnInternalServerError(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := ctxOIDCInitiate("fp-1")
	c.AuthOIDCHandler(ctx)

	assert.Equal(t, 500, ctx.Response.StatusCode())
}

func TestAuthOIDC_SettingsWithoutAnOIDCBlockIsNotFound(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedSettings(t, store.InstanceSettings{
		AccessKey: handlertest.TestAccessKey, SecretKey: handlertest.TestSecretKey,
		TokenKey: handlertest.TestTokenKey, HostURL: handlertest.TestHostURL,
	})

	ctx := ctxOIDCInitiate("fp-1")
	c.AuthOIDCHandler(ctx)

	assert.Equal(t, 404, ctx.Response.StatusCode())
}

// TestAuthOIDC_RedirectsToTheProviderWithTheFingerprintAsState proves the
// handler reaches all the way to a real provider's authorization endpoint,
// and that the fingerprint travels as the OAuth2 "state" parameter -- which
// is exactly what AuthCallbackHandler and GetTokenHandler both key off of
// later.
func TestAuthOIDC_RedirectsToTheProviderWithTheFingerprintAsState(t *testing.T) {
	c := handlertest.NewCore(t)
	provider := newFakeOIDCProvider(t)
	seedOIDCSettings(t, c, provider.srv.URL)

	ctx := ctxOIDCInitiate("fp-xyz")
	c.AuthOIDCHandler(ctx)

	require.Equal(t, 302, ctx.Response.StatusCode())
	loc := string(ctx.Response.Header.Peek("Location"))
	assert.Contains(t, loc, provider.srv.URL+"/authorize")
	assert.Contains(t, loc, "state=fp-xyz")
	assert.Contains(t, loc, "client_id="+fakeOIDCClientID)
}

// ---------------------------------------------------------------------------
// AuthCallbackHandler
// ---------------------------------------------------------------------------

func TestAuthCallback_MissingStateIsBadRequest(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := ctxOIDCCallback("", "a-code", "")
	c.AuthCallbackHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())
}

func TestAuthCallback_SettingsWithoutAnOIDCBlockIsNotFound(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedSettings(t, store.InstanceSettings{
		AccessKey: handlertest.TestAccessKey, SecretKey: handlertest.TestSecretKey,
		TokenKey: handlertest.TestTokenKey, HostURL: handlertest.TestHostURL,
	})

	ctx := ctxOIDCCallback("fp-1", "a-code", "")
	c.AuthCallbackHandler(ctx)

	assert.Equal(t, 404, ctx.Response.StatusCode())
}

func TestAuthCallback_ProviderErrorIsSurfacedAsBadRequest(t *testing.T) {
	c := handlertest.NewCore(t)
	provider := newFakeOIDCProvider(t)
	seedOIDCSettings(t, c, provider.srv.URL)

	ctx := ctxOIDCCallback("fp-1", "", "access_denied")
	c.AuthCallbackHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())
}

// TestAuthCallback_NewIdentityIsProvisionedWithNoGrants is the "I've never
// seen this email before" branch: v0 creates a bare user record carrying
// only the identity, never any capability -- an OIDC login alone cannot
// grant access to anything.
func TestAuthCallback_NewIdentityIsProvisionedWithNoGrants(t *testing.T) {
	c := handlertest.NewCore(t)
	provider := newFakeOIDCProvider(t)
	seedOIDCSettings(t, c, provider.srv.URL)
	provider.setIDToken(t, fakeOIDCClientID, "new.hire@sailor.local", nil)

	ctx := ctxOIDCCallback("fp-new", "a-code", "")
	c.AuthCallbackHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	u := c.ReadUser(t, "new.hire@sailor.local")
	require.NotEmpty(t, u.Token, "the session must be stashed for GET /auth/token to collect")
	assert.Equal(t, "fp-new", u.Fingerprint)
	assert.Empty(t, u.Roles)
	assert.Empty(t, u.Permissions)
	assert.Empty(t, u.AllowedApps)

	claims := handlertest.DecodeJWTPayload(t, u.Token)
	assert.Equal(t, "new.hire@sailor.local", claims["email"])
	assert.Equal(t, "sailor", claims["iss"])
	assert.Equal(t, "sailor-oidc", claims["sub"])
	assert.Equal(t, handlertest.TestAccessKey, claims["access_key"])
	assert.Equal(t, handlertest.TestSecretKey, claims["secret_key"])

	cookie := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(cookie)
	cookie.SetKey("__sailor_token")
	require.True(t, ctx.Response.Header.Cookie(cookie), "no __sailor_token cookie was set")
	assert.Equal(t, u.Token, string(cookie.Value()))
}

// TestAuthCallback_ExistingIdentityCarriesItsGrantsIntoTheNewToken is the
// opposite branch: an admin-configured user's roles/permissions/allowed_apps
// must survive an OIDC login unchanged -- the login authenticates who they
// are, it does not reset what they can do.
func TestAuthCallback_ExistingIdentityCarriesItsGrantsIntoTheNewToken(t *testing.T) {
	c := handlertest.NewCore(t)
	provider := newFakeOIDCProvider(t)
	seedOIDCSettings(t, c, provider.srv.URL)
	c.SeedUser(t, "admin@sailor.local", []string{"admin", "user"}, []string{"super:*"}, []string{"*"})
	provider.setIDToken(t, fakeOIDCClientID, "admin@sailor.local", nil)

	ctx := ctxOIDCCallback("fp-admin", "a-code", "")
	c.AuthCallbackHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	u := c.ReadUser(t, "admin@sailor.local")
	assert.Equal(t, []string{"admin", "user"}, u.Roles)
	assert.Equal(t, []string{"super:*"}, u.Permissions)
	assert.Equal(t, []string{"*"}, u.AllowedApps)

	claims := handlertest.DecodeJWTPayload(t, u.Token)
	assert.ElementsMatch(t, []any{"admin", "user"}, claims["roles"])
	assert.ElementsMatch(t, []any{"super:*"}, claims["permissions"])
}

// TestAuthCallback_MissingEmailClaimFails pins v0's behaviour for an IdP
// that was never asked for (or never returns) the email scope: sailor has
// no identity to key the user record on, so the whole callback fails closed.
func TestAuthCallback_MissingEmailClaimFails(t *testing.T) {
	c := handlertest.NewCore(t)
	provider := newFakeOIDCProvider(t)
	seedOIDCSettings(t, c, provider.srv.URL)

	claims := jwt.MapClaims{
		"iss": provider.srv.URL, "aud": fakeOIDCClientID,
		"sub": "idp-no-email", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = fakeOIDCKeyID
	signed, err := tok.SignedString(provider.priv)
	require.NoError(t, err)
	provider.respondingIDToken = signed

	ctx := ctxOIDCCallback("fp-1", "a-code", "")
	c.AuthCallbackHandler(ctx)

	assert.Equal(t, 500, ctx.Response.StatusCode())
}
