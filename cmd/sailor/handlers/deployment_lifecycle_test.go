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
package handlers

// These tests exercise the resource build/diff chain end-to-end:
// CreateResourceHandler -> CreateDeploymentHandler (builds the version
// history as a chain of diffmatchpatch patches) -> DeployResourceHandler
// (activates a version, or on rollback appends a new version whose content
// mirrors an older one) -> GetDeploymentHandler (lists the chain back out).
// They run against real (temp-file) bbolt databases, exactly like production,
// rather than mocking the storage layer, since the correctness being tested
// is precisely how these handlers read/write that storage.

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/sailorhq/sailor/internal/bige"
	"github.com/sailorhq/sailor/internal/signal"
	"github.com/sailorhq/sailor/internal/types"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/valyala/fasthttp"
	bolt "go.etcd.io/bbolt"
	"go.uber.org/zap/zaptest"
)

// --- test fixture ---

func newLifecycleTestCore(t *testing.T, ns, app string) (*SailorCore, string) {
	t.Helper()

	projectKey := fmt.Sprintf("%s_%s", ns, app)

	projectDB, err := bolt.Open(filepath.Join(t.TempDir(), "project.sail"), 0600, nil)
	if err != nil {
		t.Fatalf("failed to open project db: %v", err)
	}
	t.Cleanup(func() { projectDB.Close() })

	err = projectDB.Update(func(tx *bolt.Tx) error {
		for _, b := range []string{BUCKET_META, BUCKET_RESOURCE, BUCKET_DEPLOYMENT} {
			if _, err := tx.CreateBucket([]byte(b)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("failed to create project buckets: %v", err)
	}

	auditDB, err := bolt.Open(filepath.Join(t.TempDir(), "audit.sail"), 0600, nil)
	if err != nil {
		t.Fatalf("failed to open audit db: %v", err)
	}
	t.Cleanup(func() { auditDB.Close() })

	err = auditDB.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucket([]byte(BUCKET_AUDIT_TRAIL))
		return err
	})
	if err != nil {
		t.Fatalf("failed to create audit bucket: %v", err)
	}

	sc := &SailorCore{
		dbconns: map[string]*bolt.DB{
			projectKey:   projectDB,
			BUCKET_AUDIT: auditDB,
		},
		setting: &v1.SailorSetting{},
		Log:     zaptest.NewLogger(t),
		plugman: signal.NewPlugManager(zaptest.NewLogger(t)),
	}

	return sc, projectKey
}

// kind is a holdover from before resource kind was consolidated away - it's
// no longer a real request param (there's no more {kind} in the URL, and
// nothing in production reads a "kind" user-value), but keeping it as this
// helper's resolution fallback for an empty name means every existing call
// site across this test suite (KindConfig/KindSecret with name="", KindMisc
// with a real name) keeps meaning exactly what it always did, with zero
// call-site changes needed.
func newLifecycleCtx(ns, app, kind, name string, body []byte) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetBody(body)
	ctx.SetUserValue("namespace", ns)
	ctx.SetUserValue("app", app)
	resourceName := name
	if resourceName == "" {
		resourceName = kind
	}
	ctx.SetUserValue("name", resourceName)
	// this fixture calls handlers directly, bypassing the Authenticated
	// middleware (and its real RBAC checks) entirely - permissions granted
	// here only matter for the couple of in-handler checks (create_encrypted/
	// deploy_encrypted) that don't go through that middleware. []any, not
	// []string: validateRBAC asserts claims[key].([]any), which is what a
	// real signed-then-parsed JWT would produce for a JSON array regardless
	// of the Go type used to build it - these fixture claims skip that round
	// trip, so the type has to be set correctly by hand.
	ctx.SetUserValue(SAILOR_CLAIMS_KEY, jwt.MapClaims{
		"email":       "tester@sailor.dev",
		"permissions": []any{"create_encrypted", "deploy_encrypted"},
	})
	return ctx
}

