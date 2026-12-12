package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/api"
	"github.com/sailorhq/sailor/internal/api/handlertest"
	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/signal"
	"github.com/sailorhq/sailor/internal/signal/signaltest"
	"github.com/sailorhq/sailor/internal/store"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// TestReportConsumer_RoundTripsThroughListConsumers is the generic pipeline
// end to end: a consumer reports itself, and the read side reflects it --
// with no reference to a plug or a publish target anywhere in this path,
// which is what keeps the whole mechanism usable for any deployment shape.
func TestReportConsumer_RoundTripsThroughListConsumers(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedDeployedResource(t, "config", `{"n":1}`)

	body, err := json.Marshal(api.ConsumerReportRequest{
		Consumer: "app-7f8b9c-abcde", Version: "1",
		Digest: store.Digest([]byte(`{"n":1}`)), Details: map[string]any{"pod_ip": "10.0.0.1"},
	})
	require.NoError(t, err)

	reportCtx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", body)
	c.ReportConsumerHandler(reportCtx)
	assert.Equal(t, 200, reportCtx.Response.StatusCode())

	listCtx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.ListConsumersHandler(listCtx)
	assert.Equal(t, 200, listCtx.Response.StatusCode())

	var resp api.ConsumersResponse
	require.NoError(t, json.Unmarshal(listCtx.Response.Body(), &resp))

	require.Len(t, resp.Consumers, 1)
	assert.Equal(t, "app-7f8b9c-abcde", resp.Consumers[0].Consumer)
	assert.Equal(t, "1", resp.ActiveVersion)
	assert.False(t, resp.Consumers[0].Stale)
	assert.Equal(t, 1, resp.ConfirmedCount,
		"the reported digest matches the active release's own digest, so it must count as confirmed")
	assert.Equal(t, 0, resp.StaleCount)
	assert.Equal(t, "confirmed", resp.Consumers[0].Status)
}

// TestReportConsumer_UnknownResourceIs404 confirms the report endpoint
// doesn't silently create a sighting for a resource that doesn't exist.
func TestReportConsumer_UnknownResourceIs404(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))

	body, err := json.Marshal(api.ConsumerReportRequest{Consumer: "app-x", Digest: "sha256:aaa"})
	require.NoError(t, err)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "no-such-resource", body)
	c.ReportConsumerHandler(ctx)
	assert.Equal(t, 404, ctx.Response.StatusCode())
}

// TestReportConsumer_RequiresConsumer pins that an empty identity is
// rejected rather than silently stored under "".
func TestReportConsumer_RequiresConsumer(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedDeployedResource(t, "config", `{"n":1}`)

	body, err := json.Marshal(api.ConsumerReportRequest{Digest: "sha256:aaa"})
	require.NoError(t, err)

	ctx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", body)
	c.ReportConsumerHandler(ctx)
	assert.Equal(t, 400, ctx.Response.StatusCode())
}

// TestListConsumers_ClassifiesMismatchedDigestAsNotConfirmed pins the
// "confirmed" definition precisely: a fresh report whose digest does NOT
// match the active release's own digest must not count as confirmed, even
// though it's recent.
func TestListConsumers_ClassifiesMismatchedDigestAsNotConfirmed(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedDeployedResource(t, "config", `{"n":1}`)

	body, err := json.Marshal(api.ConsumerReportRequest{Consumer: "app-stale-content", Digest: "sha256:not-the-active-one"})
	require.NoError(t, err)
	reportCtx := c.Ctx(t, http.MethodPost, "payments", "checkout", "config", body)
	c.ReportConsumerHandler(reportCtx)
	require.Equal(t, 200, reportCtx.Response.StatusCode())

	listCtx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.ListConsumersHandler(listCtx)

	var resp api.ConsumersResponse
	require.NoError(t, json.Unmarshal(listCtx.Response.Body(), &resp))
	assert.Equal(t, 0, resp.ConfirmedCount)
	assert.False(t, resp.Consumers[0].Stale, "recent, just not on the active digest")
	assert.Equal(t, "mismatched", resp.Consumers[0].Status,
		"alive and reporting, just not on the active content -- distinct from both confirmed and stale")
}

