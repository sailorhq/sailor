package api_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sailorhq/sailor/internal/api"
	"github.com/sailorhq/sailor/internal/api/handlertest"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/pkg/vault"
	jose "gopkg.in/go-jose/go-jose.v2"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const fakeOIDCKeyID = "test-key"

type fakeOIDCProvider struct {
	srv               *httptest.Server
	priv              *rsa.PrivateKey
	respondingIDToken string
	lastCodeVerifier  string
	lastClientSecret  string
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
		_ = r.ParseForm()
		p.lastCodeVerifier = r.FormValue("code_verifier")
		if _, secret, ok := r.BasicAuth(); ok {
			p.lastClientSecret = secret
		} else {
			p.lastClientSecret = r.FormValue("client_secret")
		}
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

func (p *fakeOIDCProvider) setIDToken(t *testing.T, clientID, email string, extra map[string]any) {
	t.Helper()
	claims := jwt.MapClaims{
		"iss":            p.srv.URL,
		"aud":            clientID,
		"sub":            "idp-" + email,
		"email":          email,
		"email_verified": true,
		"iat":            time.Now().Unix(),
		"exp":            time.Now().Add(time.Hour).Unix(),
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

const (
	fakeOIDCClientID     = "sailor-test-client"
	fakeOIDCClientSecret = "sailor-test-client-secret"
)

func seedOIDCSettings(t *testing.T, c *handlertest.TestCore, issuerURL string) {
	t.Helper()
	sealedSecret, err := vault.SealScoped(handlertest.TestMasterKey(), "settings:oidc", []byte(fakeOIDCClientSecret))
	require.NoError(t, err)

	c.SeedSettings(t, store.InstanceSettings{
		InstanceID: handlertest.TestInstanceID,
		HostURL:    handlertest.TestHostURL,
		Raw: map[string]any{
			"oidc": map[string]any{
				"client_id":     fakeOIDCClientID,
				"client_secret": string(sealedSecret),
				"issuer_url":    issuerURL,
				"redirect_url":  "https://console.example.com/callback",
				"scopes":        []string{"openid", "email"},
			},
		},
	})
}

func initiateOIDC(t *testing.T, c *handlertest.TestCore, rawQuery string) (state, codeChallenge, stateCookie string, status int, loc string) {
	t.Helper()
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(http.MethodGet)
	uri := "/api/v1/auth/oidc"
	if rawQuery != "" {
		uri += "?" + rawQuery
	}
	ctx.Request.SetRequestURI(uri)
	c.AuthOIDCHandler(ctx)

	status = ctx.Response.StatusCode()
	loc = string(ctx.Response.Header.Peek("Location"))
	if status != http.StatusFound {
		return "", "", "", status, loc
	}

	u, err := url.Parse(loc)
	require.NoError(t, err)
	state = u.Query().Get("state")
	codeChallenge = u.Query().Get("code_challenge")

	cookie := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(cookie)
	cookie.SetKey("__sailor_oidc_state")
	require.True(t, ctx.Response.Header.Cookie(cookie), "AuthOIDCHandler must set __sailor_oidc_state cookie")
	stateCookie = string(cookie.Value())
	return state, codeChallenge, stateCookie, status, loc
}

func ctxOIDCCallback(state, code, errMsg, stateCookie string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(http.MethodGet)
	q := url.Values{}
	if state != "" {
		q.Set("state", state)
	}
	if code != "" {
		q.Set("code", code)
	}
	if errMsg != "" {
		q.Set("error", errMsg)
	}
	ctx.Request.SetRequestURI("/api/v1/auth/callback?" + q.Encode())
	if stateCookie != "" {
		ctx.Request.Header.SetCookie("__sailor_oidc_state", stateCookie)
	}
	return ctx
}

// ---------------------------------------------------------------------------
// AuthOIDCHandler
// ---------------------------------------------------------------------------

func TestAuthOIDC_InvalidCLIPortRejected(t *testing.T) {
	c := handlertest.NewCore(t)

	_, _, _, status, _ := initiateOIDC(t, c, "cli_port=80&cli_state=abc")
	assert.Equal(t, 400, status, "privileged ports must be rejected")

	_, _, _, status2, _ := initiateOIDC(t, c, "cli_port=45000")
	assert.Equal(t, 400, status2, "cli_state is required when cli_port is provided")
}

func TestAuthOIDC_SettingsWithoutAnOIDCBlockIsNotFound(t *testing.T) {
	c := handlertest.NewCore(t)
	c.SeedSettings(t, store.InstanceSettings{
		InstanceID: handlertest.TestInstanceID,
		HostURL:    handlertest.TestHostURL,
	})

	_, _, _, status, _ := initiateOIDC(t, c, "")
	assert.Equal(t, 404, status)
}

func TestAuthOIDC_SetsSignedStateCookieAndPKCEChallenge(t *testing.T) {
	c := handlertest.NewCore(t)
	provider := newFakeOIDCProvider(t)
	seedOIDCSettings(t, c, provider.srv.URL)

	state, challenge, stateCookie, status, loc := initiateOIDC(t, c, "")
	require.Equal(t, 302, status)
	assert.Contains(t, loc, provider.srv.URL+"/authorize")
	assert.Contains(t, loc, "code_challenge_method=S256")
	assert.NotEmpty(t, state)
	assert.NotEmpty(t, challenge)
	assert.NotEmpty(t, stateCookie)
}

// ---------------------------------------------------------------------------
// AuthCallbackHandler
// ---------------------------------------------------------------------------

func TestAuthCallback_MissingOrForgedStateCookieIsRejected(t *testing.T) {
	c := handlertest.NewCore(t)
	provider := newFakeOIDCProvider(t)
	seedOIDCSettings(t, c, provider.srv.URL)

	// Missing state query param -> 400.
	ctx := ctxOIDCCallback("", "a-code", "", "")
	c.AuthCallbackHandler(ctx)
	assert.Equal(t, 400, ctx.Response.StatusCode())

	// Missing cookie -> 403 (anti-CSRF).
	ctxNoCookie := ctxOIDCCallback("some-state", "a-code", "", "")
	c.AuthCallbackHandler(ctxNoCookie)
	assert.Equal(t, 403, ctxNoCookie.Response.StatusCode())

	// Valid cookie, mismatched query state -> 403.
	_, _, stateCookie, status, _ := initiateOIDC(t, c, "")
	require.Equal(t, 302, status)
	ctxMismatch := ctxOIDCCallback("attacker-state", "a-code", "", stateCookie)
	c.AuthCallbackHandler(ctxMismatch)
	assert.Equal(t, 403, ctxMismatch.Response.StatusCode())

	// Tampered cookie signature -> 403.
	ctxTampered := ctxOIDCCallback("some-state", "a-code", "", stateCookie+"tampered")
	c.AuthCallbackHandler(ctxTampered)
	assert.Equal(t, 403, ctxTampered.Response.StatusCode())
}

func TestAuthCallback_ProviderErrorIsSurfacedAsBadRequest(t *testing.T) {
	c := handlertest.NewCore(t)
	provider := newFakeOIDCProvider(t)
	seedOIDCSettings(t, c, provider.srv.URL)

	ctx := ctxOIDCCallback("s", "", "access_denied", "")
	c.AuthCallbackHandler(ctx)
	assert.Equal(t, 400, ctx.Response.StatusCode())
}

func TestAuthCallback_BrowserFlowMintsOpaqueTokenVerifiesPKCEAndProvisionsBareUser(t *testing.T) {
	c := handlertest.NewCore(t)
	provider := newFakeOIDCProvider(t)
	seedOIDCSettings(t, c, provider.srv.URL)
	provider.setIDToken(t, fakeOIDCClientID, "new.hire@sailor.local", nil)

	state, challenge, stateCookie, status, _ := initiateOIDC(t, c, "")
	require.Equal(t, 302, status)

	ctx := ctxOIDCCallback(state, "a-code", "", stateCookie)
	c.AuthCallbackHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	// Verify PKCE S256 verifier sent to token endpoint matches the challenge.
	require.NotEmpty(t, provider.lastCodeVerifier)
	sum := sha256.Sum256([]byte(provider.lastCodeVerifier))
	assert.Equal(t, challenge, base64.RawURLEncoding.EncodeToString(sum[:]))
	assert.Equal(t, fakeOIDCClientSecret, provider.lastClientSecret,
		"sealed client_secret must be unsealed before calling the IdP token endpoint")

	// New user has zero grants.
	u := c.ReadUser(t, "new.hire@sailor.local")
	assert.Empty(t, u.Roles)
	assert.Empty(t, u.Permissions)
	assert.Empty(t, u.AllowedApps)

	// Browser cookie holds an opaque user token whose hash is in auth_token.
	cookie := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(cookie)
	cookie.SetKey("__sailor_token")
	require.True(t, ctx.Response.Header.Cookie(cookie))
	rawToken := string(cookie.Value())
	assert.True(t, strings.HasPrefix(rawToken, api.TokenPrefixUser))

	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		tok, err := tx.GetAuthTokenByHash(api.HashToken(rawToken))
		require.NoError(t, err)
		assert.Equal(t, "new.hire@sailor.local", tok.UserEmail)
		assert.Equal(t, store.AuthTokenUser, tok.Kind)
		return nil
	}))
}

