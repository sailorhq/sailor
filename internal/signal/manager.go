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

package signal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/publishstatus"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Failure policies, as spelled in instance settings.
const (
	FailurePolicyFail   = "Fail"
	FailurePolicyIgnore = "Ignore"
)

// ErrUnknownPlug is returned when a caller names a plug that was never
// loaded. A caller bug, distinct from a plug that is loaded but unwell.
var ErrUnknownPlug = errors.New("unknown plug")

// Timeouts. Deliberately finite: v0 used context.TODO() throughout, so a
// wedged plug blocked a request until the client gave up, holding a database
// transaction open while it did.
const (
	bootTimeout         = 10 * time.Second
	capabilitiesTimeout = 5 * time.Second
	// DefaultDeployTimeout applies when the caller's context has no deadline.
	DefaultDeployTimeout = 30 * time.Second
	// DefaultPlanTimeout is shorter than DefaultDeployTimeout on purpose: a
	// plan runs on the request path BEFORE anything is written, so Sailor can
	// still abort for free if it is slow -- but only for as long as that
	// freedom is worth waiting for. 5s/plug, per the design notes.
	DefaultPlanTimeout = 5 * time.Second
)

// PlugResult is one plug's answer to one signal.
//
// The fan-out returns a slice of these rather than a single error. v0's
// FireDeploy collapsed every plug into one error value, which cannot express
// "mumbai applied, singapore unreachable" -- the common real outcome. Neither
// success nor failure is true of that, and the operator needs to know which
// half is which.
type PlugResult struct {
	Plug string
	DeployResult
}

// PlugManager owns the connections to every configured plug and fans signals
// out across them.
//
// What changed from v0, beyond the nil-safety: the manager no longer decides
// whether a publish succeeded. It reports what each plug said, normalised,
// and the publish layer decides. That separation is what lets `partial` be a
// first-class outcome instead of a lossy bool.
type PlugManager struct {
	mu sync.RWMutex

	clients  map[string]plugrpc.RxClient
	settings map[string]v1.RxSetting
	caps     map[string]Capabilities
	conns    map[string]*grpc.ClientConn

	// names is sorted, so fan-out results come back in a stable order no
	// matter which plug answers first. Map iteration order would reshuffle
	// every log line and API response between publishes.
	names []string

	Log *zap.Logger

	// Now is injectable for tests. Normalize is pure and takes a timestamp,
	// so this is the only clock in the package.
	Now func() time.Time
}

func NewPlugManager(log *zap.Logger) *PlugManager {
	return &PlugManager{
		clients:  make(map[string]plugrpc.RxClient),
		settings: make(map[string]v1.RxSetting),
		caps:     make(map[string]Capabilities),
		conns:    make(map[string]*grpc.ClientConn),
		Log:      log,
		Now:      func() time.Time { return time.Now().UTC() },
	}
}

// Load dials every enabled plug, boots it, and negotiates its capabilities.
//
// A plug that cannot be reached or refuses to boot is left out of the active
// set rather than failing the whole load: one broken plug must not stop
// Sailor from starting, because Sailor starting is how the operator finds out
// the plug is broken.
func (p *PlugManager) Load(ctx context.Context, plugs []v1.RxSetting) {
	for _, rx := range plugs {
		if !rx.Enabled {
			p.Log.Warn("plug is disabled; none of its functionality will run",
				zap.String("plug", rx.Name))
			continue
		}
		p.loadOne(ctx, rx)
	}

	p.mu.Lock()
	p.names = p.names[:0]
	for name := range p.clients {
		p.names = append(p.names, name)
	}
	sort.Strings(p.names)
	p.mu.Unlock()
}

