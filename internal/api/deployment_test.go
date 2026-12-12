package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/api"
	"github.com/sailorhq/sailor/internal/api/handlertest"
	"github.com/sailorhq/sailor/internal/contract"
	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/signal"
	"github.com/sailorhq/sailor/internal/signal/signaltest"
	"github.com/sailorhq/sailor/internal/store"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

func newCore(t *testing.T) *handlertest.TestCore {
	t.Helper()
	return handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
}

func msg(t *testing.T, body []byte) string {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(body, &m))
	s, _ := m["message"].(string)
	return s
}

// ---------------------------------------------------------------------------
// CreateResource
// ---------------------------------------------------------------------------

func TestCreateResource_ReturnsOkEnvelope(t *testing.T) {
	c := newCore(t)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config",
		[]byte(`{"encrypted":false,"setting":{"lang":"json","signals":{}}}`))
	c.CreateResourceHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.Equal(t, "ok", msg(t, ctx.Response.Body()))
}

// TestCreateResource_AcceptsBothClientBodyShapes — the CLI sends
// {encrypted, setting:{lang, signals}} while the console sends
// {gatekeeper_script:"", encrypted}. Neither includes the other's fields, and
// both must keep working against the same endpoint.
func TestCreateResource_AcceptsBothClientBodyShapes(t *testing.T) {
	cases := map[string]string{
		"cli":     `{"encrypted":false,"setting":{"lang":"json","signals":{}}}`,
		"console": `{"gatekeeper_script":"","encrypted":false}`,
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			c := newCore(t)
			ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config", []byte(body))
			c.CreateResourceHandler(ctx)
			assert.Equal(t, 200, ctx.Response.StatusCode())
		})
	}
}

// TestCreateResource_DefaultsLangToJSON — v0 treats an absent lang as json,
// because every resource was implicitly JSON before Lang existed.
func TestCreateResource_DefaultsLangToJSON(t *testing.T) {
	c := newCore(t)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config", []byte(`{"encrypted":false}`))
	c.CreateResourceHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode())

	// A malformed-JSON deployment must now be rejected, which only happens if
	// the lang actually defaulted to json.
	dep := c.Ctx(t, http.MethodPut, "payments", "checkout", "config",
		[]byte(`{"desc":"bad","data":"{not json","local_version":0}`))
	c.CreateDeploymentHandler(dep)
	assert.Equal(t, 400, dep.Response.StatusCode())
}

func TestCreateResource_DuplicateIsRejected(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config", []byte(`{"encrypted":false}`))
	c.CreateResourceHandler(ctx)

	assert.NotEqual(t, 200, ctx.Response.StatusCode())
	assert.NotEmpty(t, msg(t, ctx.Response.Body()), "every failure carries the standard envelope")
}

// ---------------------------------------------------------------------------
// CreateDeployment
// ---------------------------------------------------------------------------

// TestCreateDeployment_ReturnsVersionAsANumber pins a v0 inconsistency the
// vectors caught: create-deployment answers {"version":1} as a NUMBER, while
// the deployment list reports {"version":"3"} as a STRING. A rewrite would
// naturally normalise the two and break whichever client parses them.
func TestCreateDeployment_ReturnsVersionAsANumber(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config",
		[]byte(`{"desc":"v1","data":"{\"n\":1}","local_version":0}`))
	c.CreateDeploymentHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())

	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &raw))
	assert.JSONEq(t, `1`, string(raw["version"]),
		"the version is a JSON number here and a JSON string in the deployment list")
}

func TestCreateDeployment_VersionsIncrementSequentially(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	for i, want := range []int{1, 2, 3} {
		ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config",
			fmt.Appendf(nil, `{"desc":"v","data":"{\"n\":1}","local_version":%d}`, i))
		c.CreateDeploymentHandler(ctx)
		require.Equal(t, 200, ctx.Response.StatusCode(), "creating version %d", want)

		var out struct {
			Version int `json:"version"`
		}
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out))
		assert.Equal(t, want, out.Version)
	}
}

