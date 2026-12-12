package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// GET / POST the script
// ---------------------------------------------------------------------------

// TestGetGatekeeperScript_AbsentIs404WithNoBody is the contract both clients
// quietly depend on. pkg/core/v1.GetGatekeeperScript returns ("", nil) on a
// 404, and the console falls back to a default script. A v1 that helpfully
// added {"message":"no script"} would still be a 404, would pass any
// status-code assertion, and would break both.
func TestGetGatekeeperScript_AbsentIs404WithNoBody(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetGatekeeperScriptHandler(ctx)

	assert.Equal(t, 404, ctx.Response.StatusCode())
	assert.Empty(t, ctx.Response.Body(), "a 404 here must carry no body at all")
}

// TestGatekeeperScript_RoundTripsAsRawText — the script is POSTed as the
// entire request body and comes back as the entire response body, with no
// JSON wrapper in either direction. The CLI writes the response straight to a
// file.
func TestGatekeeperScript_RoundTripsAsRawText(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	script := "required.on('replicas', rs.replicas);\n"

	set := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(script))
	c.UpdateGatekeeperScriptHandler(set)
	require.Equal(t, 200, set.Response.StatusCode())
	assert.Equal(t, "ok", msg(t, set.Response.Body()))

	get := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetGatekeeperScriptHandler(get)

	require.Equal(t, 200, get.Response.StatusCode())
	assert.Equal(t, script, string(get.Response.Body()),
		"byte-identical, including the trailing newline the author wrote")
}

func TestUpdateGatekeeperScript_RejectsASyntaxError(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config",
		[]byte(`this is ( not javascript`))
	c.UpdateGatekeeperScriptHandler(ctx)

	require.Equal(t, 400, ctx.Response.StatusCode(),
		"a script that cannot compile must be refused at save time, not at deploy time")
	assert.Contains(t, msg(t, ctx.Response.Body()), "syntax error")
}

// ---------------------------------------------------------------------------
// History
// ---------------------------------------------------------------------------

// TestGatekeeperHistory_FirstSaveRecordsNothing — history holds SUPERSEDED
// scripts. The first save has nothing to supersede, so an empty array is the
// correct answer, and it must be an array rather than null because the CLI
// ranges over it.
func TestGatekeeperHistory_FirstSaveRecordsNothing(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	set := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`required('a');`))
	c.UpdateGatekeeperScriptHandler(set)
	require.Equal(t, 200, set.Response.StatusCode())

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetGatekeeperScriptHistoryHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.JSONEq(t, `[]`, string(ctx.Response.Body()),
		"an empty array, never null -- the CLI ranges over this directly")
}

func TestGatekeeperHistory_AbsentScriptIsAnEmptyArray(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetGatekeeperScriptHistoryHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.JSONEq(t, `[]`, string(ctx.Response.Body()))
}

// TestGatekeeperHistory_PushesThePreviousScriptNewestFirst
func TestGatekeeperHistory_PushesThePreviousScriptNewestFirst(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	for _, script := range []string{`required('first');`, `required('second');`, `required('third');`} {
		ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(script))
		c.UpdateGatekeeperScriptHandler(ctx)
		require.Equal(t, 200, ctx.Response.StatusCode())
	}

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetGatekeeperScriptHistoryHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	var hist []struct {
		Script    string `json:"script"`
		UpdatedBy string `json:"updated_by"`
		UpdatedAt string `json:"updated_at"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &hist))

	require.Len(t, hist, 2, "three saves supersede two scripts")
	assert.Equal(t, `required('second');`, hist[0].Script, "newest superseded first")
	assert.Equal(t, `required('first');`, hist[1].Script)

	// The live script is never duplicated into its own history.
	get := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetGatekeeperScriptHandler(get)
	assert.Equal(t, `required('third');`, string(get.Response.Body()))
}

// ---------------------------------------------------------------------------
// Dry-run
// ---------------------------------------------------------------------------

// TestTestGatekeeperScript_FailingScriptStillReturns200 — a non-200 here is
// reserved for a malformed REQUEST. A v1 that answered 400 when the script
// rejects the sample data would make the CLI report a transport error instead
// of showing the user their validation result.
func TestTestGatekeeperScript_FailingScriptStillReturns200(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config",
		[]byte(`{"script":"required.on('replicas', rs.replicas);","sample_data":{"region":"ap-south-1"}}`))
	c.TestGatekeeperScriptHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode(),
		"the dry-run's own pass/fail is carried in the body, not the status")

	var out struct {
		Passed   bool `json:"passed"`
		Messages []struct {
			Severity string `json:"severity"`
			Message  string `json:"message"`
			Field    string `json:"field"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	assert.False(t, out.Passed)
	require.Len(t, out.Messages, 1)
	assert.Equal(t, "error", out.Messages[0].Severity)
	assert.Equal(t, "replicas is required", out.Messages[0].Message)
	assert.Equal(t, "replicas", out.Messages[0].Field)
}

