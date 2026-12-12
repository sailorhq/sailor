package api_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// warningsOf reads the optional `warnings` array that rides along on a
// successful response. The console surfaces it as a toast; the CLI ignores it.
func warningsOf(t *testing.T, body []byte) []string {
	t.Helper()
	var out struct {
		Warnings []string `json:"warnings"`
	}
	require.NoError(t, json.Unmarshal(body, &out))
	return out.Warnings
}

// TestGatekeeper_BlockingScriptRejectsDeploymentCreation — the script's own
// message is surfaced verbatim in the standard envelope, matching the
// recorded vector gatekeeper.blocks.deployment.400.
func TestGatekeeper_BlockingScriptRejectsDeploymentCreation(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedGatekeeperScript(t, "config", `required.on('replicas', rs.replicas);`)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config",
		[]byte(`{"desc":"missing replicas","data":"{\"region\":\"ap-south-1\"}","local_version":0}`))
	c.CreateDeploymentHandler(ctx)

	require.Equal(t, 400, ctx.Response.StatusCode())
	assert.Equal(t, "replicas is required", msg(t, ctx.Response.Body()),
		"the script's own message reaches the user unchanged")

	assert.Equal(t, uint32(0), c.LatestVersion(t, "config"),
		"a blocked deployment must not append a version")
}

func TestGatekeeper_PassingScriptAllowsDeploymentCreation(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedGatekeeperScript(t, "config", `required.on('replicas', rs.replicas);`)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config",
		[]byte(`{"desc":"ok","data":"{\"replicas\":\"3\"}","local_version":0}`))
	c.CreateDeploymentHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.Equal(t, uint32(1), c.LatestVersion(t, "config"))
}

// TestGatekeeper_WarningsRideAlongAndDoNotBlock — gatekeep.warn is
// non-blocking by design, and the warning text must still reach the client.
func TestGatekeeper_WarningsRideAlongAndDoNotBlock(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedGatekeeperScript(t, "config",
		`gatekeep.warn(false, 'replica count unusually high');`)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config",
		[]byte(`{"desc":"warn only","data":"{\"replicas\":\"999\"}","local_version":0}`))
	c.CreateDeploymentHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode(), "warnings never block")
	assert.Equal(t, []string{"replica count unusually high"}, warningsOf(t, ctx.Response.Body()))
}

func TestGatekeeper_NoScriptSkipsValidationEntirely(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config",
		[]byte(`{"desc":"anything","data":"{\"whatever\":true}","local_version":0}`))
	c.CreateDeploymentHandler(ctx)

	assert.Equal(t, 200, ctx.Response.StatusCode(),
		"a resource with no script behaves exactly as before the feature existed")
}

// TestGatekeeper_RevalidatesOnActivation is the bypass v0 deliberately closed,
// and the reason Gatekeeper runs in two places rather than one.
//
// A version authored before any script existed is still subject to the
// CURRENT script when someone tries to publish it. Validating only at
// creation time would let anyone activate content that today's rules forbid,
// simply because it predates them.
func TestGatekeeper_RevalidatesOnActivation(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"region":"ap-south-1"}`) // authored with no script

	// The rules are tightened afterwards.
	c.SeedGatekeeperScript(t, "config", `required.on('replicas', rs.replicas);`)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{"version":"1"}`))
	c.DeployResourceHandler(ctx)

	require.Equal(t, 400, ctx.Response.StatusCode(),
		"content that predates a rule is still subject to it at activation")
	assert.Equal(t, "replicas is required", msg(t, ctx.Response.Body()))
	assert.Equal(t, uint32(0), c.ActiveVersion(t, "config"),
		"a blocked activation must leave nothing live")
}

// TestGatekeeper_RevalidatesOnRollbackAndIsAtomic is the sharpest case: a
// rollback appends a version, moves the pointer and writes history, so a
// Gatekeeper rejection partway through must undo all three.
func TestGatekeeper_RevalidatesOnRollbackAndIsAtomic(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"region":"ap-south-1"}`) // v1: no replicas
	c.SeedRelease(t, "config", 1, `{"replicas":"3"}`)        // v2: compliant
	c.Activate(t, "config", 2)

	// Rules tightened after both versions existed.
	c.SeedGatekeeperScript(t, "config", `required.on('replicas', rs.replicas);`)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{"version":"1"}`))
	c.DeployResourceHandler(ctx)

	require.Equal(t, 400, ctx.Response.StatusCode(),
		"rolling back to non-compliant content is refused")

	assert.Equal(t, uint32(2), c.LatestVersion(t, "config"),
		"the rollback version must not survive the rejection")
	assert.Equal(t, uint32(2), c.ActiveVersion(t, "config"),
		"the active pointer must not move")
}

func TestGatekeeper_CompliantRollbackIsAllowed(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"replicas":"1"}`)
	c.SeedRelease(t, "config", 1, `{"replicas":"3"}`)
	c.Activate(t, "config", 2)
	c.SeedGatekeeperScript(t, "config", `required.on('replicas', rs.replicas);`)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{"version":"1"}`))
	c.DeployResourceHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.Equal(t, uint32(3), c.ActiveVersion(t, "config"), "a compliant rollback still appends")
}

func TestGatekeeper_WarningsDoNotBlockActivation(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"replicas":"999"}`)
	c.SeedGatekeeperScript(t, "config", `gatekeep.warn(false, 'very high');`)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{"version":"1"}`))
	c.DeployResourceHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.Equal(t, []string{"very high"}, warningsOf(t, ctx.Response.Body()))
	assert.Equal(t, uint32(1), c.ActiveVersion(t, "config"))
}

// TestGatekeeper_BrokenScriptIsAnAuthoringErrorNotADataError — a script that
// throws or will not compile is the author's problem, and must not be
// reported as though the submitted content were invalid.
func TestGatekeeper_BrokenScriptIsAnAuthoringErrorNotADataError(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedGatekeeperScript(t, "config", `throw new Error('boom');`)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config",
		[]byte(`{"desc":"fine content","data":"{\"replicas\":\"3\"}","local_version":0}`))
	c.CreateDeploymentHandler(ctx)

	require.Equal(t, 400, ctx.Response.StatusCode())
	assert.Contains(t, msg(t, ctx.Response.Body()), "boom",
		"the author needs to see what their script did")
	assert.Equal(t, uint32(0), c.LatestVersion(t, "config"))
}

// TestGatekeeper_SeesDecodedYAML — Lang selects the decoder that feeds `rs`,
// so a script written against field names works regardless of content format.
func TestGatekeeper_SeesDecodedYAML(t *testing.T) {
	c := newCore(t)
	c.SeedResourceWithLang(t, "appconf", "yaml")
	c.SeedGatekeeperScript(t, "appconf", `required.on('replicas', rs.replicas);`)

	bad := c.Ctx(t, http.MethodPut, "payments", "checkout", "appconf",
		[]byte(`{"desc":"no replicas","data":"region: ap-south-1\n","local_version":0}`))
	c.CreateDeploymentHandler(bad)
	assert.Equal(t, 400, bad.Response.StatusCode(), "the YAML was decoded for the script")

	good := c.Ctx(t, http.MethodPut, "payments", "checkout", "appconf",
		[]byte(`{"desc":"has replicas","data":"replicas: \"3\"\n","local_version":0}`))
	c.CreateDeploymentHandler(good)
	assert.Equal(t, 200, good.Response.StatusCode())
}