func (p *PlugManager) loadOne(ctx context.Context, rx v1.RxSetting) {
	conn, err := grpc.NewClient(
		"localhost:"+rx.Port,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		p.Log.Error("could not create a client for plug",
			zap.String("plug", rx.Name), zap.Error(err))
		return
	}
	client := plugrpc.NewRxClient(conn)

	bootConfig, err := json.Marshal(rx.BootConfig)
	if err != nil {
		p.Log.Error("plug boot config is not serialisable",
			zap.String("plug", rx.Name), zap.Error(err))
		_ = conn.Close()
		return
	}

	bootCtx, cancel := context.WithTimeout(ctx, bootTimeout)
	defer cancel()

	// Both halves checked. v0 read bootResp.Ok without looking at err at all,
	// so an unreachable plug nil-dereferenced during startup -- the worst
	// possible moment, since nothing is serving yet to report it.
	bootResp, err := client.OnBootSignal(bootCtx, &plugrpc.BootRequest{Config: bootConfig})
	if err != nil {
		p.Log.Error("plug did not answer the boot signal",
			zap.String("plug", rx.Name), zap.Error(err))
		_ = conn.Close()
		return
	}
	if !bootResp.GetOk() {
		p.Log.Error("plug reported a failed boot; it will receive no signals",
			zap.String("plug", rx.Name),
			zap.String("plug_message", bootResp.GetMessage()))
		// Close the connection: a plug that failed to initialise does not
		// need one held open, and v0 left these dangling.
		_ = conn.Close()
		return
	}

	caps := p.negotiate(ctx, rx.Name, client)

	p.mu.Lock()
	p.clients[rx.Name] = client
	p.settings[rx.Name] = rx
	p.caps[rx.Name] = caps
	p.conns[rx.Name] = conn
	p.mu.Unlock()

	fields := []zap.Field{
		zap.String("plug", rx.Name),
		zap.String("port", rx.Port),
		zap.Uint32("protocol", caps.ProtocolVersion),
		zap.Bool("can_observe", caps.SupportsObserve),
		zap.Bool("can_plan", caps.SupportsPlan),
	}
	if !caps.SupportsObserve {
		// Said at boot, every boot. A plug that cannot be observed means
		// every target behind it is permanently unverifiable, which is a
		// standing estate defect rather than a transient condition -- and
		// the kind of thing that becomes invisible if it is only ever
		// mentioned once in a changelog.
		p.Log.Warn("plug cannot be observed; its targets can never be confirmed "+
			"in sync and will report unknown(no_verify_capability)", fields...)
	} else {
		p.Log.Info("plug loaded", fields...)
	}
}

// negotiate asks a plug what it can do. The absence of the RPC is the answer:
// codes.Unimplemented means protocol 1, every capability false.
func (p *PlugManager) negotiate(ctx context.Context, name string, client plugrpc.RxClient) Capabilities {
	capCtx, cancel := context.WithTimeout(ctx, capabilitiesTimeout)
	defer cancel()

	resp, err := client.Capabilities(capCtx, &plugrpc.CapabilitiesRequest{})
	caps := NormalizeCapabilities(resp, err)

	if caps.Incoherent {
		p.Log.Warn("plug reported incoherent capabilities",
			zap.String("plug", name), zap.String("detail", caps.Note))
	}
	return caps
}

// CapabilitiesOf returns what was negotiated for a plug, and whether that
// plug is in the active set at all.
func (p *PlugManager) CapabilitiesOf(name string) (Capabilities, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	caps, ok := p.caps[name]
	if !ok {
		return Capabilities{}, false
	}
	return caps, true
}

// Names returns the active plugs in stable order.
func (p *PlugManager) Names() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]string(nil), p.names...)
}

// Close shuts every connection down.
func (p *PlugManager) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, conn := range p.conns {
		if err := conn.Close(); err != nil {
			p.Log.Warn("closing plug connection", zap.String("plug", name), zap.Error(err))
		}
		delete(p.conns, name)
	}
}

// --- fan-out ---

// Deploy fans the apply out across every active plug, concurrently, and
// returns one normalised result per plug in stable name order.
//
// It never returns an error. Every failure mode a plug can have -- refused,
// unreachable, timed out, lying -- is a PlugResult, because they are not the
// same thing and the caller has to be able to tell them apart. An error
// return would force them all back into one value, which is the collapse this
// package exists to undo.
func (p *PlugManager) Deploy(ctx context.Context, req *plugrpc.DeployRequest) []PlugResult {
	return p.fanOut(ctx, func(ctx context.Context, client plugrpc.RxClient) DeployResult {
		resp, err := client.OnDeploySignal(ctx, req)
		return NormalizeDeploy(resp, err, p.Now())
	})
}