func createTestResource(t *testing.T, sc *SailorCore, ns, app, kind, name string) {
	t.Helper()
	// KindSecret/KindMisc carry no special meaning to production code
	// anymore - what actually marks a resource encrypted, or gives it a
	// non-JSON Lang, is the create body, so this fixture sends the
	// kind-appropriate one on the caller's behalf. Misc resources in this
	// suite hold arbitrary plain text, so they need a Lang with no
	// registered decoder - otherwise CreateResourceHandler's json default
	// would make CreateDeploymentHandler's structured-content validation
	// reject their non-JSON test fixtures.
	body := "{}"
	switch kind {
	case KindSecret:
		body = `{"encrypted": true}`
	case KindMisc:
		body = `{"setting": {"lang": "text"}}`
	}
	ctx := newLifecycleCtx(ns, app, kind, name, []byte(body))
	sc.CreateResourceHandler(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("create resource failed: status=%d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

// createTestDeployment creates a new deployment version. dataFields should
// contain exactly the kind-appropriate body key ("config_data", "misc_data",
// or "secret_data") mapping to its JSON-marshalable value.
func createTestDeployment(t *testing.T, sc *SailorCore, ns, app, kind, name, desc string, localVersion int, dataFields map[string]any) uint32 {
	t.Helper()

	body := map[string]any{
		"desc":          desc,
		"local_version": localVersion,
	}
	for k, v := range dataFields {
		body[k] = v
	}

	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("failed to marshal deployment body: %v", err)
	}

	ctx := newLifecycleCtx(ns, app, kind, name, b)
	sc.CreateDeploymentHandler(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("create deployment failed: status=%d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	var resp map[string]uint32
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal create deployment response: %v body=%s", err, ctx.Response.Body())
	}
	return resp["version"]
}

// createTestResourceDeployment is the convenience wrapper the vast majority
// of this file's tests use. data is JSON-marshaled into the request's single
// "data" field, matching what a real client sends for an unencrypted,
// JSON-lang resource.
func createTestResourceDeployment(t *testing.T, sc *SailorCore, ns, app, name, desc string, localVersion int, data map[string]any) uint32 {
	t.Helper()
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("failed to marshal test deployment data: %v", err)
	}
	return createTestDeployment(t, sc, ns, app, KindConfig, name, desc, localVersion, map[string]any{"data": string(b)})
}

// deployTestVersion calls DeployResourceHandler and returns the ctx so the
// caller can inspect status/body for both success and failure scenarios.
func deployTestVersion(sc *SailorCore, ns, app, kind, name, version string) *fasthttp.RequestCtx {
	b, _ := json.Marshal(DeployResourceRequest{Version: version})
	ctx := newLifecycleCtx(ns, app, kind, name, b)
	sc.DeployResourceHandler(ctx)
	return ctx
}

func mustDeployTestVersion(t *testing.T, sc *SailorCore, ns, app, kind, name, version string) {
	t.Helper()
	ctx := deployTestVersion(sc, ns, app, kind, name, version)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("deploy version %s failed: status=%d body=%s", version, ctx.Response.StatusCode(), ctx.Response.Body())
	}
}

func getTestDeployments(t *testing.T, sc *SailorCore, ns, app, kind, name string) v1.DeploymentResponse {
	t.Helper()
	ctx := newLifecycleCtx(ns, app, kind, name, []byte{})
	sc.GetDeploymentHandler(ctx)
	if ctx.Response.StatusCode() != fasthttp.StatusOK {
		t.Fatalf("get deployments failed: status=%d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}
	var resp v1.DeploymentResponse
	if err := json.Unmarshal(ctx.Response.Body(), &resp); err != nil {
		t.Fatalf("failed to unmarshal deployments response: %v body=%s", err, ctx.Response.Body())
	}
	return resp
}

func findDeployment(deployments []v1.Deployment, version string) *v1.Deployment {
	for i := range deployments {
		if deployments[i].Version == version {
			return &deployments[i]
		}
	}
	return nil
}

func verUint(v uint32) *uint32 { return &v }

// buildTestResourceContent wraps buildResource with the resourceKey/versionKey
// derivation DeployResourceHandler/CreateDeploymentHandler use internally.
func buildTestResourceContent(sc *SailorCore, projectKey, kind, name string, onTop bool, overrideVersion *uint32) BuiltResource {
	resourceKey := name
	if resourceKey == "" {
		resourceKey = kind
	}
	versionKey := fmt.Sprintf("%s_version", resourceKey)
	var override []byte
	if overrideVersion != nil {
		override = bige.ByteFromUInt32(*overrideVersion)
	}
	return buildResource(sc.dbconns[projectKey], resourceKey, versionKey, onTop, override)
}

func expectedConfigJSON(t *testing.T, data map[string]any) string {
	t.Helper()
	b, err := json.Marshal(&data)
	if err != nil {
		t.Fatalf("failed to marshal expected config json: %v", err)
	}
	return string(b)
}

// readDeploymentHistory reads back every types.DeploymentHistory entry
// recorded for a given version's "ver.<version>_history" bucket.
func readDeploymentHistory(t *testing.T, sc *SailorCore, projectKey, version string) []types.DeploymentHistory {
	t.Helper()
	var out []types.DeploymentHistory
	err := sc.dbconns[projectKey].View(func(tx *bolt.Tx) error {
		b := tx.Bucket(fmt.Appendf(nil, FMT_BUCKET_DEPLOYMENT_HISTORY, version))
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var h types.DeploymentHistory
			if err := json.Unmarshal(v, &h); err != nil {
				return err
			}
			out = append(out, h)
			return nil
		})
	})
	if err != nil {
		t.Fatalf("failed to read deployment history for version %s: %v", version, err)
	}
	return out
}

// --- buildResource unit tests ---

func TestBuildResource_NoDeploymentsYet(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	built := buildTestResourceContent(sc, projectKey, KindConfig, "", true, nil)

	if built.Content != "" {
		t.Errorf("expected empty content for a resource with no deployments, got %q", built.Content)
	}
	if built.Version != 0 {
		t.Errorf("expected version 0 for a resource with no deployments, got %d", built.Version)
	}
}

func TestBuildResource_ReconstructsContentAtEachVersion(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	v1Data := map[string]any{"replicas": "1"}
	v2Data := map[string]any{"replicas": "2"}
	v3Data := map[string]any{"replicas": "3", "env": "prod"}

	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, v1Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, v2Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v3", 2, v3Data)

	cases := []struct {
		name     string
		override *uint32
		onTop    bool
		want     map[string]any
	}{
		{"override to version 1", verUint(1), false, v1Data},
		{"override to version 2 (mid-chain)", verUint(2), false, v2Data},
		{"onTopOfLastDeployment reaches version 3", nil, true, v3Data},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			built := buildTestResourceContent(sc, projectKey, KindConfig, "", tc.onTop, tc.override)
			want := expectedConfigJSON(t, tc.want)
			if built.Content != want {
				t.Errorf("content mismatch: got %q, want %q", built.Content, want)
			}
		})
	}
}

