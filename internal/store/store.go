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

// Package store is Sailor's persistence boundary.
//
// # Why this interface exists
//
// v0's handlers reached directly into bbolt transactions, which made the
// storage engine un-swappable and the handlers un-testable without a real
// database file. Everything else in the v1 plan is gated behind introducing
// this seam.
//
// # Materialized content, diffs for verification only
//
// v0 stored each version as a diff-match-patch patch and rebuilt current
// content by replaying every patch from version 0 forward. diff-match-patch
// is a FUZZY patcher built for human text merge: PatchApply reports per-hunk
// success in a []bool that v0 discarded, so a partially-applied patch
// produced silently wrong config and served it. Reads were also O(entire
// history), on the hot path every pod hits.
//
// Here, Release.Content is the full, authoritative bytes for that version.
// Reads are O(1) and cannot be fuzzy. The diff is retained ONLY to show what
// changed in a version, and a Store MUST reject a release whose diff does not
// reproduce its content from the previous version — turning v0's silent
// corruption vector into a write-time integrity gate.
//
// # Scope
//
// This is the core slice the deployment lifecycle needs: projects, resources,
// releases, the active-version pointer and deployment history. App tokens,
// users, settings and audit land in later increments behind the same seam.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sailorhq/sailor/internal/publishstatus"
)

// Errors a Store returns. Callers match with errors.Is.
var (
	// ErrNotFound is any addressed object that does not exist.
	ErrNotFound = errors.New("store: not found")

	// ErrAlreadyExists is a create that collides with an existing object.
	ErrAlreadyExists = errors.New("store: already exists")

	// ErrVersionConflict is an optimistic-concurrency failure: the caller's
	// expected version is not the current one. v0 surfaced this as a generic
	// 500; keeping it a distinct error lets the handler decide what to do
	// without string-matching.
	ErrVersionConflict = errors.New("store: version conflict")

	// ErrDiffMismatch is a release whose diff does not reproduce its content
	// from the previous version. This is the integrity gate that replaces
	// v0's silently-discarded PatchApply result.
	ErrDiffMismatch = errors.New("store: diff does not reproduce content")
)

// ProjectKey identifies a project. v0 keys projects as "<ns>_<app>" and that
// spelling reaches the wire (GET /project/{projectKey}/resources), so it is
// preserved rather than re-invented.
type ProjectKey string

// NewProjectKey builds the key from its parts.
func NewProjectKey(ns, app string) ProjectKey { return ProjectKey(ns + "_" + app) }

// Project is a namespace/app pair.
type Project struct {
	Ns  string
	App string
}

// Key returns the project's storage key.
func (p Project) Key() ProjectKey { return NewProjectKey(p.Ns, p.App) }

// Resource is a named, versioned config object within a project.
type Resource struct {
	Name string
	// Encrypted is fixed at creation and decides whether deployment data
	// arrives as `data` or `secret_data`, and whether the k8s plug shapes the
	// target as a Secret.
	Encrypted bool
	// Lang selects the decoder used to validate content and to feed
	// Gatekeeper. Empty means "json", matching v0.
	Lang string
	// GatekeeperScript is JavaScript source, empty when no script is set.
	GatekeeperScript string
	// SettingRaw is the verbatim JSON of the resource's setting block
	// (`{"lang":...,"signals":{...}}`), preserved byte-for-byte the way
	// InstanceSettings.Raw preserves blocks v1 does not interpret.
	//
	// Lang is broken out as its own field because gatekeeper validation and
	// content decoding need it; Signals (per-plug signal suppression) has no
	// home elsewhere in this model, because nothing in v1 consumes it yet --
	// that wiring is later work. Storing it verbatim here means GET
	// .../setting reproduces what was last written exactly, without this
	// package pretending to understand a feature it does not yet implement.
	//
	// Defaults to "{}" when unset, never to empty string: an empty string is
	// not valid JSON, and a caller reading it back would fail to decode
	// something the resource is supposed to always have.
	SettingRaw string
	CreatedAt  time.Time
}