// DeployCreate fires the create-time signal, which carries the same payload
// but does not publish.
func (p *PlugManager) DeployCreate(ctx context.Context, req *plugrpc.DeployRequest) []PlugResult {
	return p.fanOut(ctx, func(ctx context.Context, client plugrpc.RxClient) DeployResult {
		resp, err := client.OnDeployCreateSignal(ctx, req)
		return NormalizeDeploy(resp, err, p.Now())
	})
}

// PlanResult is one plug's answer to an OnDeployPlan dry run.
type PlanResult struct {
	Plug string
	PlanResponse
}

// Plan fans OnDeployPlan out across every active plug, concurrently, and
// returns one normalised result per plug in stable name order.
//
// Separate from fanOut/PlugResult rather than sharing them: a plan produces
// no Outcome, no WrittenDigest, no VerifiedReadback -- nothing was written --
// so forcing it through the write-shaped type would mean half its fields are
// permanently meaningless. Keeping the two paths concrete costs a second,
// smaller copy of the same fan-out loop; that is cheaper than a generic
// result type nobody can read without checking which fields apply.
func (p *PlugManager) Plan(ctx context.Context, req *plugrpc.DeployRequest) []PlanResult {
	p.mu.RLock()
	names := append([]string(nil), p.names...)
	clients := make([]plugrpc.RxClient, len(names))
	for i, name := range names {
		clients[i] = p.clients[name]
	}
	p.mu.RUnlock()

	if len(names) == 0 {
		return nil
	}

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultPlanTimeout)
		defer cancel()
	}

	results := make([]PlanResult, len(names))
	var wg sync.WaitGroup

	for i := range names {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					p.Log.Error("panic while planning against plug",
						zap.String("plug", names[i]), zap.Any("panic", r))
					results[i] = PlanResult{
						Plug: names[i],
						PlanResponse: PlanResponse{
							Health:     publishstatus.PlugHealthUnknown,
							Incoherent: true,
							Note:       fmt.Sprintf("panic while planning against plug: %v", r),
						},
					}
				}
			}()

			resp, err := clients[i].OnDeployPlan(ctx, req)
			results[i] = PlanResult{Plug: names[i], PlanResponse: NormalizePlan(resp, err)}
		}(i)
	}

	wg.Wait()
	return results
}

func (p *PlugManager) fanOut(
	ctx context.Context,
	call func(context.Context, plugrpc.RxClient) DeployResult,
) []PlugResult {
	p.mu.RLock()
	names := append([]string(nil), p.names...)
	clients := make([]plugrpc.RxClient, len(names))
	for i, name := range names {
		clients[i] = p.clients[name]
	}
	p.mu.RUnlock()

	if len(names) == 0 {
		return nil
	}

	// A deadline is always applied. v0 passed context.TODO() to every plug
	// call, so a wedged plug held the request -- and in the deploy path, an
	// open database transaction -- until the client gave up.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultDeployTimeout)
		defer cancel()
	}

	results := make([]PlugResult, len(names))
	var wg sync.WaitGroup

	for i := range names {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			// A panic in one plug's goroutine would otherwise kill the whole
			// process, taking the other plugs' results with it. The plug SDK
			// recovers panics on its own side too; this is the belt for that
			// pair of braces, because a panic here is just as fatal and the
			// client side is not covered by the plug's interceptor.
			defer func() {
				if r := recover(); r != nil {
					p.Log.Error("panic while signalling plug",
						zap.String("plug", names[i]), zap.Any("panic", r))
					results[i] = PlugResult{
						Plug: names[i],
						DeployResult: DeployResult{
							Reported: publishstatus.Reported{
								Known:   true,
								Outcome: publishstatus.OutcomeFailed,
								At:      p.Now(),
							},
							Health:     publishstatus.PlugHealthUnknown,
							Incoherent: true,
							Note:       fmt.Sprintf("panic while signalling plug: %v", r),
						},
					}
				}
			}()

			// Writing straight into results[i] rather than over a channel
			// keeps the order stable without a post-sort: the index is the
			// plug's position in the sorted name list.
			results[i] = PlugResult{Plug: names[i], DeployResult: call(ctx, clients[i])}
		}(i)
	}

	wg.Wait()

	for _, r := range results {
		p.logResult(r)
	}
	return results
}