func TestAuthCallback_CLILoopbackRedirectsToLocalhostWithOpaqueToken(t *testing.T) {
	c := handlertest.NewCore(t)
	provider := newFakeOIDCProvider(t)
	seedOIDCSettings(t, c, provider.srv.URL)
	c.SeedUser(t, "cli.dev@sailor.local", []string{"user"}, []string{"deploy"}, []string{"*"})
	provider.setIDToken(t, fakeOIDCClientID, "cli.dev@sailor.local", nil)

	state, _, stateCookie, status, _ := initiateOIDC(t, c, "cli_port=54321&cli_state=nonce-xyz")
	require.Equal(t, 302, status)

	ctx := ctxOIDCCallback(state, "a-code", "", stateCookie)
	c.AuthCallbackHandler(ctx)
	require.Equal(t, 302, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	loc := string(ctx.Response.Header.Peek("Location"))
	u, err := url.Parse(loc)
	require.NoError(t, err)
	assert.Equal(t, "http", u.Scheme)
	assert.Equal(t, "127.0.0.1:54321", u.Host)
	assert.Equal(t, "/callback", u.Path)
	assert.Equal(t, "nonce-xyz", u.Query().Get("state"))
	assert.True(t, strings.HasPrefix(u.Query().Get("token"), api.TokenPrefixUser))
	assert.NotEmpty(t, u.Query().Get("expires_at"))

	// Existing user grants must remain intact.
	usr := c.ReadUser(t, "cli.dev@sailor.local")
	assert.Equal(t, []string{"user"}, usr.Roles)
	assert.Equal(t, []string{"deploy"}, usr.Permissions)
}

func TestAuthCallback_UnverifiedEmailIsRejected(t *testing.T) {
	c := handlertest.NewCore(t)
	provider := newFakeOIDCProvider(t)
	seedOIDCSettings(t, c, provider.srv.URL)
	provider.setIDToken(t, fakeOIDCClientID, "unverified@sailor.local", map[string]any{
		"email_verified": false,
	})

	state, _, stateCookie, status, _ := initiateOIDC(t, c, "")
	require.Equal(t, 302, status)

	ctx := ctxOIDCCallback(state, "a-code", "", stateCookie)
	c.AuthCallbackHandler(ctx)
	assert.Equal(t, 403, ctx.Response.StatusCode())
}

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

	state, _, stateCookie, status, _ := initiateOIDC(t, c, "")
	require.Equal(t, 302, status)

	ctx := ctxOIDCCallback(state, "a-code", "", stateCookie)
	c.AuthCallbackHandler(ctx)
	assert.Equal(t, 500, ctx.Response.StatusCode())
}