// --- forward deploy tests ---

func TestDeployResourceHandler_FirstDeployActivatesRequestedVersion(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	data := map[string]any{"replicas": "3"}
	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": "1"})
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, map[string]any{"replicas": "2"})
	createTestResourceDeployment(t, sc, "ns", "app", "", "v3", 2, data)

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "3")

	resp := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if len(resp.Deployments) != 3 {
		t.Fatalf("expected no new version to be created on a forward deploy, got %d deployments", len(resp.Deployments))
	}
	if resp.ActiveVersion != "3" {
		t.Errorf("expected active_version 3, got %s", resp.ActiveVersion)
	}

	dep := findDeployment(resp.Deployments, "3")
	if dep == nil {
		t.Fatalf("version 3 missing from deployment list")
	}
	if dep.IsRollback {
		t.Errorf("forward deploy should not be marked as rollback")
	}

	built := buildTestResourceContent(sc, projectKey, KindConfig, "", false, verUint(3))
	if want := expectedConfigJSON(t, data); built.Content != want {
		t.Errorf("active content mismatch: got %q, want %q", built.Content, want)
	}
}

func TestDeployResourceHandler_ForwardDeployToNewerVersion(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": "1"})
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, map[string]any{"replicas": "2"})
	createTestResourceDeployment(t, sc, "ns", "app", "", "v3", 2, map[string]any{"replicas": "3"})

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "2")
	resp := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "2" {
		t.Fatalf("expected active_version 2 after first deploy, got %s", resp.ActiveVersion)
	}

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "3")
	resp = getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "3" {
		t.Errorf("expected active_version 3 after forward deploy, got %s", resp.ActiveVersion)
	}
	if len(resp.Deployments) != 3 {
		t.Errorf("forward deploy should never create a new version, got %d deployments", len(resp.Deployments))
	}
	if dep := findDeployment(resp.Deployments, "3"); dep == nil || dep.IsRollback {
		t.Errorf("version 3 should be present and not flagged as rollback")
	}
}

