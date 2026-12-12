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

// Package publish is the transactional-outbox half of a publish: plan
// (dry-run fan-out, nothing written), record (intent/dispatch/desired-target
// rows, inside the caller's write transaction), and dispatch (the real apply,
// after that transaction has committed).
//
// It deliberately knows nothing about Gatekeeper or HTTP: Activate and
// Gatekeeper validation stay exactly where they were, in the handler and
// internal/deploy. This package only owns the parts C6 was about -- making
// the actual plug RPC happen outside any database transaction, and giving
// each plug's outcome its own durable, independently-queryable record instead
// of collapsing them into one bool.
//
// Dispatch here is SYNCHRONOUS, run inline on the request path right after
// commit. The full architecture calls for a background worker claiming
// dispatch rows via FOR UPDATE SKIP LOCKED with retries and backoff; that is
// Phase 9 territory. This is a deliberate, stated scope reduction for Phase
// 7, not an oversight -- the schema (status column, attempt counter) is
// already shaped to support the real worker later with no further migration.
package publish

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/publishstatus"
	"github.com/sailorhq/sailor/internal/signal"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/pkg/vault"
)

// Decrypt reconstructs plaintext from a stored encrypted resource's release
// content, ready to hand to Plan/Dispatch as DeployRequest.content.
//
// "Sailor decrypts, not the plug": having the plug decrypt would put the
// instance's KEK material on every plug host, which is exactly the
// key-distribution problem decision 6 removes, and would make the digest a
// plug attests to rather than one Sailor can independently verify.
func Decrypt(content []byte, secretKey, accessKey string) ([]byte, error) {
	secrets, err := vault.DecryptSecretData(content, secretKey, accessKey)
	if err != nil {
		return nil, fmt.Errorf("decrypting secret data: %w", err)
	}
	plain, err := json.Marshal(secrets)
	if err != nil {
		return nil, fmt.Errorf("marshalling decrypted secret data: %w", err)
	}
	return plain, nil
}

// Input is what both Plan and Dispatch need to build a DeployRequest.
// Content is always PLAINTEXT -- the caller runs Decrypt first for an
// encrypted resource.
type Input struct {
	Ns, App   string
	Resource  string
	Encrypted bool
	Version   uint32
	Content   []byte
}

func (in Input) deployRequest() *plugrpc.DeployRequest {
	return &plugrpc.DeployRequest{
		Ns:          in.Ns,
		App:         in.App,
		ResourceKey: in.Resource,
		Version:     in.Version,
		Content:     in.Content,
		Encrypted:   in.Encrypted,
	}
}

// contentDigest returns both forms of the same sha256 digest: the wire proto
// used in DeployRequest.content_digest, and the "sha256:<hex>" form stored on
// Desired.
func contentDigest(content []byte) (*plugrpc.Digest, publishstatus.Digest) {
	sum := sha256.Sum256(content)
	hexDigest := hex.EncodeToString(sum[:])
	return &plugrpc.Digest{Algo: "sha256", Hex: hexDigest}, publishstatus.Digest("sha256:" + hexDigest)
}

// PlanRejectedError is returned when a REQUIRED plug's dry run carries a
// blocking violation. The handler answers HTTP 500 for this rather than the
// 400 a dry-run rejection would naturally suggest -- decision 14 (absolute
// backwards compatibility of the HTTP API) outranks that tidiness, since v0
// never had a concept of a plan rejection at all and 500 is what its own
// deploy-time plug failures already produced.
type PlanRejectedError struct {
	Plug    string
	Message string
}

func (e *PlanRejectedError) Error() string {
	return fmt.Sprintf("plug %q rejected the plan: %s", e.Plug, e.Message)
}

// Result is Plan's answer: the per-plug dry-run results (used by RecordIntent
// to seed desired targets) and the Sailor-computed digest of what was sent.
type Result struct {
	Plugs  []signal.PlanResult
	Digest publishstatus.Digest
}