func TestTestGatekeeperScript_PassingScriptOmitsMessages(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config",
		[]byte(`{"script":"required.on('replicas', rs.replicas);","sample_data":{"replicas":"3"}}`))
	c.TestGatekeeperScriptHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.JSONEq(t, `{"passed":true}`, string(ctx.Response.Body()),
		"messages is omitempty, so a clean pass carries only the flag")
}

// TestTestGatekeeperScript_IsSideEffectFree — the dry-run must neither
// persist the script it was handed nor create a deployment.
func TestTestGatekeeperScript_IsSideEffectFree(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config",
		[]byte(`{"script":"required('nope');","sample_data":{}}`))
	c.TestGatekeeperScriptHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	get := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetGatekeeperScriptHandler(get)
	assert.Equal(t, 404, get.Response.StatusCode(),
		"testing a script must not save it")

	assert.Equal(t, uint32(0), c.LatestVersion(t, "config"),
		"testing a script must not create a deployment")
}

// TestTestGatekeeperScript_BrokenScriptReportsErrorNotPanic — a script that
// throws is reported in the `error` field, distinct from `passed:false`,
// because the two mean different things to the author.
func TestTestGatekeeperScript_BrokenScriptReportsErrorNotPanic(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config",
		[]byte(`{"script":"throw new Error('boom');","sample_data":{}}`))
	c.TestGatekeeperScriptHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Passed bool   `json:"passed"`
		Error  string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
	assert.False(t, out.Passed)
	assert.Contains(t, out.Error, "boom",
		"a broken script is an authoring failure, reported separately from a failed assertion")
}

// ---------------------------------------------------------------------------
// Deployment list
// ---------------------------------------------------------------------------

// TestGetDeployment_ReturnsVersionsAsStringsDescending pins two things at
// once: the ordering the console renders positionally, and the fact that
// versions are STRINGS here while create-deployment answers with a number.
func TestGetDeployment_ReturnsVersionsAsStringsDescending(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"n":1}`)
	c.SeedRelease(t, "config", 1, `{"n":2}`)
	c.SeedRelease(t, "config", 2, `{"n":3}`)
	c.Activate(t, "config", 3)

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetDeploymentHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Deployments []struct {
			Version      string `json:"version"`
			Description  string `json:"description"`
			IsRollback   bool   `json:"is_rollback"`
			RollbackFrom string `json:"rollback_from"`
			RollbackTo   string `json:"rollback_to"`
		} `json:"deployments"`
		ActiveVersion string `json:"active_version"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))

	require.Len(t, out.Deployments, 3)
	assert.Equal(t, []string{"3", "2", "1"},
		[]string{out.Deployments[0].Version, out.Deployments[1].Version, out.Deployments[2].Version},
		"highest version first; the console renders this positionally")
	assert.Equal(t, "3", out.ActiveVersion, "a string here, unlike create-deployment's number")
}

// TestGetDeployment_OmitsRollbackFieldsOnPlainVersions — the rollback trio is
// omitempty, so a plain version must not carry empty strings for them.
func TestGetDeployment_OmitsRollbackFieldsOnPlainVersions(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"n":1}`)
	c.SeedRelease(t, "config", 1, `{"n":2}`)
	c.Activate(t, "config", 2)
	c.Activate(t, "config", 1) // appends v3, a rollback

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetDeploymentHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Deployments []map[string]any `json:"deployments"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
	require.Len(t, out.Deployments, 3)

	rollback := out.Deployments[0]
	assert.Equal(t, true, rollback["is_rollback"])
	assert.Equal(t, "2", rollback["rollback_from"], "a string, like every other version field")
	assert.Equal(t, "1", rollback["rollback_to"])

	plain := out.Deployments[1]
	assert.NotContains(t, plain, "is_rollback", "omitempty: absent, not false")
	assert.NotContains(t, plain, "rollback_from")
	assert.NotContains(t, plain, "rollback_to")
}

func TestGetDeployment_NoVersionsIsAnEmptyList(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.GetDeploymentHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var out struct {
		Deployments []any  `json:"deployments"`
		Active      string `json:"active_version"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
	assert.Empty(t, out.Deployments)
}