// ContentSource records how a version's Content came to exist, because the
// two ways differ in how much they can be trusted and that difference has to
// survive into the UI.
type ContentSource string

const (
	// ContentMaterialized means a writer handed Sailor these exact bytes and
	// the store persisted them. The normal case, and the only one v1 produces.
	ContentMaterialized ContentSource = "materialized"

	// ContentImportedFromDiff means sailimport REBUILT these bytes by
	// replaying v0's diff-match-patch chain from version 1 forward. The
	// reconstruction is checked hunk by hunk — v0 itself discarded those
	// flags — but a clean replay still only proves the chain is self-
	// consistent, not that it ever matched what the author deployed. No
	// independent witness to those bytes exists or can be recovered, so they
	// stay labelled rather than quietly joining the materialised ones.
	ContentImportedFromDiff ContentSource = "imported_from_diff"
)

// Valid reports whether c is a source the store will accept.
func (c ContentSource) Valid() bool {
	return c == ContentMaterialized || c == ContentImportedFromDiff
}

// NormalizeContentSource resolves the zero value to ContentMaterialized and
// rejects anything else it does not recognise.
//
// The lenient zero value is deliberate and the strictness around it is what
// keeps it honest: every v1 write path hands the store full content, so an
// unset field genuinely describes a materialised write. A *misspelt* one does
// not describe anything, and silently filing it as materialised is how an
// unverified row would acquire a trustworthy label.
func NormalizeContentSource(c ContentSource) (ContentSource, error) {
	if c == "" {
		return ContentMaterialized, nil
	}
	if !c.Valid() {
		return "", fmt.Errorf("unknown content source %q", c)
	}
	return c, nil
}

// Release is one immutable version of a resource's content.
//
// Content is authoritative. Diff is descriptive.
type Release struct {
	Version     uint32
	Description string
	// Content is the complete bytes for this version. Never reconstructed.
	Content []byte
	// ContentSource defaults to ContentMaterialized when unset: every v1
	// write path supplies full content, so that is what an unset field
	// honestly describes. sailimport is the only caller that sets anything
	// else, and it does so explicitly.
	ContentSource ContentSource
	// ContentDigest is "sha256:<hex>" over Content, computed by the Store on
	// write. Callers must not supply it.
	ContentDigest string
	// Diff describes what changed from the previous version. It is computed
	// BY the Store on write — callers must not supply it — and is never
	// replayed to produce Content.
	//
	// The Store self-verifies it: applying Diff to the previous version's
	// content must reproduce Content exactly, or the write is rejected with
	// ErrDiffMismatch. v0 computed the same kind of patch, applied it to
	// rebuild content, and discarded PatchApply's per-hunk success flags. Here
	// the patch is never load-bearing, and the check that would have caught
	// v0's corruption runs on every write.
	Diff string
	// IsRollback and the Rollback* fields reproduce v0's rollback bookkeeping
	// exactly: a rollback appends a NEW version whose number is
	// highest-existing + 1 (not active + 1), whose content mirrors the target,
	// and which records where it came from and where it went.
	IsRollback   bool
	RollbackFrom uint32
	RollbackTo   uint32
	CreatedBy    string
	CreatedAt    time.Time
}

// GatekeeperHistoryEntry is a script that was superseded by a newer one.
type GatekeeperHistoryEntry struct {
	Script    string
	UpdatedBy string
	UpdatedAt time.Time
}

// User is an account that can sign in.
type User struct {
	Email    string
	Username string
	// PasswordArgon2 is the PHC-formatted Argon2id verifier for Ideal v1.
	PasswordArgon2 string
	// PasswordHash holds legacy unsalted SHA-256 bytes only for migrated users
	// awaiting transparent first-login upgrade to PasswordArgon2.
	PasswordHash [32]byte
	Permissions  []string
	Roles        []string
	AllowedApps  []string
}