func TestDeployResourceHandler_PromotingNewerVersionIsNotTreatedAsRollback(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	// four versions exist, none deployed yet (highest=4)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": "1"})
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, map[string]any{"replicas": "2"})
	createTestResourceDeployment(t, sc, "ns", "app", "", "v3", 2, map[string]any{"replicas": "3"})
	createTestResourceDeployment(t, sc, "ns", "app", "", "v4", 3, map[string]any{"replicas": "4"})

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "2") // active=2, highest=4

	// target(3) > active(2) even though target(3) < highest(4): this must
	// be treated as a normal forward promotion, not a rollback.
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "3")

	resp := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "3" {
		t.Fatalf("expected active_version 3, got %s", resp.ActiveVersion)
	}
	if len(resp.Deployments) != 4 {
		t.Fatalf("expected no new version to be created, got %d deployments", len(resp.Deployments))
	}
	if dep := findDeployment(resp.Deployments, "3"); dep == nil || dep.IsRollback {
		t.Errorf("promoting a newer (but not highest) version must not be flagged as rollback")
	}
}

func TestDeployResourceHandler_SameVersionRedeployIsNotRollback(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")
	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": "1"})
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, map[string]any{"replicas": "2"})

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "2")
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "2") // redeploy same version

	resp := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "2" {
		t.Errorf("expected active_version to remain 2, got %s", resp.ActiveVersion)
	}
	if len(resp.Deployments) != 2 {
		t.Errorf("redeploying the active version must not create a new version, got %d deployments", len(resp.Deployments))
	}
}

func TestDeployResourceHandler_UnknownVersionReturnsError(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")
	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"replicas": "1"})

	ctx := deployTestVersion(sc, "ns", "app", KindConfig, "", "99")
	if ctx.Response.StatusCode() != fasthttp.StatusBadRequest {
		t.Errorf("expected 400 for an unknown version, got %d", ctx.Response.StatusCode())
	}

	resp := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "" {
		t.Errorf("a failed deploy must not change the active version, got %q", resp.ActiveVersion)
	}
	if len(resp.Deployments) != 1 {
		t.Errorf("a failed deploy must not create a new version, got %d deployments", len(resp.Deployments))
	}
}

// --- rollback tests (the core scenario this suite exists for) ---

