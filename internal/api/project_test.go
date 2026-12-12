package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/sailorhq/sailor/internal/api/handlertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Project creation
// ---------------------------------------------------------------------------

func TestCreateProject_ReturnsKeyURIAndADefaultAppToken(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxProject(t, http.MethodPut, "payments", "checkout", nil)
	c.CreateProjectHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Key       string `json:"key"`
		SailorURI string `json:"sailor_uri"`
		AppToken  *struct {
			ID    string `json:"id"`
			Note  string `json:"note"`
			Token string `json:"token"`
		} `json:"app_token"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	assert.Equal(t, "payments_checkout", out.Key)
	require.NotNil(t, out.AppToken, "creating a project mints a default token")
	assert.Equal(t, "default token created with project", out.AppToken.Note,
		"the note is recorded in the vector, so its wording is contractual")
	assert.NotEmpty(t, out.AppToken.Token)
	assert.True(t, strings.HasPrefix(out.AppToken.ID, "apptok-"),
		"the id doubles as the JWT jti and the revocation key")
}

// TestCreateProject_SailorURIEmbedsTheInstanceCredentials records what this
// endpoint actually hands out. The URI is the connection string the SDK
// consumes, and it carries the instance access and secret keys in the clear.
func TestCreateProject_SailorURIEmbedsTheInstanceCredentials(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxProject(t, http.MethodPut, "payments", "checkout", nil)
	c.CreateProjectHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		SailorURI string `json:"sailor_uri"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	assert.Equal(t,
		"sailor://"+handlertest.TestAccessKey+":"+handlertest.TestSecretKey+
			"@sailor.example.com/payments/checkout",
		out.SailorURI,
		"the SDK parses this exact shape; sailor-go's parseURI requires both credentials")
}

func TestCreateProject_DuplicateIsRejected(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	ctx := c.CtxProject(t, http.MethodPut, "payments", "checkout", nil)
	c.CreateProjectHandler(ctx)

	assert.NotEqual(t, 200, ctx.Response.StatusCode())
	assert.NotEmpty(t, msg(t, ctx.Response.Body()))
}

// TestCreateProject_ValidatesNamesAsKubernetesObjects — a project name
// becomes a ConfigMap and Secret name in a cluster, so it has to satisfy the
// same constraints or the publish fails far downstream.
func TestCreateProject_ValidatesNamesAsKubernetesObjects(t *testing.T) {
	bad := map[string][2]string{
		"uppercase":    {"Payments", "checkout"},
		"underscore":   {"payments_x", "checkout"},
		"empty ns":     {"", "checkout"},
		"empty app":    {"payments", ""},
		"dot":          {"payments.x", "checkout"},
		"too long":     {strings.Repeat("a", 64), "checkout"},
		"bad app name": {"payments", "Check_out"},
	}

	for name, parts := range bad {
		t.Run(name, func(t *testing.T) {
			c := handlertest.NewCore(t)
			ctx := c.CtxProject(t, http.MethodPut, parts[0], parts[1], nil)
			c.CreateProjectHandler(ctx)
			assert.NotEqual(t, 200, ctx.Response.StatusCode(),
				"%q/%q is not a valid Kubernetes object name", parts[0], parts[1])
		})
	}
}

// TestCreateProject_AcceptsAHyphenatedName — the captured scenario creates
// "{app}-sub", so hyphens must pass.
func TestCreateProject_AcceptsAHyphenatedName(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxProject(t, http.MethodPut, "conformance", "capture-sub", nil)
	c.CreateProjectHandler(ctx)

	assert.Equal(t, 200, ctx.Response.StatusCode())
}

// ---------------------------------------------------------------------------
// Listing
// ---------------------------------------------------------------------------