// AuditEvent records one mutating action.
type AuditEvent struct {
	Timestamp time.Time
	Username  string
	Namespace string
	App       string
	Action    string
	Details   map[string]any
}

// InstanceSettings is the instance-wide configuration record.
// Cryptographic root keys (SAILOR_MASTER_KEY) are never stored in the database;
// KeyCanary stores an HMAC fingerprint so boot fails fast on key mismatch.
type InstanceSettings struct {
	InstanceID string
	KeyCanary  string
	HostURL    string
	// Raw holds the blocks v1 carries as untyped JSON (oidc, s3, rxs, console,
	// manifest). Sensitive third-party fields (oidc.client_secret, s3.secretKey)
	// are sealed with vault.SealScoped before persistence.
	Raw map[string]any
}

// AuthTokenKind distinguishes human session tokens from project-scoped app tokens.
type AuthTokenKind string

const (
	AuthTokenUser AuthTokenKind = "user"
	AuthTokenApp  AuthTokenKind = "app"
)

// AuthToken is a hashed opaque bearer token stored in the auth_token table/collection.
// Only SHA-256(rawToken) is persisted; raw tokens are returned once at creation.
type AuthToken struct {
	ID         string
	TokenHash  string
	Kind       AuthTokenKind
	UserEmail  string
	ProjectKey ProjectKey
	Note       string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	Revoked    bool
}

// AppToken is a project-scoped, revocable credential's metadata record.
// Raw token strings are never stored or returned on list endpoints.
type AppToken struct {
	ID        string
	TokenHash string
	Note      string
	CreatedAt time.Time
	ExpiresAt time.Time
	Revoked   bool
}

// DeploymentHistoryEntry records one activation of a version.
type DeploymentHistoryEntry struct {
	Version      uint32
	DeployedBy   string
	DeployedAt   time.Time
	IsRollback   bool
	RollbackFrom uint32
	RollbackTo   uint32
}

// --- publishing ---
//
// Everything below this point is the durable half of the publish pipeline in
// internal/publish: what Sailor intended to write (Desired), what a plug
// claimed it wrote (Reported), and what an independent observation later
// found (Observed) — the three facts publishstatus.Derive reasons over, never
// merged, each written by a different actor at a different time.
//
// These types embed publishstatus's own Desired/Reported/Observed/SyncState
// rather than re-declaring equivalent fields, so there is exactly one
// definition of what those facts look like in the whole system.

// PublishIntent is Sailor's own record of one publish attempt: "version N of
// this resource was published, by whom, when" — independent of how many
// targets existed or how the fan-out across them went. Recorded even when
// there are zero targets to dispatch to, because it is Sailor's history of
// what was PUBLISHED, not a derivative of what plugs happened to be
// configured at the time.
type PublishIntent struct {
	// ID is generated by the caller (internal/publish), not the store, so it
	// is known BEFORE the write transaction opens and can be embedded in
	// every PublishDispatch row created alongside it, and later in the
	// DeployRequest.intent_id sent to each plug.
	ID        string
	Resource  string
	Version   uint32
	CreatedBy string
	CreatedAt time.Time
}

// PublishDispatch is one plug's copy of one intent: the outbox row that
// exists so the actual gRPC call can happen AFTER the write transaction
// commits, rather than inside it.
//
// This is the fix for v0's FireDeploy-inside-the-write-transaction defect: a
// target write that succeeded while the surrounding transaction then failed
// left the store and the target permanently disagreeing, with no record it
// had ever happened. Writing the dispatch row IN the transaction and
// performing the call AFTER commit means a crash in between is recoverable
// from this row, not silent.
type PublishDispatch struct {
	IntentID string
	Plug     string
	// TargetURI is empty until the dispatch actually runs — a plug's target
	// identity (its URI, kind, name) is something only the plug itself can
	// report, via DeployResponse.target, so it cannot be known at write-tx
	// time, only after the call returns.
	TargetURI string

	Attempt uint32
	Status  DispatchStatus

	Reported publishstatus.Reported
	Message  string
}