func TestDeployResourceHandler_Rollback_CreatesNewVersionWithTargetContent(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	v1Data := map[string]any{"env": "prod", "replicas": "1"}
	v2Data := map[string]any{"env": "prod", "replicas": "2"}
	v3Data := map[string]any{"env": "prod", "replicas": "3"}

	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, v1Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, v2Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v3", 2, v3Data)

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "3") // active=3

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "1") // rollback to v1

	resp := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if len(resp.Deployments) != 4 {
		t.Fatalf("expected rollback to append a new version (4 total), got %d", len(resp.Deployments))
	}
	if resp.ActiveVersion != "4" {
		t.Errorf("expected the newly created version 4 to become active, not the rollback target, got %s", resp.ActiveVersion)
	}

	v4 := findDeployment(resp.Deployments, "4")
	if v4 == nil {
		t.Fatalf("version 4 missing from deployment list")
	}
	if !v4.IsRollback {
		t.Errorf("version 4 should be flagged as a rollback")
	}
	if v4.RollbackFrom != "3" {
		t.Errorf("expected rollback_from 3, got %q", v4.RollbackFrom)
	}
	if v4.RollbackTo != "1" {
		t.Errorf("expected rollback_to 1, got %q", v4.RollbackTo)
	}

	// the actual defining behavior: version 4's *content* must equal v1's,
	// both when asked directly and when asked "what's on top of the chain".
	wantV1 := expectedConfigJSON(t, v1Data)
	if built := buildTestResourceContent(sc, projectKey, KindConfig, "", false, verUint(4)); built.Content != wantV1 {
		t.Errorf("version 4 content mismatch: got %q, want v1's content %q", built.Content, wantV1)
	}
	if built := buildTestResourceContent(sc, projectKey, KindConfig, "", true, nil); built.Content != wantV1 {
		t.Errorf("content on top of the chain mismatch: got %q, want v1's content %q", built.Content, wantV1)
	}

	// history bucket for the new version should record the rollback too
	hist := readDeploymentHistory(t, sc, projectKey, "4")
	if len(hist) != 1 {
		t.Fatalf("expected exactly one history entry for version 4, got %d", len(hist))
	}
	if !hist[0].IsRollback || hist[0].RollbackFrom != "3" || hist[0].RollbackTo != "1" {
		t.Errorf("unexpected history entry: %+v", hist[0])
	}
}

func TestDeployResourceHandler_Rollback_PreservesEarlierVersionContent(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	v1Data := map[string]any{"replicas": "1"}
	v2Data := map[string]any{"replicas": "2"}
	v3Data := map[string]any{"replicas": "3"}

	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, v1Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, v2Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v3", 2, v3Data)
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "3")
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "1") // creates v4

	// v1, v2, v3 must still reconstruct to their original content —
	// appending a rollback version must not corrupt earlier history.
	for version, data := range map[uint32]map[string]any{1: v1Data, 2: v2Data, 3: v3Data} {
		built := buildTestResourceContent(sc, projectKey, KindConfig, "", false, verUint(version))
		want := expectedConfigJSON(t, data)
		if built.Content != want {
			t.Errorf("version %d content corrupted after rollback: got %q, want %q", version, built.Content, want)
		}
	}
}

func TestDeployResourceHandler_RollForwardAfterRollback(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	v1Data := map[string]any{"env": "prod"}
	v2Data := map[string]any{"env": "prod", "replicas": "2"}

	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, v1Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, v2Data)
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "2") // active=2
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "1") // rollback -> creates v3 (content = v1)

	resp := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "3" {
		t.Fatalf("expected active_version 3 after rollback, got %s", resp.ActiveVersion)
	}

	// create a new version on top of the rollback-appended one; this
	// exercises CreateDeploymentHandler's diff-base-on-last-version logic
	// immediately after a rollback, which is exactly where a broken chain
	// would first surface.
	v4Data := map[string]any{"env": "staging"}
	v4 := createTestResourceDeployment(t, sc, "ns", "app", "", "v4", 3, v4Data)
	if v4 != 4 {
		t.Fatalf("expected new version to be 4, got %d", v4)
	}

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "4")
	resp = getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "4" {
		t.Errorf("expected active_version 4 after forward deploy, got %s", resp.ActiveVersion)
	}
	if dep := findDeployment(resp.Deployments, "4"); dep == nil || dep.IsRollback {
		t.Errorf("forward deploy after a rollback must not itself be flagged as rollback")
	}

	// the whole chain (v1 original, v1-content rollback copy at v3, v4) must
	// still reconstruct correctly end to end.
	cases := map[uint32]map[string]any{
		1: v1Data,
		2: v2Data,
		3: v1Data,
		4: v4Data,
	}
	for version, data := range cases {
		built := buildTestResourceContent(sc, projectKey, KindConfig, "", false, verUint(version))
		want := expectedConfigJSON(t, data)
		if built.Content != want {
			t.Errorf("version %d content mismatch after roll-forward: got %q, want %q", version, built.Content, want)
		}
	}
}