func TestCreateDeployment_MissingDescriptionIs400(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config",
		[]byte(`{"data":"{\"n\":1}","local_version":0}`))
	c.CreateDeploymentHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())
	assert.Equal(t, contract.MsgDescriptionRequired, msg(t, ctx.Response.Body()))
}

func TestCreateDeployment_EmptyDataIs400(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config", []byte(`{"desc":"empty"}`))
	c.CreateDeploymentHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())
	assert.Equal(t, contract.MsgEmptyData, msg(t, ctx.Response.Body()))
}

// TestCreateDeployment_ContentMustParseAsItsDeclaredLang — enforced whether or
// not a Gatekeeper script is attached. A lang with no registered decoder is
// opaque and always passes.
func TestCreateDeployment_ContentMustParseAsItsDeclaredLang(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config",
		[]byte(`{"desc":"bad json","data":"{not valid json","local_version":0}`))
	c.CreateDeploymentHandler(ctx)

	require.Equal(t, 400, ctx.Response.StatusCode())
	assert.Contains(t, msg(t, ctx.Response.Body()), "content is not valid json",
		"the message names the declared lang, matching the recorded vector")
}

func TestCreateDeployment_OpaqueLangIsNotValidated(t *testing.T) {
	c := newCore(t)
	c.SeedResourceWithLang(t, "notes", "text")

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "notes",
		[]byte(`{"desc":"free text","data":"anything at all {[","local_version":0}`))
	c.CreateDeploymentHandler(ctx)

	assert.Equal(t, 200, ctx.Response.StatusCode(),
		"a lang with no decoder has nothing to enforce")
}