// DispatchStatus is a dispatch row's own lifecycle, distinct from
// publishstatus.SyncState: a dispatch tracks ONE call's progress
// (pending/applying/done), while SyncState tracks a TARGET's ongoing
// relationship with reality across many calls over time.
type DispatchStatus string

const (
	DispatchPending  DispatchStatus = "pending"
	DispatchApplying DispatchStatus = "applying"
	DispatchReported DispatchStatus = "reported"
)

// PublishTarget is the durable, per-(resource, plug, target) record that
// publishstatus.Derive reasons over. Desired is written in the publish
// write-transaction; Reported is written by the dispatcher right after a
// plug answers; Observed is written by the reconciler (internal/reconcile,
// not yet built) on its own independent schedule. SyncState and
// UnknownReason are Derive's OUTPUT, computed by the caller and validated —
// never recomputed — by the store.
type PublishTarget struct {
	Resource  string
	TargetURI string
	Plug      string
	// Kind is the plug-reported target kind ("configmap", "secret", ...),
	// carried here purely for display; it plays no part in SyncState.
	Kind string

	Desired  publishstatus.Desired
	Reported publishstatus.Reported
	Observed publishstatus.Observed

	SyncState     publishstatus.SyncState
	UnknownReason publishstatus.UnknownReason
}

// ConsumerSighting is one consumer's self-reported "I am currently serving
// this resource at this version" — the half of "is it actually deployed"
// that no plug can answer on its own, since a plug can only prove a target
// OBJECT (a ConfigMap, an S3 object) holds the right bytes, never that any
// consumer has actually loaded them. Keyed by (resource, Consumer): a
// consumer reports its own current state, not a history of past ones, so
// this is upsert-by-key like PublishTarget, never an append-only log like
// DriftEvent.
//
// Deliberately carries no reference to a plug or a publish target — this is
// what keeps it generic across every deployment shape (Kubernetes, S3,
// anything else): the reporting mechanism and its storage don't change
// based on what's deployed behind the resource.
type ConsumerSighting struct {
	Resource string
	// Consumer is a free-text identity the caller chooses — typically a
	// hostname, which in Kubernetes equals the pod name by default. Opaque
	// to the store; never parsed or validated here.
	Consumer string
	// Version is best-effort and may be empty: some fetch modes (reading a
	// locally mounted volume, for instance) have no version number to
	// report at all. Digest is the one fact every consumer can always
	// compute, so it is the primary signal; Version is a secondary,
	// when-available one.
	Version string
	Digest  string
	// Details is a free-form, opaque blob — e.g. pod_name/pod_ip/node_name
	// when available — carried verbatim, the same way RxSetting.BootConfig
	// is: this store has no opinion on its shape.
	Details    map[string]any
	ReportedAt time.Time
}

// DriftKind narrows a DriftEvent to one of the two findings the reconciler
// (internal/reconcile) ever reports a drift event for — never a transport
// failure or an unverifiable target, which are reported only as the
// standing SyncState, not an event.
type DriftKind string

const (
	DriftKindDrifted DriftKind = "drifted"
	DriftKindMissing DriftKind = "missing"
)

// DriftEvent is an append-only record of one observation that found a
// target no longer matching what Sailor published. Written exactly once per
// finding — the reconciler's job is to detect and report, never to write to
// a target (decision 10), and this is half of "report": the standing
// SyncState on PublishTarget is "what is true right now", this is "what
// happened and when", which a status column alone cannot answer once the
// state has moved on again.
type DriftEvent struct {
	Resource  string
	TargetURI string
	Kind      DriftKind
	// Detail is free text: for Drifted, the owner/field-manager that wrote
	// the unexpected content when known, so "a human ran kubectl edit" is
	// distinguishable from "another controller is fighting us".
	Detail     string
	DetectedAt time.Time
}