func TestDeployResourceHandler_RollbackDiffBaseUsesHighestNotActive(t *testing.T) {
	// Regression test for the specific design nuance: the new rollback
	// version's diff must be computed against the *highest* existing
	// version (so buildResource's sequential replay stays valid), while the
	// rollback_from metadata label reflects the *active* version — these
	// can differ when newer versions were created but never deployed.
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	v1Data := map[string]any{"x": "1"}
	v2Data := map[string]any{"x": "2"}
	v3Data := map[string]any{"x": "3"}

	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, v1Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, v2Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v3", 2, v3Data) // highest=3, none deployed yet

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "2") // active=2, highest still 3

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "1") // rollback to v1

	resp := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "4" {
		t.Fatalf("expected new version 4 (highest[3]+1) to become active, got %s", resp.ActiveVersion)
	}

	v4 := findDeployment(resp.Deployments, "4")
	if v4 == nil {
		t.Fatalf("version 4 missing from deployment list")
	}
	// metadata label reflects the active version (2) at the time of rollback...
	if v4.RollbackFrom != "2" {
		t.Errorf("expected rollback_from to reflect the active version (2), got %q", v4.RollbackFrom)
	}
	// ...even though the technical diff base was version 3 (the highest),
	// the reconstructed content must still exactly equal v1's content.
	want := expectedConfigJSON(t, v1Data)
	if built := buildTestResourceContent(sc, projectKey, KindConfig, "", false, verUint(4)); built.Content != want {
		t.Errorf("version 4 content mismatch: got %q, want %q", built.Content, want)
	}
}

// --- repeated-rollback no-op tests ---

func TestDeployResourceHandler_RepeatedRollbackToSameTargetIsNoOp(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	v1Data := map[string]any{"replicas": "1"}
	v2Data := map[string]any{"replicas": "2"}
	v3Data := map[string]any{"replicas": "3"}
	v4Data := map[string]any{"replicas": "4"}

	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, v1Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, v2Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v3", 2, v3Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v4", 3, v4Data)

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "4") // active=4
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "3") // rollback 4->3, creates v5, active=5

	resp := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "5" {
		t.Fatalf("expected active_version 5 after the first rollback, got %s", resp.ActiveVersion)
	}
	if len(resp.Deployments) != 5 {
		t.Fatalf("expected 5 deployments after the first rollback, got %d", len(resp.Deployments))
	}

	// version 5 IS "a rollback to version 3" already, so rolling back to
	// version 3 again must be a no-op: nothing new should be deployed.
	ctx := deployTestVersion(sc, "ns", "app", KindConfig, "", "3")
	if ctx.Response.StatusCode() != fasthttp.StatusConflict {
		t.Fatalf("expected 409 for a no-op rollback, got %d body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
	}

	var respMsg ResponseMessage
	if err := json.Unmarshal(ctx.Response.Body(), &respMsg); err != nil {
		t.Fatalf("failed to unmarshal response: %v body=%s", err, ctx.Response.Body())
	}
	wantMsg := "current version is already a rollback to version 3, nothing deployed"
	if respMsg.Message != wantMsg {
		t.Errorf("expected message %q, got %q", wantMsg, respMsg.Message)
	}

	resp = getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "5" {
		t.Errorf("a no-op rollback must not change the active version, got %s", resp.ActiveVersion)
	}
	if len(resp.Deployments) != 5 {
		t.Errorf("a no-op rollback must not create a new version, got %d deployments", len(resp.Deployments))
	}
	v5 := findDeployment(resp.Deployments, "5")
	if v5 == nil || v5.RollbackFrom != "4" || v5.RollbackTo != "3" {
		t.Errorf("version 5's rollback metadata must be untouched by the no-op attempt: %+v", v5)
	}

	want := expectedConfigJSON(t, v3Data)
	if built := buildTestResourceContent(sc, projectKey, KindConfig, "", true, nil); built.Content != want {
		t.Errorf("content mismatch after no-op rollback attempt: got %q, want %q", built.Content, want)
	}
}