// TestListConsumers_UsesPlugSuppliedDenominatorWhenAvailable is the Phase 2
// path end to end: a plug that supports consumer enumeration supplies a
// real "who should be reading this" list, live, and the response reflects
// both confirmed consumers and ones that were expected but never reported.
func TestListConsumers_UsesPlugSuppliedDenominatorWhenAvailable(t *testing.T) {
	rx := &signaltest.FakeRx{}
	rx.GetCapabilities = func(context.Context, *plugrpc.CapabilitiesRequest) (*plugrpc.CapabilitiesResponse, error) {
		return &plugrpc.CapabilitiesResponse{
			ProtocolVersion:             plugrpc.ProtocolVersion_PROTOCOL_VERSION_2,
			SupportsConsumerEnumeration: true,
		}, nil
	}
	rx.ListExpectedConsumers = func(context.Context, *plugrpc.TargetsRequest) (*plugrpc.ExpectedConsumersResponse, error) {
		return &plugrpc.ExpectedConsumersResponse{
			Ack: &plugrpc.AckResponse{Ok: true}, ConsumerIds: []string{"pod-a", "pod-b"},
		}, nil
	}
	port := signaltest.Serve(t, rx)

	plugs := signal.NewPlugManager(zaptest.NewLogger(t))
	plugs.Load(context.Background(), []v1.RxSetting{{Name: "fake-k8s", Port: port, Enabled: true}})

	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"), handlertest.WithPlugManager(plugs))
	c.SeedDeployedResource(t, "config", `{"n":1}`)

	require.NoError(t, c.Store.Begin(t.Context(), func(tx store.Tx) error {
		return tx.UpsertPublishTarget(c.Key(), store.PublishTarget{
			Resource: "config", TargetURI: "k8s://cluster/payments/configmap/config", Plug: "fake-k8s",
			SyncState: publishstatus.Pending,
		})
	}))
	require.NoError(t, c.Store.Begin(t.Context(), func(tx store.Tx) error {
		return tx.UpsertConsumerSighting(c.Key(), store.ConsumerSighting{
			Resource: "config", Consumer: "pod-a",
			Digest: store.Digest([]byte(`{"n":1}`)), ReportedAt: time.Now().UTC(),
		})
	}))

	listCtx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.ListConsumersHandler(listCtx)
	require.Equal(t, 200, listCtx.Response.StatusCode())

	var resp api.ConsumersResponse
	require.NoError(t, json.Unmarshal(listCtx.Response.Body(), &resp))

	require.NotNil(t, resp.ExpectedTotal, "a capable plug attached, so a real denominator must be present")
	assert.Equal(t, 2, *resp.ExpectedTotal)
	assert.Equal(t, []string{"pod-b"}, resp.MissingConsumers,
		"pod-a reported, pod-b was expected but never did")
}

// TestListConsumers_ClassifiesOldReportAsStale pins the freshness-window
// half of the classification independently of digest matching.
func TestListConsumers_ClassifiesOldReportAsStale(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedDeployedResource(t, "config", `{"n":1}`)

	require.NoError(t, c.Store.Begin(t.Context(), func(tx store.Tx) error {
		return tx.UpsertConsumerSighting(c.Key(), store.ConsumerSighting{
			Resource: "config", Consumer: "app-long-gone",
			Digest: store.Digest([]byte(`{"n":1}`)), ReportedAt: time.Now().UTC().Add(-time.Hour),
		})
	}))

	listCtx := c.Ctx(t, http.MethodGet, "payments", "checkout", "config", nil)
	c.ListConsumersHandler(listCtx)

	var resp api.ConsumersResponse
	require.NoError(t, json.Unmarshal(listCtx.Response.Body(), &resp))
	require.Len(t, resp.Consumers, 1)
	assert.True(t, resp.Consumers[0].Stale)
	assert.Equal(t, 0, resp.ConfirmedCount, "a stale report never counts as confirmed, matching digest or not")
	assert.Equal(t, 1, resp.StaleCount)
	assert.Equal(t, "stale", resp.Consumers[0].Status)
}

func TestListConsumers_EncryptedResourceMatchesPlaintextDigest(t *testing.T) {
	c := handlertest.NewCore(t, handlertest.WithProject("payments", "checkout"))
	c.SeedResource(t, "secrets", true)

	create := c.Ctx(t, http.MethodPut, "payments", "checkout", "secrets",
		[]byte(`{"desc":"v1","secret_data":{"api_key":"shh"},"local_version":0}`))
	c.CreateDeploymentHandler(create)
	require.Equal(t, 200, create.Response.StatusCode())

	deploy := c.Ctx(t, http.MethodPost, "payments", "checkout", "secrets", []byte(`{"version":"1"}`))
	c.DeployResourceHandler(deploy)
	require.Equal(t, 200, deploy.Response.StatusCode())

	// Consumer receives server-decrypted JSON and reports sha256(plaintextJSON).
	plainDigest := store.Digest([]byte(`{"api_key":"shh"}`))
	body, err := json.Marshal(api.ConsumerReportRequest{
		Consumer: "app-pod-1", Version: "1", Digest: plainDigest,
	})
	require.NoError(t, err)
	reportCtx := c.Ctx(t, http.MethodPost, "payments", "checkout", "secrets", body)
	c.ReportConsumerHandler(reportCtx)
	require.Equal(t, 200, reportCtx.Response.StatusCode())

	listCtx := c.Ctx(t, http.MethodGet, "payments", "checkout", "secrets", nil)
	c.ListConsumersHandler(listCtx)
	require.Equal(t, 200, listCtx.Response.StatusCode())

	var resp api.ConsumersResponse
	require.NoError(t, json.Unmarshal(listCtx.Response.Body(), &resp))
	require.Len(t, resp.Consumers, 1)
	assert.Equal(t, 1, resp.ConfirmedCount)
	assert.Equal(t, "confirmed", resp.Consumers[0].Status)
}