// ErrSyncStateInvariant is returned when a caller tries to persist a
// PublishTarget whose SyncState does not follow from its own Desired/
// Reported/Observed facts — the Go-level half of the in_sync_requires_match
// guarantee pgstore also enforces with a real CHECK constraint. Two
// enforcement points, not one, because an application-level bug and a
// hand-run UPDATE statement are different failure modes and each needs its
// own backstop.
var ErrSyncStateInvariant = errors.New("store: SyncState does not follow from Desired/Reported/Observed")

// Store is the persistence boundary.
//
// Every method takes a context. Implementations must honour cancellation,
// because v0's habit of passing context.TODO() into unbounded work is one of
// the things this rewrite is correcting.
type Store interface {
	// Begin opens a transaction. The callback's error aborts it, and an
	// aborted transaction must leave NO partial write — the contract suite
	// tests this directly, because "a blocked rollback is fully atomic" is a
	// behaviour v0's own tests assert at the HTTP layer.
	Begin(ctx context.Context, fn func(Tx) error) error

	// Close releases resources.
	Close() error
}

// Tx is the transactional surface. Every read and write goes through one, so
// a caller cannot accidentally perform a multi-step operation non-atomically.
type Tx interface {
	// --- projects ---

	CreateProject(p Project) error
	GetProject(key ProjectKey) (Project, error)
	ListProjects() ([]Project, error)

	// --- resources ---

	CreateResource(key ProjectKey, r Resource) error
	GetResource(key ProjectKey, name string) (Resource, error)
	// PutResource updates an existing resource. Encrypted is immutable after
	// creation and an attempt to change it is an error.
	PutResource(key ProjectKey, r Resource) error
	ListResourceNames(key ProjectKey) ([]string, error)

	// --- releases ---

	// CreateRelease appends an immutable version.
	//
	// expectedLatest is the optimistic-concurrency check: it must equal the
	// current highest version, or the call fails with ErrVersionConflict. For
	// the first release of a resource it is 0.
	//
	// The Store assigns Version (highest + 1), computes ContentDigest, and
	// verifies that r.Diff reproduces r.Content from the previous version,
	// returning ErrDiffMismatch if it does not.
	CreateRelease(key ProjectKey, resource string, expectedLatest uint32, r Release) (Release, error)

	// GetRelease returns one version's full content. O(1), never replayed.
	GetRelease(key ProjectKey, resource string, version uint32) (Release, error)

	// ListReleases returns every version, HIGHEST VERSION FIRST.
	//
	// The ordering is a wire contract: GetDeploymentHandler walks v0's bbolt
	// cursor backwards and the console renders the result positionally.
	ListReleases(key ProjectKey, resource string) ([]Release, error)

	// LatestVersion is the highest version that exists, or 0 if none do.
	// Distinct from ActiveVersion: a resource can have versions created but
	// never activated.
	LatestVersion(key ProjectKey, resource string) (uint32, error)

	// --- active pointer ---

	// ActiveVersion is the version currently published, or 0 if none is.
	ActiveVersion(key ProjectKey, resource string) (uint32, error)

	// SetActiveVersion moves the pointer. The version must exist.
	SetActiveVersion(key ProjectKey, resource string, version uint32) error

	// --- deployment history ---

	// AppendDeploymentHistory records an activation.
	//
	// Keyed by (resource, version), unlike v0 which keyed history by version
	// alone and therefore collided across resources that reached the same
	// number. See BREAK-002.
	AppendDeploymentHistory(key ProjectKey, resource string, e DeploymentHistoryEntry) error

	// ListDeploymentHistory returns a version's activations, oldest first.
	ListDeploymentHistory(key ProjectKey, resource string, version uint32) ([]DeploymentHistoryEntry, error)

	// --- gatekeeper script history ---

	// AppendGatekeeperHistory records a script that has been superseded.
	//
	// Callers push the PREVIOUS script here when saving a new one, so the
	// very first save records nothing — there was no script to preserve.
	AppendGatekeeperHistory(key ProjectKey, resource string, e GatekeeperHistoryEntry) error

	// --- users ---

	PutUser(u User) error
	GetUser(email string) (User, error)

	// --- instance settings ---

	// GetSettings returns the instance settings, or ErrNotFound before they
	// are initialised.
	GetSettings() (InstanceSettings, error)
	PutSettings(s InstanceSettings) error

	// --- audit ---

	// AppendAudit records an action.
	//
	// v0 keyed audit entries by a second-granularity RFC3339 timestamp, so
	// two events in the same second silently overwrote each other — its own
	// tests sleep 1.1s to work around it. An append-only list cannot lose an
	// event that way.
	AppendAudit(e AuditEvent) error

	// ListAudit returns up to n events, NEWEST FIRST.
	ListAudit(n int) ([]AuditEvent, error)

	// --- app tokens ---

	// PutAppToken stores or replaces a token record, keyed by ID.
	PutAppToken(key ProjectKey, t AppToken) error

	// GetAppToken returns one token record.
	GetAppToken(key ProjectKey, id string) (AppToken, error)

	// ListAppTokens returns a project's tokens, NEWEST FIRST.
	ListAppTokens(key ProjectKey) ([]AppToken, error)

	// ListGatekeeperHistory returns superseded scripts, NEWEST FIRST.
	//
	// Opposite to deployment history, which is oldest-first. Both orderings
	// are wire contracts and neither is arbitrary: a reader wants the most
	// recent script first, and the full activation sequence in order.
	ListGatekeeperHistory(key ProjectKey, resource string) ([]GatekeeperHistoryEntry, error)

	// --- publishing ---

	// CreatePublishIntent records a publish attempt. ID must be unique and is
	// the caller's to generate; see PublishIntent.
	CreatePublishIntent(key ProjectKey, intent PublishIntent) error

	// GetPublishIntent returns one recorded intent.
	GetPublishIntent(key ProjectKey, id string) (PublishIntent, error)

	// CreatePublishDispatch writes one outbox row, inside the SAME
	// transaction as CreatePublishIntent and the domain write it accompanies.
	// The actual gRPC call happens after the transaction commits.
	CreatePublishDispatch(key ProjectKey, d PublishDispatch) error

	// UpdatePublishDispatch records a dispatch's outcome after the call that
	// row represents has actually run. Matched by (IntentID, Plug) — a
	// dispatch has no TargetURI to match on until this call sets it, since
	// only the plug's own response reveals its target's real identity.
	UpdatePublishDispatch(key ProjectKey, d PublishDispatch) error

	// ListPublishDispatches returns every dispatch for one intent, in the
	// order they were created — which is fan-out order, not completion
	// order, so a partial result is still reported against a stable list.
	ListPublishDispatches(key ProjectKey, intentID string) ([]PublishDispatch, error)

	// UpsertPublishTarget writes or replaces one target's record, keyed by
	// (resource, TargetURI). Desired, Reported and Observed are independent
	// facts and a caller updating one must read the row first and carry the
	// others forward — this is a full replace, not a field-level merge.
	//
	// SyncState and UnknownReason must already be the output of
	// publishstatus.Derive over the facts being written; the store validates
	// that invariant and returns ErrSyncStateInvariant rather than silently
	// trusting a caller that got it wrong. This is the Go-level half of the
	// same guarantee pgstore's in_sync_requires_match CHECK enforces at the
	// row level.
	UpsertPublishTarget(key ProjectKey, t PublishTarget) error

	// GetPublishTarget returns one target's record.
	GetPublishTarget(key ProjectKey, resource, targetURI string) (PublishTarget, error)

	// ListPublishTargets returns every target recorded for a resource, in no
	// particular order — callers needing a stable order sort what they get
	// back, the way the manager's own fan-out already does by plug name.
	ListPublishTargets(key ProjectKey, resource string) ([]PublishTarget, error)

	// UpsertConsumerSighting writes or replaces one consumer's record for a
	// resource, keyed by (resource, Consumer) — a full replace, not a
	// field-level merge, the same contract UpsertPublishTarget has.
	UpsertConsumerSighting(key ProjectKey, s ConsumerSighting) error

	// ListConsumerSightings returns every consumer recorded for a resource,
	// in no particular order. A known resource with no sightings yet
	// returns an empty slice; an unknown resource is ErrNotFound, matching
	// ListPublishTargets/ListDriftEvents' own convention.
	ListConsumerSightings(key ProjectKey, resource string) ([]ConsumerSighting, error)

	// AppendDriftEvent records one drift finding. Append-only: nothing ever
	// updates or removes a row here.
	AppendDriftEvent(key ProjectKey, e DriftEvent) error

	// ListDriftEvents returns up to n of a resource's most recent drift
	// events, newest first.
	ListDriftEvents(key ProjectKey, resource string, n int) ([]DriftEvent, error)

	// --- opaque auth tokens & release re-sealing ---

	// PutAuthToken upserts an opaque token record keyed by ID (with unique TokenHash).
	PutAuthToken(tok AuthToken) error

	// GetAuthTokenByHash looks up a bearer token by its hex SHA-256 hash.
	GetAuthTokenByHash(tokenHash string) (AuthToken, error)

	// RevokeAuthToken marks the token with the given ID revoked.
	RevokeAuthToken(id string) error

	// RevokeUserTokens marks all active user tokens for email revoked.
	RevokeUserTokens(email string) error

	// UpdateReleaseContent replaces an existing release's Content, ContentDigest,
	// and Diff in place (used during cryptographic key migration).
	UpdateReleaseContent(key ProjectKey, resource string, version uint32, content []byte, diff string) error
}