// Plan runs the OnDeployPlan dry-run fan-out and decides whether the publish
// may proceed. Nothing is written anywhere by this call; a rejection costs
// nothing to abort, which is the whole point of running it before any write
// transaction opens.
//
// A plug is "required" when its configured failure policy is Fail -- the
// same per-plug policy the real apply fan-out already honours. A required
// plug's blocking violation aborts the whole publish; an ignorable plug's
// does not, and rides along in the returned Result for the caller to surface
// as a warning if it chooses to.
func Plan(ctx context.Context, plugs *signal.PlugManager, in Input) (Result, error) {
	if plugs == nil {
		return Result{}, nil
	}

	digestProto, digest := contentDigest(in.Content)
	req := in.deployRequest()
	req.DryRun = true
	req.ContentDigest = digestProto

	results := plugs.Plan(ctx, req)
	if len(results) == 0 {
		return Result{Digest: digest}, nil
	}

	for _, r := range results {
		if r.Unsupported || r.OK {
			continue
		}
		if plugs.FailurePolicyFor(r.Plug) == signal.FailurePolicyFail {
			return Result{}, &PlanRejectedError{Plug: r.Plug, Message: planMessage(r)}
		}
	}

	return Result{Plugs: results, Digest: digest}, nil
}

func planMessage(r signal.PlanResult) string {
	if r.Message != "" {
		return r.Message
	}
	for _, v := range r.Violations {
		if v.Blocking {
			return v.Message
		}
	}
	return "plan rejected with no message"
}

// RecordIntent writes the intent, one dispatch row per planned plug, and a
// desired-only target row per planned target. Meant to run inside the SAME
// write transaction as Activate and Gatekeeper validation, so the whole
// publish commits or rolls back as one unit.
//
// Returns an empty intent ID when there were no plugs to plan against -- the
// zero-plugs case every existing conformance vector runs in, where the
// publish pipeline must be a complete no-op.
func RecordIntent(
	tx store.Tx, key store.ProjectKey, resource string, version uint32, by string,
	now time.Time, newIntentID func() string, plugs *signal.PlugManager, plan Result,
) (string, error) {
	if len(plan.Plugs) == 0 {
		return "", nil
	}

	intentID := newIntentID()
	if err := tx.CreatePublishIntent(key, store.PublishIntent{
		ID: intentID, Resource: resource, Version: version, CreatedBy: by, CreatedAt: now,
	}); err != nil {
		return "", fmt.Errorf("recording publish intent: %w", err)
	}

	for _, pr := range plan.Plugs {
		if pr.Unsupported {
			// A legacy plug was never asked to plan and will not be asked to
			// apply either -- it was not loaded as part of this fan-out, so
			// it gets no dispatch row and no target.
			continue
		}

		if err := tx.CreatePublishDispatch(key, store.PublishDispatch{
			IntentID: intentID, Plug: pr.Plug, Attempt: 0, Status: store.DispatchPending,
		}); err != nil {
			return "", fmt.Errorf("recording dispatch for plug %q: %w", pr.Plug, err)
		}

		desired := publishstatus.Desired{
			Known:         true,
			Version:       version,
			ContentDigest: plan.Digest,
			SetAt:         now,
		}
		if pr.RenderedDigest != "" {
			// The plug told us, at plan time, what it will actually render --
			// which may differ from what Sailor sent if an admission webhook
			// mutates content. That is what a future observation must match,
			// not Sailor's own digest.
			desired.PayloadDigest = pr.RenderedDigest
			desired.DigestSource = publishstatus.DigestPlugPlanned
		} else {
			desired.PayloadDigest = plan.Digest
			desired.DigestSource = publishstatus.DigestSailorComputed
		}

		// Full capability, not just Health: Derive's "no verify capability"
		// check (SupportsObserve) and digest-source reasoning depend on it,
		// and PlanResponse itself carries only what the dry-run exchange
		// said, not the capabilities negotiated at Load.
		caps, _ := plugs.CapabilitiesOf(pr.Plug)
		capability := caps.Capability()
		capability.Health = pr.Health

		for _, target := range pr.Targets {
			verdict := publishstatus.Derive(desired, publishstatus.Reported{}, publishstatus.Observed{},
				capability, 0, now)

			if err := tx.UpsertPublishTarget(key, store.PublishTarget{
				Resource:      resource,
				TargetURI:     target.URI,
				Plug:          pr.Plug,
				Kind:          target.Kind,
				Desired:       desired,
				SyncState:     verdict.State,
				UnknownReason: verdict.Reason,
			}); err != nil {
				return "", fmt.Errorf("recording desired target %q for plug %q: %w", target.URI, pr.Plug, err)
			}
		}
	}

	return intentID, nil
}