func (p *PlugManager) logResult(r PlugResult) {
	fields := []zap.Field{
		zap.String("plug", r.Plug),
		zap.String("outcome", outcomeName(r.Reported.Outcome)),
		zap.Bool("verified_readback", r.Reported.VerifiedReadback),
		zap.Bool("indeterminate", r.Reported.Indeterminate),
	}
	if r.Message != "" {
		fields = append(fields, zap.String("plug_message", r.Message))
	}

	switch {
	case r.Incoherent:
		p.Log.Error("plug returned an incoherent response; this is a bug in that plug",
			append(fields, zap.String("detail", r.Note))...)
	case r.Reported.Indeterminate:
		p.Log.Warn("plug apply is indeterminate; it may or may not have landed",
			fields...)
	case r.Reported.Outcome == publishstatus.OutcomeFailed:
		p.Log.Error("plug apply failed", fields...)
	default:
		p.Log.Info("plug apply reported", fields...)
	}
}

func outcomeName(o publishstatus.ApplyOutcome) string {
	switch o {
	case publishstatus.OutcomeApplied:
		return "applied"
	case publishstatus.OutcomeNoChange:
		return "no_change"
	case publishstatus.OutcomeRejected:
		return "rejected"
	case publishstatus.OutcomeFailed:
		return "failed"
	case publishstatus.OutcomeSkipped:
		return "skipped"
	default:
		return "unspecified"
	}
}

// FailurePolicyFor reports whether a plug's failure should fail the publish.
func (p *PlugManager) FailurePolicyFor(name string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	s, ok := p.settings[name]
	if !ok {
		return FailurePolicyIgnore
	}
	if s.FailurePolicy.Signal.OnDeploy == FailurePolicyFail {
		return FailurePolicyFail
	}
	return FailurePolicyIgnore
}

// --- observation ---

// Observe asks one plug to read a target back.
//
// Scoped to a single plug rather than fanned out because observation is
// per-target: the reconciler walks targets, each of which belongs to exactly
// one plug, on cadences that differ per target.
func (p *PlugManager) Observe(ctx context.Context, name string, req *plugrpc.ObserveRequest) (ObserveResult, error) {
	p.mu.RLock()
	client, ok := p.clients[name]
	p.mu.RUnlock()

	if !ok {
		return ObserveResult{}, fmt.Errorf("%w: %q", ErrUnknownPlug, name)
	}

	resp, err := client.Observe(ctx, req)
	return NormalizeObserve(resp, err, p.Now()), nil
}

// ExpectedConsumers asks one plug which consumer identities should
// currently be reading a resource -- the ground-truth denominator "all N
// replicas confirmed" needs. Keyed the same way Targets is (ns/app/
// resource_key), not a pre-resolved TargetRef, so a caller needs nothing
// beyond what it already has for every other resource-scoped call. Callers
// should check CapabilitiesOf(name).SupportsConsumerEnumeration before
// calling this, the same way Observe callers check SupportsObserve; this
// method still degrades gracefully (Unsupported, not an error) if they
// don't.
func (p *PlugManager) ExpectedConsumers(ctx context.Context, name string, req *plugrpc.TargetsRequest) (ExpectedConsumersResult, error) {
	p.mu.RLock()
	client, ok := p.clients[name]
	p.mu.RUnlock()

	if !ok {
		return ExpectedConsumersResult{}, fmt.Errorf("%w: %q", ErrUnknownPlug, name)
	}

	resp, err := client.ExpectedConsumers(ctx, req)
	return NormalizeExpectedConsumers(resp, err), nil
}