// ValidateSyncStateInvariant reports whether state is a value Derive could
// actually have produced from these facts — specifically, that IN SYNC never
// appears without an observation that actually matches. It does not
// re-derive the verdict (only publishstatus.Derive does that, and it also
// needs a Capability, a TTL and the current time, none of which a Store
// method has reason to take); it only rules out the one state a wrong caller
// could use to manufacture a false green.
//
// Exported so both store backends enforce the identical rule rather than
// each encoding their own approximation of it.
func ValidateSyncStateInvariant(t PublishTarget) error {
	if t.SyncState == publishstatus.InSync {
		matches := t.Observed.Known &&
			t.Observed.Presence == publishstatus.PresencePresent &&
			t.Observed.PayloadDigest == t.Desired.PayloadDigest &&
			t.Observed.Version == t.Desired.Version &&
			!t.Observed.At.IsZero()
		if !matches {
			return fmt.Errorf("%w: target %q claims in_sync without a matching observation",
				ErrSyncStateInvariant, t.TargetURI)
		}
	}

	// The companion rule to in_sync_requires_match: UnknownReason is
	// present if and only if SyncState is Unknown. A reason with no Unknown
	// is stale data a caller forgot to clear when the verdict changed; an
	// Unknown with no reason throws away the one thing ("never_observed",
	// "plug_unreachable", ...) that would let an operator act on it.
	isUnknown := t.SyncState == publishstatus.Unknown
	hasReason := t.UnknownReason != publishstatus.ReasonNone
	if isUnknown != hasReason {
		return fmt.Errorf("%w: target %q has SyncState=%s and UnknownReason=%s, "+
			"which can only both or neither hold",
			ErrSyncStateInvariant, t.TargetURI, t.SyncState, t.UnknownReason)
	}

	return nil
}