func TestDeployResourceHandler_RollbackToDifferentOlderVersionAfterRollbackIsNotNoOp(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	v1Data := map[string]any{"replicas": "1"}
	v2Data := map[string]any{"replicas": "2"}
	v3Data := map[string]any{"replicas": "3"}
	v4Data := map[string]any{"replicas": "4"}

	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, v1Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, v2Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v3", 2, v3Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v4", 3, v4Data)

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "4") // active=4
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "3") // rollback 4->3, creates v5, active=5

	// rolling back to version 2 (not 3) while active is "a rollback to 3"
	// is a genuinely different target — must perform a real rollback.
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "2")

	resp := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "6" {
		t.Fatalf("expected a new version 6 to be created and activated, got %s", resp.ActiveVersion)
	}
	if len(resp.Deployments) != 6 {
		t.Fatalf("expected 6 deployments, got %d", len(resp.Deployments))
	}
	v6 := findDeployment(resp.Deployments, "6")
	if v6 == nil || !v6.IsRollback || v6.RollbackFrom != "5" || v6.RollbackTo != "2" {
		t.Errorf("unexpected version 6 metadata: %+v", v6)
	}

	want := expectedConfigJSON(t, v2Data)
	if built := buildTestResourceContent(sc, projectKey, KindConfig, "", true, nil); built.Content != want {
		t.Errorf("content mismatch: got %q, want %q", built.Content, want)
	}
}

func TestDeployResourceHandler_ForwardDeployThenSameRollbackTargetIsNotNoOp(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	v1Data := map[string]any{"replicas": "1"}
	v2Data := map[string]any{"replicas": "2"}
	v3Data := map[string]any{"replicas": "3"}
	v4Data := map[string]any{"replicas": "4"}

	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, v1Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, v2Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v3", 2, v3Data)
	createTestResourceDeployment(t, sc, "ns", "app", "", "v4", 3, v4Data)

	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "4") // active=4
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "3") // rollback 4->3, creates v5, active=5

	// deploying an even older version (4) than the current active (5) is
	// itself a genuine new rollback, since the active record (5) rolled
	// back to 3, not to 4: creates v6 with v4's content.
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "4")

	resp := getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "6" {
		t.Fatalf("expected active_version 6, got %s", resp.ActiveVersion)
	}

	// now roll back to version 3 again: the active record (6) is a rollback
	// from 5 to 4, NOT to 3, so this must be a real rollback, not a no-op.
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "3")

	resp = getTestDeployments(t, sc, "ns", "app", KindConfig, "")
	if resp.ActiveVersion != "7" {
		t.Fatalf("expected a new version 7 to be created and activated, got %s", resp.ActiveVersion)
	}
	v7 := findDeployment(resp.Deployments, "7")
	if v7 == nil || !v7.IsRollback || v7.RollbackFrom != "6" || v7.RollbackTo != "3" {
		t.Errorf("unexpected version 7 metadata: %+v", v7)
	}

	want := expectedConfigJSON(t, v3Data)
	if built := buildTestResourceContent(sc, projectKey, KindConfig, "", true, nil); built.Content != want {
		t.Errorf("content mismatch: got %q, want %q", built.Content, want)
	}
}

// --- GetDeploymentHandler contract test ---

func TestGetDeploymentHandler_ListsDescendingWithActiveVersionAndRollbackMetadata(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")

	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"a": "1"})
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, map[string]any{"a": "2"})
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "2")
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "1") // rollback -> v3

	resp := getTestDeployments(t, sc, "ns", "app", KindConfig, "")

	if len(resp.Deployments) != 3 {
		t.Fatalf("expected 3 deployments, got %d", len(resp.Deployments))
	}
	// GetDeploymentHandler's "all" case walks the cursor from Last() to
	// First(), so results must come back highest-version-first.
	wantOrder := []string{"3", "2", "1"}
	for i, want := range wantOrder {
		if resp.Deployments[i].Version != want {
			t.Errorf("deployments[%d].Version = %q, want %q (full order: %v)", i, resp.Deployments[i].Version, want, wantOrder)
		}
	}
	if resp.ActiveVersion != "3" {
		t.Errorf("expected active_version 3, got %s", resp.ActiveVersion)
	}

	v3 := findDeployment(resp.Deployments, "3")
	if v3 == nil || !v3.IsRollback || v3.RollbackFrom != "2" || v3.RollbackTo != "1" {
		t.Errorf("unexpected version 3 metadata: %+v", v3)
	}
	if v1 := findDeployment(resp.Deployments, "1"); v1 == nil || v1.IsRollback {
		t.Errorf("version 1 should not be flagged as rollback")
	}
}