// TestCreateDeployment_StaleLocalVersionIs500WithTheGenericBody preserves a
// v0 wart by explicit decision.
//
// The stale-version check returns a plain fmt.Errorf rather than a
// *ValidationError, so it misses the 400 branch and lands in the generic
// handler as a 500 — discarding "local version is not up to date, current
// version is N" and telling the user to contact an admin about an ordinary
// concurrency conflict they could have retried. Recorded as
// lifecycle.create.staleversion.conflict and kept: backwards compatibility
// outranks the improvement here.
func TestCreateDeployment_StaleLocalVersionIs500WithTheGenericBody(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"n":1}`)
	c.SeedRelease(t, "config", 1, `{"n":2}`)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "config",
		[]byte(`{"desc":"stale","data":"{\"n\":9}","local_version":1}`))
	c.CreateDeploymentHandler(ctx)

	assert.Equal(t, 500, ctx.Response.StatusCode(),
		"not 400: v0 misses the validation branch and lands in the generic handler")
	assert.Equal(t, contract.MsgCreateDeploymentFailed, msg(t, ctx.Response.Body()),
		"the useful message is discarded; the user is told to contact an admin")

	assert.Equal(t, uint32(2), c.LatestVersion(t, "config"),
		"a rejected deployment must not advance the version")
}

func TestCreateDeployment_UnknownResourceFails(t *testing.T) {
	c := newCore(t)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "nope",
		[]byte(`{"desc":"v1","data":"{\"n\":1}","local_version":0}`))
	c.CreateDeploymentHandler(ctx)

	assert.NotEqual(t, 200, ctx.Response.StatusCode())
}

func TestCreateDeployment_EncryptedResourceStoresScopedEnvelopeContent(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "secrets", true)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "secrets",
		[]byte(`{"desc":"v1","secret_data":{"api_key":"shh-do-not-tell"},"local_version":0}`))
	c.CreateDeploymentHandler(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode(), "body=%s", ctx.Response.Body())

	var release store.Release
	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		var err error
		release, err = tx.GetRelease(c.Key(), "secrets", 1)
		return err
	}))
	require.NotEmpty(t, release.Content)
	assert.True(t, vault.IsScopedEnvelope(release.Content),
		"stored content must be a versioned ScopedEnvelope")
	assert.NotContains(t, string(release.Content), "shh-do-not-tell",
		"persisted envelope must never contain plaintext")

	scope := api.SecretScope(c.Key(), "secrets")
	plain, err := vault.OpenScoped(handlertest.TestMasterKey(), scope, release.Content)
	require.NoError(t, err)
	assert.JSONEq(t, `{"api_key":"shh-do-not-tell"}`, string(plain))

	// Cross-project/resource scope tampering must fail authentication.
	_, err = vault.OpenScoped(handlertest.TestMasterKey(), api.SecretScope(store.NewProjectKey("other", "app"), "secrets"), release.Content)
	assert.Error(t, err, "ciphertext sealed for one scope must never open under another")
}

func TestEncryptedRBAC_DeniesCallerWithoutEncryptedPermissions(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "secrets", true)

	// Seed an encrypted release using full privileges first.
	seedDep := c.Ctx(t, http.MethodPut, "payments", "checkout", "secrets",
		[]byte(`{"desc":"v1","secret_data":{"api_key":"top-secret"},"local_version":0}`))
	c.CreateDeploymentHandler(seedDep)
	require.Equal(t, 200, seedDep.Response.StatusCode())

	nonEncryptedPrincipal := &api.AuthPrincipal{
		Kind:        store.AuthTokenUser,
		Email:       "limited@sailor.local",
		Roles:       []string{api.RoleUser},
		Permissions: []string{api.PermCreateResource, api.PermCreateDeployment, api.PermDeploy, api.PermViewDeploy},
		AllowedApps: []string{"payments_checkout"},
	}

	// Create encrypted resource -> 403.
	createRes := c.CtxWithPrincipal(t, http.MethodPut, "payments", "checkout", "new-secret",
		[]byte(`{"encrypted":true}`), nonEncryptedPrincipal)
	c.CreateResourceHandler(createRes)
	assert.Equal(t, 403, createRes.Response.StatusCode())

	// Create encrypted deployment -> 403.
	createDep := c.CtxWithPrincipal(t, http.MethodPut, "payments", "checkout", "secrets",
		[]byte(`{"desc":"v2","secret_data":{"k":"v"},"local_version":1}`), nonEncryptedPrincipal)
	c.CreateDeploymentHandler(createDep)
	assert.Equal(t, 403, createDep.Response.StatusCode())

	// Deploy encrypted resource -> 403.
	deployCtx := c.CtxWithPrincipal(t, http.MethodPost, "payments", "checkout", "secrets",
		[]byte(`{"version":"1"}`), nonEncryptedPrincipal)
	c.DeployResourceHandler(deployCtx)
	assert.Equal(t, 403, deployCtx.Response.StatusCode())

	// View encrypted deployment content -> 403.
	getContent := c.CtxWithPrincipal(t, http.MethodGet, "payments", "checkout", "secrets", nil, nonEncryptedPrincipal)
	getContent.SetUserValue("version", "1")
	c.GetDeploymentContentHandler(getContent)
	assert.Equal(t, 403, getContent.Response.StatusCode())
}

// TestCreateDeployment_EncryptedResourceGatekeeperStillSeesPlaintext proves
// the encryption fix did not disturb Gatekeeper's existing, already-correct
// behaviour of validating the RAW secret_data map rather than ciphertext.
func TestCreateDeployment_EncryptedResourceGatekeeperStillSeesPlaintext(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "secrets", true)
	c.SeedGatekeeperScript(t, "secrets", `required.on('api_key', rs.api_key);`)

	ctx := c.Ctx(t, http.MethodPut, "payments", "checkout", "secrets",
		[]byte(`{"desc":"v1","secret_data":{"other_key":"value"},"local_version":0}`))
	c.CreateDeploymentHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode(),
		"gatekeeper must see the plaintext key names, not an encrypted blob it could never parse")
}

// ---------------------------------------------------------------------------
// DeployResource
// ---------------------------------------------------------------------------

func TestDeployResource_ActivatesAndReturnsOk(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"n":1}`)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{"version":"1"}`))
	c.DeployResourceHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.Equal(t, "ok", msg(t, ctx.Response.Body()))
	assert.Equal(t, uint32(1), c.ActiveVersion(t, "config"))
}

func TestDeployResource_ForwardDeployAppendsNothing(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"n":1}`)
	c.SeedRelease(t, "config", 1, `{"n":2}`)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{"version":"2"}`))
	c.DeployResourceHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.Equal(t, uint32(2), c.LatestVersion(t, "config"), "activation never appends")
}

func TestDeployResource_RollbackAppendsAVersion(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"n":1}`)
	c.SeedRelease(t, "config", 1, `{"n":2}`)
	c.Activate(t, "config", 2)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{"version":"1"}`))
	c.DeployResourceHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode())
	assert.Equal(t, uint32(3), c.LatestVersion(t, "config"))
	assert.Equal(t, uint32(3), c.ActiveVersion(t, "config"))
}

// TestDeployResource_RepeatedRollbackIs409WithTheExactMessage matches the
// recorded vector rollback.noop.409. The CLI prints this string verbatim.
func TestDeployResource_RepeatedRollbackIs409WithTheExactMessage(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"n":1}`)
	c.SeedRelease(t, "config", 1, `{"n":2}`)
	c.Activate(t, "config", 2)
	c.Activate(t, "config", 1) // appends v3, a rollback to 1

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{"version":"1"}`))
	c.DeployResourceHandler(ctx)

	require.Equal(t, 409, ctx.Response.StatusCode())
	assert.Equal(t,
		"current version is already a rollback to version 1, nothing deployed",
		msg(t, ctx.Response.Body()))

	assert.Equal(t, uint32(3), c.LatestVersion(t, "config"), "a refused no-op appends nothing")
	assert.Equal(t, uint32(3), c.ActiveVersion(t, "config"), "and moves nothing")
}

// TestDeployResource_EmptyVersionIs500 preserves another v0 asymmetry: an
// absent version is a 500 while a non-numeric one is a 400.
func TestDeployResource_EmptyVersionIs500(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{}`))
	c.DeployResourceHandler(ctx)

	assert.Equal(t, 500, ctx.Response.StatusCode(),
		"v0 answers 500 here and 400 for a non-numeric version; both are the contract")
	assert.Equal(t, contract.MsgVersionRequired, msg(t, ctx.Response.Body()))
}