// DispatchReport is one plug's outcome from Dispatch, for the handler to fold
// into its response warnings.
type DispatchReport struct {
	Plug    string
	Outcome publishstatus.ApplyOutcome
	Message string
}

// Dispatch runs the real apply fan-out -- meant to be called AFTER the write
// transaction that ran RecordIntent has committed -- then records each
// plug's outcome against its dispatch and target rows.
//
// A no-op when intentID is empty: either there were no plugs configured, or
// every one was a legacy plug Plan skipped, in which case there is nothing
// to apply and nothing to record.
func Dispatch(
	ctx context.Context, plugs *signal.PlugManager, s store.Store,
	key store.ProjectKey, intentID string, in Input, now time.Time,
) ([]DispatchReport, error) {
	if intentID == "" {
		return nil, nil
	}

	req := in.deployRequest()
	req.IntentId = intentID
	req.Attempt = 1

	results := plugs.Deploy(ctx, req)
	reports := make([]DispatchReport, 0, len(results))

	err := s.Begin(ctx, func(tx store.Tx) error {
		for _, r := range results {
			dispatch := store.PublishDispatch{
				IntentID: intentID,
				Plug:     r.Plug,
				Attempt:  1,
				Status:   store.DispatchReported,
				Reported: r.Reported,
				Message:  r.Message,
			}
			if r.Target.URI != "" {
				dispatch.TargetURI = r.Target.URI
			}
			if err := tx.UpdatePublishDispatch(key, dispatch); err != nil {
				return fmt.Errorf("recording dispatch outcome for plug %q: %w", r.Plug, err)
			}
			reports = append(reports, DispatchReport{Plug: r.Plug, Outcome: r.Reported.Outcome, Message: r.Message})

			if err := updateTarget(tx, key, in.Resource, r, plugs, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return reports, nil
}

// updateTarget folds one plug's apply result into its target row(s),
// read-merging the Desired half that RecordIntent already wrote --
// UpsertPublishTarget is a full replace, not a field-level merge.
func updateTarget(
	tx store.Tx, key store.ProjectKey, resource string, r signal.PlugResult,
	plugs *signal.PlugManager, now time.Time,
) error {
	targets, err := tx.ListPublishTargets(key, resource)
	if err != nil {
		return fmt.Errorf("listing targets for plug %q: %w", r.Plug, err)
	}

	var match *store.PublishTarget
	if r.Target.URI != "" {
		for i := range targets {
			if targets[i].Plug == r.Plug && targets[i].TargetURI == r.Target.URI {
				match = &targets[i]
				break
			}
		}
	}
	if match == nil {
		// The plug did not echo a target URI (or it did not match anything
		// planned) -- fall back to the sole planned target for this plug, if
		// there is exactly one. With more than one candidate, which target
		// this result belongs to is genuinely ambiguous, and recording the
		// dispatch outcome above without guessing at a target is the honest
		// thing to do; it is also the case Phase 8's S3 plug (two targets
		// per plug) will need to revisit by having the plug always echo its
		// target URI.
		var sole *store.PublishTarget
		count := 0
		for i := range targets {
			if targets[i].Plug == r.Plug {
				sole = &targets[i]
				count++
			}
		}
		if count == 1 {
			match = sole
		}
	}
	if match == nil {
		return nil
	}

	caps, _ := plugs.CapabilitiesOf(r.Plug)
	capability := caps.Capability()
	capability.Health = r.Health

	verdict := publishstatus.Derive(match.Desired, r.Reported, match.Observed, capability, 0, now)

	match.Reported = r.Reported
	match.SyncState = verdict.State
	match.UnknownReason = verdict.Reason
	if r.Target.Kind != "" {
		match.Kind = r.Target.Kind
	}

	if err := tx.UpsertPublishTarget(key, *match); err != nil {
		return fmt.Errorf("recording reported state for target %q (plug %q): %w", match.TargetURI, r.Plug, err)
	}
	return nil
}
