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

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"

	plugrpc "github.com/sailorhq/plug/sdk/proto"
	"github.com/sailorhq/sailor/internal/store"
	"github.com/sailorhq/sailor/pkg/vault"
	"github.com/valyala/fasthttp"
)

// consumerFreshnessWindow is how recent a sighting must be to count as
// "confirmed" rather than "stale" on the read side. 3x sailor-go's own
// heartbeat interval (10 minutes), so one or two missed heartbeats don't
// flip a healthy consumer to stale by themselves.
const consumerFreshnessWindow = 30 * time.Minute

// ConsumerReportRequest is the ack body sailor-go posts after successfully
// loading new content for a resource.
//
// Deliberately carries no reference to a plug or a publish target - this is
// what keeps the whole mechanism generic across any deployment shape
// (Kubernetes, S3, anything else): a consumer reports its own state, and
// nothing about this endpoint changes based on what's deployed behind the
// resource.
type ConsumerReportRequest struct {
	Consumer string         `json:"consumer"`
	Version  string         `json:"version,omitempty"`
	Digest   string         `json:"digest"`
	Details  map[string]any `json:"details,omitempty"`
}

// ReportConsumerHandler records one consumer's self-reported state for a
// resource. Authenticated the same way every other resource-scoped route a
// consumer SDK calls is - an app token scoped to this project, no elevated
// permission required (see routes.go's RBACConstraints for this route).
func (c *Core) ReportConsumerHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	var req ConsumerReportRequest
	if err := json.Unmarshal(p.Body, &req); err != nil {
		c.fail(ctx, http.StatusBadRequest, err.Error())
		return
	}
	if req.Consumer == "" {
		c.fail(ctx, http.StatusBadRequest, "consumer is required")
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	err := c.store.Begin(sctx, func(tx store.Tx) error {
		if _, err := tx.GetResource(p.ProjectKey, p.ResourceName); err != nil {
			return err
		}
		return tx.UpsertConsumerSighting(p.ProjectKey, store.ConsumerSighting{
			Resource: p.ResourceName, Consumer: req.Consumer, Version: req.Version,
			Digest: req.Digest, Details: req.Details, ReportedAt: time.Now().UTC(),
		})
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			c.fail(ctx, http.StatusNotFound, err.Error())
			return
		}
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	c.ok(ctx)
}

// ConsumerSightingView is one consumer's reported state, on the wire.
type ConsumerSightingView struct {
	Consumer   string         `json:"consumer"`
	Version    string         `json:"version,omitempty"`
	Digest     string         `json:"digest"`
	Details    map[string]any `json:"details,omitempty"`
	ReportedAt string         `json:"reported_at"`
	// Stale means this consumer hasn't reported within consumerFreshnessWindow
	// - it may still be running fine, this is just the honest answer to
	// "when did we last hear from it", not a claim that it's unhealthy.
	Stale bool `json:"stale"`
	// Status is the same confirmed/stale classification ListConsumersHandler
	// already computes for the aggregate counts below, carried per-sighting
	// too so a caller doesn't have to re-derive it. "mismatched" is the one
	// case the aggregate counts alone cannot show: a non-stale consumer whose
	// digest does not match the active release -- alive and reporting, just
	// not on the right content.
	Status string `json:"status"` // "confirmed" | "stale" | "mismatched"
}

// ConsumersResponse is GET .../consumers' body.
//
// This is useful and complete on its own even with no denominator: "12
// distinct consumers seen recently, all on the active version" is real
// signal whether or not 12 happens to be every consumer that exists.
// ExpectedTotal/MissingConsumers add that denominator when at least one
// attached plug supports enumerating its own expected consumers (today,
// only the k8s plug does) - a plug that can't (S3, for instance) simply
// leaves them unset, and the response degrades to the denominator-less view
// rather than claiming a false one.
type ConsumersResponse struct {
	// ActiveVersion is "" when the resource has never been activated - there
	// is then nothing a consumer's report could be confirmed against.
	ActiveVersion  string                 `json:"active_version,omitempty"`
	Consumers      []ConsumerSightingView `json:"consumers"`
	ConfirmedCount int                    `json:"confirmed_count"`
	StaleCount     int                    `json:"stale_count"`
	// ExpectedTotal is the number of distinct consumer identities at least
	// one capable plug reported as "should be reading this resource right
	// now" - omitted entirely when no attached plug supports enumeration.
	ExpectedTotal *int `json:"expected_total,omitempty"`
	// MissingConsumers are expected identities (per ExpectedTotal's source)
	// that have never reported at all - distinct from Stale, which is an
	// identity that HAS reported, just not recently.
	MissingConsumers []string `json:"missing_consumers,omitempty"`
}

// ListConsumersHandler returns every consumer that has reported for a
// resource, with a freshness-window-based confirmed/stale classification
// against the resource's own active release digest, enriched with a real
// expected-consumer denominator when any attached plug can supply one.
func (c *Core) ListConsumersHandler(ctx *fasthttp.RequestCtx) {
	p := extractParams(ctx)
	if !c.requireResourceParams(ctx, p) {
		return
	}

	sctx, cancel := c.storeCtx()
	defer cancel()

	var (
		sightings     []store.ConsumerSighting
		activeVersion uint32
		activeDigest  string
		encrypted     bool
		plugNames     []string
	)
	err := c.store.Begin(sctx, func(tx store.Tx) error {
		resource, err := tx.GetResource(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}
		encrypted = resource.Encrypted

		sightings, err = tx.ListConsumerSightings(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}
		activeVersion, err = tx.ActiveVersion(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}
		if activeVersion > 0 {
			release, err := tx.GetRelease(p.ProjectKey, p.ResourceName, activeVersion)
			if err != nil {
				return err
			}
			if resource.Encrypted {
				plain, decErr := vault.OpenScoped(c.settings.MasterKey, SecretScope(p.ProjectKey, p.ResourceName), release.Content)
				if decErr != nil {
					return decErr
				}
				activeDigest = store.Digest(plain)
			} else {
				activeDigest = release.ContentDigest
			}
		}

		targets, err := tx.ListPublishTargets(p.ProjectKey, p.ResourceName)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, t := range targets {
			if t.Plug != "" && !seen[t.Plug] {
				seen[t.Plug] = true
				plugNames = append(plugNames, t.Plug)
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			c.fail(ctx, http.StatusNotFound, err.Error())
			return
		}
		c.fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}

	now := time.Now().UTC()
	out := ConsumersResponse{Consumers: make([]ConsumerSightingView, 0, len(sightings))}
	if activeVersion > 0 {
		out.ActiveVersion = strconv.FormatUint(uint64(activeVersion), 10)
	}

	reportedBy := make(map[string]bool, len(sightings))
	for _, s := range sightings {
		reportedBy[s.Consumer] = true
		stale := now.Sub(s.ReportedAt) > consumerFreshnessWindow

		status := "mismatched"
		switch {
		case stale:
			status = "stale"
			out.StaleCount++
		case activeDigest != "" && s.Digest == activeDigest:
			status = "confirmed"
			out.ConfirmedCount++
		}

		out.Consumers = append(out.Consumers, ConsumerSightingView{
			Consumer: s.Consumer, Version: s.Version, Digest: s.Digest,
			Details: s.Details, ReportedAt: formatTime(s.ReportedAt), Stale: stale,
			Status: status,
		})
	}

	expected := c.expectedConsumers(p, encrypted, plugNames)
	if expected != nil {
		n := len(expected)
		out.ExpectedTotal = &n
		for _, id := range expected {
			if !reportedBy[id] {
				out.MissingConsumers = append(out.MissingConsumers, id)
			}
		}
	}

	writeJSON(ctx, http.StatusOK, out)
}

// expectedConsumers asks every attached plug that supports enumeration for
// its expected consumer set, live, and returns the union - or nil if no
// attached plug supports it at all (never an empty-but-present slice in
// that case, which would read as "zero consumers expected" rather than
// "unknown"). A plug that errors mid-call is skipped rather than failing
// the whole request: a live-but-partial denominator is still more useful
// than none, and this is explicitly best-effort, on-demand visibility, not
// the primary record of anything.
func (c *Core) expectedConsumers(p params, encrypted bool, plugNames []string) []string {
	if c.plugs == nil {
		return nil
	}

	union := map[string]bool{}
	anySupported := false
	req := &plugrpc.TargetsRequest{Ns: p.Ns, App: p.App, ResourceKey: p.ResourceName, Encrypted: encrypted}

	for _, name := range plugNames {
		caps, ok := c.plugs.CapabilitiesOf(name)
		if !ok || !caps.SupportsConsumerEnumeration {
			continue
		}
		pctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		result, err := c.plugs.ExpectedConsumers(pctx, name, req)
		cancel()
		if err != nil || result.Unsupported {
			continue
		}
		anySupported = true
		for _, id := range result.ConsumerIDs {
			union[id] = true
		}
	}

	if !anySupported {
		return nil
	}
	out := make([]string, 0, len(union))
	for id := range union {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}
