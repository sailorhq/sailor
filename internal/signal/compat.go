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
	"errors"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/publishstatus"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"go.uber.org/zap"
)

// This file keeps the v0 handlers in cmd/sailor/ compiling against the new
// PlugManager. It is scaffolding with a known demolition date: Phase 7
// rewires the publish path onto Deploy() and this file goes with it.
//
// Keeping v0 building is not sentiment. conformance/capture runs the v0
// server to RE-RECORD the golden vectors, and those vectors are the only
// surviving description of the contract every CLI, SDK and console in
// production depends on. A v0 tree that does not compile means the vectors
// can never be regenerated — and this rewrite is measured against them.
//
// Everything here collapses a fan-out into a single error, which is the
// defect the new API exists to remove. That is acceptable only because these
// callers are being deleted; nothing new should use them.

// SailorTx is the interface v0's handlers hold the plug manager through.
type SailorTx interface {
	LoadV0(plugs []v1.RxSetting)
	FireDeploy(req *plugrpc.DeployRequest) error
	Cleanup()
}

// LoadV0 is Load without a context, for v0 callers that have none.
//
// Deprecated: use Load. Phase 7 removes this.
func (p *PlugManager) LoadV0(plugs []v1.RxSetting) {
	p.Load(context.Background(), plugs)
}

// FireDeploy fans the deploy out and collapses the result into one error,
// the way v0 did.
//
// Deprecated: use Deploy, which returns one result per plug. Collapsing a
// fan-out into a bool cannot express "mumbai applied, singapore unreachable"
// — the common real outcome — and that loss is why this signature is going
// away. Phase 7 removes it.
func (p *PlugManager) FireDeploy(req *plugrpc.DeployRequest) error {
	return p.collapse(p.Deploy(context.Background(), req))
}

// FireProjectCreate fans the project-create signal out.
//
// Deprecated: Phase 7 removes this.
func (p *PlugManager) FireProjectCreate(req *plugrpc.ProjectCreateRequest) error {
	p.mu.RLock()
	names := append([]string(nil), p.names...)
	clients := make([]plugrpc.RxClient, len(names))
	for i, name := range names {
		clients[i] = p.clients[name]
	}
	p.mu.RUnlock()

	ctx, cancel := context.WithTimeout(context.Background(), DefaultDeployTimeout)
	defer cancel()

	for i, name := range names {
		resp, err := clients[i].OnProjectCreateSignal(ctx, req)

		// Both halves checked before either is read. v0 wrote
		// `if !resp.Ok && policy == Fail`, which nil-dereferences whenever
		// the call failed under FailurePolicy: Ignore — the configuration
		// chosen precisely so that a failure would be harmless (C11).
		if err != nil {
			if p.FailurePolicyFor(name) == FailurePolicyFail {
				return err
			}
			p.Log.Warn("plug [OnProjectCreate] failed; ignored per its failure policy",
				zap.String("plug", name), zap.Error(err))
			continue
		}
		if !resp.GetOk() {
			if p.FailurePolicyFor(name) == FailurePolicyFail {
				return errors.New(resp.GetMessage())
			}
			p.Log.Warn("plug [OnProjectCreate] reported failure; ignored per its failure policy",
				zap.String("plug", name), zap.String("plug_message", resp.GetMessage()))
			continue
		}

		p.Log.Info("plug [OnProjectCreate] executed", zap.String("plug", name))
	}
	return nil
}

// Cleanup closes every connection.
//
// Deprecated: use Close.
func (p *PlugManager) Cleanup() { p.Close() }

// collapse reduces a fan-out to v0's single error, honouring each plug's
// failure policy.
//
// The lossiness is the point of the deprecation: a plug whose write was
// INDETERMINATE is reported here as success, because v0 had no third answer
// and inventing one would change v0's behaviour — which is the one thing the
// conformance vectors must not do. The new Deploy() keeps the distinction.
func (p *PlugManager) collapse(results []PlugResult) error {
	for _, r := range results {
		if p.FailurePolicyFor(r.Plug) != FailurePolicyFail {
			continue
		}
		if r.Reported.Outcome == publishstatus.OutcomeFailed ||
			r.Reported.Outcome == publishstatus.OutcomeRejected {
			if r.Message != "" {
				return errors.New(r.Message)
			}
			return errors.New("plug " + r.Plug + " failed to apply")
		}
	}
	return nil
}