func TestDeployResource_NonNumericVersionIs400(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{"version":"abc"}`))
	c.DeployResourceHandler(ctx)

	assert.Equal(t, 400, ctx.Response.StatusCode())
	assert.Equal(t, contract.MsgVersionNotANumber, msg(t, ctx.Response.Body()))
}

// TestDeployResource_UnknownVersionIs400WithTheRealMessage — unlike
// CreateDeployment, the activate handler's generic fallback is 400 and it
// surfaces the underlying error text. Matches lifecycle.deploy.unknown.version.
func TestDeployResource_UnknownVersionIs400WithTheRealMessage(t *testing.T) {
	c := newCore(t)
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"n":1}`)
	c.Activate(t, "config", 1)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{"version":"999"}`))
	c.DeployResourceHandler(ctx)

	require.Equal(t, 400, ctx.Response.StatusCode())
	assert.Equal(t, "no deployment with version: 999", msg(t, ctx.Response.Body()))
	assert.Equal(t, uint32(1), c.ActiveVersion(t, "config"), "a rejected activation moves nothing")
}

// ---------------------------------------------------------------------------
// DeployResource: the publish pipeline (internal/publish)
// ---------------------------------------------------------------------------

func deployTestManager(t *testing.T, name string, rx *signaltest.FakeRx, failurePolicy string) *signal.PlugManager {
	t.Helper()
	port := signaltest.Serve(t, rx)
	m := signal.NewPlugManager(zaptest.NewLogger(t))
	m.Load(context.Background(), []v1.RxSetting{{
		Name: name, Port: port, Enabled: true,
		FailurePolicy: v1.PlugFailurePolicy{Signal: v1.SignalFailurePolicy{OnDeploy: failurePolicy}},
	}})
	return m
}

// capableFakeRx is a plug that plans and applies successfully against a real
// in-memory target, reporting a verified read-back -- the shape a well
// behaved v2 plug takes.
func capableFakeRx(target *signaltest.FakeTarget, uri string) *signaltest.FakeRx {
	rx := &signaltest.FakeRx{Target: target}
	rx.GetCapabilities = func(context.Context, *plugrpc.CapabilitiesRequest) (*plugrpc.CapabilitiesResponse, error) {
		return &plugrpc.CapabilitiesResponse{
			ProtocolVersion: plugrpc.ProtocolVersion_PROTOCOL_VERSION_2,
			SupportsPlan:    true, SupportsObserve: true, RendersVerbatim: true, SupportsDryRun: true,
		}, nil
	}
	rx.DoDeployPlan = func(context.Context, *plugrpc.DeployRequest) (*plugrpc.DeployPlanResponse, error) {
		return &plugrpc.DeployPlanResponse{
			Ack:     &plugrpc.AckResponse{Ok: true},
			Targets: []*plugrpc.TargetRef{{Uri: uri, Kind: "configmap"}},
		}, nil
	}
	rx.OnDeploy = func(_ context.Context, req *plugrpc.DeployRequest) (*plugrpc.DeployResponse, error) {
		target.Write(req.GetContent(), req.GetVersion(), "sailor.sailorhq.dev/publisher")
		return &plugrpc.DeployResponse{
			Ack:              &plugrpc.AckResponse{Ok: true},
			Outcome:          plugrpc.ApplyOutcome_APPLY_OUTCOME_APPLIED,
			Version:          req.GetVersion(),
			WrittenDigest:    &plugrpc.Digest{Algo: "sha256", Hex: target.Digest()},
			VerifiedReadback: true,
			Target:           &plugrpc.TargetRef{Uri: uri, Kind: "configmap"},
		}, nil
	}
	return rx
}

func TestDeployResource_WithConfiguredPlugDispatchesAndRecordsTarget(t *testing.T) {
	rx := capableFakeRx(&signaltest.FakeTarget{}, "k8s://payments/checkout/config")
	m := deployTestManager(t, "k8s", rx, signal.FailurePolicyFail)

	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"), handlertest.WithPlugManager(m))
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"n":1}`)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{"version":"1"}`))
	c.DeployResourceHandler(ctx)

	require.Equal(t, 200, ctx.Response.StatusCode(), "body=%s", ctx.Response.Body())
	assert.Equal(t, uint32(1), c.ActiveVersion(t, "config"))

	require.NoError(t, c.Store.Begin(context.Background(), func(tx store.Tx) error {
		targets, err := tx.ListPublishTargets(c.Key(), "config")
		require.NoError(t, err)
		require.Len(t, targets, 1)
		assert.Equal(t, publishstatus.ReportedState, targets[0].SyncState)
		assert.Equal(t, publishstatus.OutcomeApplied, targets[0].Reported.Outcome)
		return nil
	}))
}

// TestDeployResource_RequiredPlugPlanRejectionAbortsWithZeroSideEffects is
// refinement 2: a required plug's dry-run rejection keeps the HTTP 500 v0's
// own deploy-time plug failures already produced. Nothing must be written --
// the whole point of planning before any write transaction opens.
func TestDeployResource_RequiredPlugPlanRejectionAbortsWithZeroSideEffects(t *testing.T) {
	rx := &signaltest.FakeRx{}
	rx.DoDeployPlan = func(context.Context, *plugrpc.DeployRequest) (*plugrpc.DeployPlanResponse, error) {
		return &plugrpc.DeployPlanResponse{
			Ack:        &plugrpc.AckResponse{Ok: false},
			Violations: []*plugrpc.Violation{{Code: "quota", Message: "over quota", Blocking: true}},
		}, nil
	}
	m := deployTestManager(t, "k8s", rx, signal.FailurePolicyFail)

	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"), handlertest.WithPlugManager(m))
	c.SeedResource(t, "config", false)
	c.SeedRelease(t, "config", 0, `{"n":1}`)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", []byte(`{"version":"1"}`))
	c.DeployResourceHandler(ctx)

	require.Equal(t, 500, ctx.Response.StatusCode())
	assert.Contains(t, msg(t, ctx.Response.Body()), "over quota")
	assert.Equal(t, uint32(0), c.ActiveVersion(t, "config"), "a plan rejection must activate nothing")
}

// ---------------------------------------------------------------------------
// Gatekeeper integration
// ---------------------------------------------------------------------------