// TestGetProjects_ListsEveryProject covers the endpoint deliberately left out
// of the captured scenarios: its body is accumulated instance state, which no
// recording can reproduce. Owned by a test instead, where the state is the
// test's own.
func TestGetProjects_ListsEveryProject(t *testing.T) {
	c := handlertest.NewCore(t,
		handlertest.WithProject("payments", "checkout"),
		handlertest.WithProject("payments", "refunds"))

	ctx := c.CtxProject(t, http.MethodGet, "", "", nil)
	c.GetProjectsHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out []struct {
		Ns        string `json:"ns"`
		App       string `json:"app"`
		SailorURI string `json:"sailor_uri"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	require.Len(t, out, 2)
	assert.Equal(t, "checkout", out[0].App, "sorted, so the response is stable between calls")
	assert.Equal(t, "refunds", out[1].App)
	assert.Contains(t, out[0].SailorURI, "sailor://",
		"every entry carries a connection URI, so this endpoint hands out "+
			"instance credentials to anyone who can call it")
}

func TestGetProjects_EmptyIsAnArrayNotNull(t *testing.T) {
	c := handlertest.NewCore(t)

	ctx := c.CtxProject(t, http.MethodGet, "", "", nil)
	c.GetProjectsHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.JSONEq(t, `[]`, string(ctx.Response.Body()),
		"the console maps over this directly")
}

// TestGetResourceList_UsesTheCombinedProjectKeySegment — this route takes
// {projectKey} as ONE segment, unlike every resource route which takes
// {ns}/{app} as two. They are not interchangeable.
func TestGetResourceList_UsesTheCombinedProjectKeySegment(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedResource(t, "config", false)
	c.SeedResource(t, "secret", true)

	ctx := c.CtxProjectKey(t, http.MethodGet, "payments_checkout")
	c.GetResourceListHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var names []string
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &names))
	assert.Equal(t, []string{"config", "secret"}, names, "sorted for a stable response")
}

func TestGetResourceList_NoResourcesIsAnArrayNotNull(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	ctx := c.CtxProjectKey(t, http.MethodGet, "payments_checkout")
	c.GetResourceListHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.JSONEq(t, `[]`, string(ctx.Response.Body()))
}

// ---------------------------------------------------------------------------
// App tokens
// ---------------------------------------------------------------------------

func TestCreateAppToken_ReturnsTheSignedToken(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	ctx := c.CtxProject(t, http.MethodPut, "payments", "checkout", []byte(`{"note":"ci"}`))
	c.CreateAppTokenHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		ID      string `json:"id"`
		Note    string `json:"note"`
		Revoked bool   `json:"revoked"`
		Token   string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	assert.Equal(t, "ci", out.Note)
	assert.False(t, out.Revoked)
	assert.NotEmpty(t, out.Token)
	assert.Equal(t, 3, len(strings.Split(out.Token, ".")),
		"a JWT, which the CLI stores and the admission webhook injects")
}

// TestAppToken_CarriesNoAccessKeyClaim is a security property v0 got right
// and v1 must not lose.
//
// A JWT payload is plainly base64-decodable by anyone holding the token, so
// embedding the instance access/secret keys there would hand out the master
// credentials permanently and un-revocably. Human tokens do carry them; app
// tokens deliberately do not, and fetch key material separately instead.
func TestAppToken_CarriesNoAccessKeyClaim(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	ctx := c.CtxProject(t, http.MethodPut, "payments", "checkout", []byte(`{"note":"ci"}`))
	c.CreateAppTokenHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	claims := handlertest.DecodeJWTPayload(t, out.Token)

	assert.NotContains(t, claims, "access_key",
		"an app token must never embed the instance master key")
	assert.NotContains(t, claims, "secret_key")
	assert.Equal(t, "sailor-app", claims["sub"], "the subject is how the middleware spots it")
	assert.NotEmpty(t, claims["jti"], "the jti is the revocation key")
	assert.Equal(t, []any{"payments_checkout"}, claims["allowed_apps"],
		"scoped to exactly one project")
}

// TestListAppTokens_ReturnsTheTokenStringAgain records a v0 behaviour that
// contradicts its own UX copy. Both the CLI and the console tell the user the
// token is shown once; the list endpoint hands it back on every call.
func TestListAppTokens_ReturnsTheTokenStringAgain(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	create := c.CtxProject(t, http.MethodPut, "payments", "checkout", []byte(`{"note":"ci"}`))
	c.CreateAppTokenHandler(create)
	require.Equal(t, 200, create.Response.StatusCode())

	list := c.CtxProject(t, http.MethodGet, "payments", "checkout", nil)
	c.ListAppTokensHandler(list)
	require.Equal(t, 200, list.Response.StatusCode())

	var out []struct {
		Note  string `json:"note"`
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal(list.Response.Body(), &out))

	require.Len(t, out, 1)
	assert.NotEmpty(t, out[0].Token,
		"'shown once' is what both clients say; the API does not honour it")
}

func TestListAppTokens_EmptyIsAnArrayNotNull(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	ctx := c.CtxProject(t, http.MethodGet, "payments", "checkout", nil)
	c.ListAppTokensHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.JSONEq(t, `[]`, string(ctx.Response.Body()))
}

func TestRevokeAppToken_MarksItRevokedAndKeepsTheRecord(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	create := c.CtxProject(t, http.MethodPut, "payments", "checkout", []byte(`{"note":"ci"}`))
	c.CreateAppTokenHandler(create)
	var created struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(create.Response.Body(), &created))

	revoke := c.CtxAppToken(t, "payments", "checkout", created.ID)
	c.RevokeAppTokenHandler(revoke)
	require.Equal(t, 200, revoke.Response.StatusCode())

	list := c.CtxProject(t, http.MethodGet, "payments", "checkout", nil)
	c.ListAppTokensHandler(list)

	var out []struct {
		ID      string `json:"id"`
		Revoked bool   `json:"revoked"`
	}
	require.NoError(t, json.Unmarshal(list.Response.Body(), &out))

	require.Len(t, out, 1, "a revoked token is retained for audit, not deleted")
	assert.True(t, out[0].Revoked)
}

func TestRevokeAppToken_UnknownIDFails(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	ctx := c.CtxAppToken(t, "payments", "checkout", "apptok-nope")
	c.RevokeAppTokenHandler(ctx)

	assert.NotEqual(t, 200, ctx.Response.StatusCode())
}