// --- audit trail (async) ---

func TestDeployResourceHandler_RollbackAuditEvent(t *testing.T) {
	sc, _ := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindConfig, "")
	createTestResourceDeployment(t, sc, "ns", "app", "", "v1", 0, map[string]any{"a": "1"})
	createTestResourceDeployment(t, sc, "ns", "app", "", "v2", 1, map[string]any{"a": "2"})
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "2")
	// addAuditEvent keys entries by second-granularity RFC3339 timestamp, so
	// two events within the same wall-clock second overwrite each other;
	// space the two deploys out so both survive independently.
	time.Sleep(1100 * time.Millisecond)
	mustDeployTestVersion(t, sc, "ns", "app", KindConfig, "", "1") // rollback

	// addAuditEvent runs in a background goroutine; poll briefly for it.
	deadline := time.Now().Add(2 * time.Second)
	var rollbackEvent *v1.AuditEvent
	for time.Now().Before(deadline) {
		ctx := &fasthttp.RequestCtx{}
		sc.GetAuditEvents(ctx)
		var events []v1.AuditEvent
		if err := json.Unmarshal(ctx.Response.Body(), &events); err != nil {
			t.Fatalf("failed to unmarshal audit events: %v", err)
		}
		for i := range events {
			if events[i].Action == "rollback" {
				rollbackEvent = &events[i]
				break
			}
		}
		if rollbackEvent != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if rollbackEvent == nil {
		t.Fatalf("expected a rollback audit event to be recorded")
	}
	details, ok := rollbackEvent.Details.(map[string]any)
	if !ok {
		t.Fatalf("expected details to be a map, got %T", rollbackEvent.Details)
	}
	if details["rollback_from"] != "2" || details["rollback_to"] != "1" {
		t.Errorf("unexpected audit details: %+v", details)
	}
}

// --- named (misc) resource coverage ---

func TestDeployResourceHandler_Rollback_MiscResource(t *testing.T) {
	sc, projectKey := newLifecycleTestCore(t, "ns", "app")
	createTestResource(t, sc, "ns", "app", KindMisc, "notes.txt")

	createTestDeployment(t, sc, "ns", "app", KindMisc, "notes.txt", "v1", 0, map[string]any{"data": "hello"})
	createTestDeployment(t, sc, "ns", "app", KindMisc, "notes.txt", "v2", 1, map[string]any{"data": "hello world"})

	mustDeployTestVersion(t, sc, "ns", "app", KindMisc, "notes.txt", "2")
	mustDeployTestVersion(t, sc, "ns", "app", KindMisc, "notes.txt", "1") // rollback

	resp := getTestDeployments(t, sc, "ns", "app", KindMisc, "notes.txt")
	if resp.ActiveVersion != "3" {
		t.Fatalf("expected active_version 3, got %s", resp.ActiveVersion)
	}
	v3 := findDeployment(resp.Deployments, "3")
	if v3 == nil || !v3.IsRollback || v3.RollbackFrom != "2" || v3.RollbackTo != "1" {
		t.Fatalf("unexpected version 3 metadata: %+v", v3)
	}

	built := buildTestResourceContent(sc, projectKey, KindMisc, "notes.txt", false, verUint(3))
	if built.Content != "hello" {
		t.Errorf("expected rolled-back content %q, got %q", "hello", built.Content)
	}
}
