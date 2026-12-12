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

// Package memstore is an in-memory store.Store for tests and local
// development.
//
// It is only trustworthy because it passes storetest.Run — the same contract
// the Postgres store must pass. Treat a divergence between the two as a bug
// in this package, never as a reason to weaken the suite.
//
// Transactions are implemented by snapshotting state on Begin and swapping it
// back on abort. That is O(size) per transaction and completely inappropriate
// for production, which is precisely why this package is not it; what it buys
// is that atomicity is structural rather than something each method has to
// remember to unwind.
package memstore

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/sailorhq/sailor/internal/store"
)

type resourceState struct {
	resource store.Resource
	releases map[uint32]store.Release
	latest   uint32
	active   uint32
	// history is keyed by version, NOT shared across resources. See BREAK-002.
	history map[uint32][]store.DeploymentHistoryEntry
	// gkHistory holds superseded gatekeeper scripts, oldest-appended first.
	// Reversed on read, since the wire contract is newest-first.
	gkHistory []store.GatekeeperHistoryEntry
}

type projectState struct {
	project   store.Project
	resources map[string]*resourceState
	// appTokens is keyed by ID (the JWT jti), which is also the revocation
	// key. Revoking updates in place rather than deleting, so the record
	// survives for audit.
	appTokens map[string]store.AppToken

	// publishIntents is keyed by PublishIntent.ID, unique across the whole
	// project (the caller-generated id doubles as the DeployRequest.intent_id
	// every dispatch to every plug carries).
	publishIntents map[string]store.PublishIntent
	// publishDispatches is keyed by intent id, in creation (fan-out) order --
	// not completion order, so a partial result is reported against a stable
	// list regardless of which plug answered first.
	publishDispatches map[string][]store.PublishDispatch
	// publishTargets is keyed by "<resource>\x00<targetURI>". NUL cannot
	// appear in either half, so this is injective without a struct key, which
	// Go maps do support but which would make every call site noisier for no
	// benefit here.
	publishTargets map[string]store.PublishTarget
	// consumerSightings is keyed by "<resource>\x00<consumer>", the same
	// NUL-joined scheme publishTargets uses.
	consumerSightings map[string]store.ConsumerSighting
	// driftEvents is append-only and oldest-first, mirroring state.audit.
	driftEvents []store.DriftEvent
}

func publishTargetKey(resource, targetURI string) string {
	return resource + "\x00" + targetURI
}

func consumerSightingKey(resource, consumer string) string {
	return resource + "\x00" + consumer
}

type state struct {
	projects   map[store.ProjectKey]*projectState
	users      map[string]store.User
	authTokens map[string]store.AuthToken // keyed by ID
	settings   *store.InstanceSettings
	// audit is append-only and oldest-first; reversed on read. v0 keyed it by
	// a second-granularity timestamp and lost same-second events.
	audit []store.AuditEvent
}

func newState() *state {
	return &state{
		projects:   map[store.ProjectKey]*projectState{},
		users:      map[string]store.User{},
		authTokens: map[string]store.AuthToken{},
	}
}

// clone deep-copies the world. Every mutable container is rebuilt, so a
// transaction cannot reach through a shared map or slice and corrupt the
// snapshot it would be rolled back to.
func (s *state) clone() *state {
	out := newState()

	for email, u := range s.users {
		cp := u
		cp.Roles = append([]string(nil), u.Roles...)
		cp.Permissions = append([]string(nil), u.Permissions...)
		cp.AllowedApps = append([]string(nil), u.AllowedApps...)
		out.users[email] = cp
	}
	for id, tok := range s.authTokens {
		out.authTokens[id] = tok
	}
	if s.settings != nil {
		cp := *s.settings
		cp.Raw = make(map[string]any, len(s.settings.Raw))
		for k, v := range s.settings.Raw {
			cp.Raw[k] = v
		}
		out.settings = &cp
	}
	out.audit = append([]store.AuditEvent(nil), s.audit...)

	for pk, p := range s.projects {
		np := &projectState{
			project:           p.project,
			resources:         map[string]*resourceState{},
			appTokens:         make(map[string]store.AppToken, len(p.appTokens)),
			publishIntents:    make(map[string]store.PublishIntent, len(p.publishIntents)),
			publishDispatches: make(map[string][]store.PublishDispatch, len(p.publishDispatches)),
			publishTargets:    make(map[string]store.PublishTarget, len(p.publishTargets)),
			consumerSightings: make(map[string]store.ConsumerSighting, len(p.consumerSightings)),
			driftEvents:       append([]store.DriftEvent(nil), p.driftEvents...),
		}
		for id, tok := range p.appTokens {
			np.appTokens[id] = tok
		}
		for id, intent := range p.publishIntents {
			np.publishIntents[id] = intent
		}
		for id, ds := range p.publishDispatches {
			np.publishDispatches[id] = append([]store.PublishDispatch(nil), ds...)
		}
		for k, tg := range p.publishTargets {
			np.publishTargets[k] = tg
		}
		for k, cs := range p.consumerSightings {
			np.consumerSightings[k] = cs
		}
		for rn, r := range p.resources {
			nr := &resourceState{
				resource:  r.resource,
				releases:  make(map[uint32]store.Release, len(r.releases)),
				latest:    r.latest,
				active:    r.active,
				history:   make(map[uint32][]store.DeploymentHistoryEntry, len(r.history)),
				gkHistory: append([]store.GatekeeperHistoryEntry(nil), r.gkHistory...),
			}
			for v, rel := range r.releases {
				cp := rel
				cp.Content = append([]byte(nil), rel.Content...)
				nr.releases[v] = cp
			}
			for v, hs := range r.history {
				nr.history[v] = append([]store.DeploymentHistoryEntry(nil), hs...)
			}
			np.resources[rn] = nr
		}
		out.projects[pk] = np
	}
	return out
}

// Store is an in-memory store.Store.
type Store struct {
	mu    sync.Mutex
	state *state
}

// New returns an empty Store.
func New() *Store { return &Store{state: newState()} }

// Close releases nothing; it exists to satisfy store.Store.
func (s *Store) Close() error { return nil }

// Begin runs fn against a snapshot and publishes it only on success.
//
// The lock is held for the whole transaction, which serialises writers. That
// is the strictest possible reading of the contract and keeps the fake from
// passing interleavings Postgres would reject.
func (s *Store) Begin(ctx context.Context, fn func(store.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	working := s.state.clone()
	tx := &memTx{state: working, ctx: ctx}

	if err := fn(tx); err != nil {
		// Discard the working copy; the committed state was never touched.
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.state = working
	return nil
}

type memTx struct {
	state *state
	ctx   context.Context
}

func (t *memTx) project(key store.ProjectKey) (*projectState, error) {
	p, ok := t.state.projects[key]
	if !ok {
		return nil, fmt.Errorf("%w: project %q", store.ErrNotFound, key)
	}
	return p, nil
}

func (t *memTx) resource(key store.ProjectKey, name string) (*resourceState, error) {
	p, err := t.project(key)
	if err != nil {
		return nil, err
	}
	r, ok := p.resources[name]
	if !ok {
		return nil, fmt.Errorf("%w: resource %q in %q", store.ErrNotFound, name, key)
	}
	return r, nil
}

// --- projects ---

func (t *memTx) CreateProject(p store.Project) error {
	key := p.Key()
	if _, ok := t.state.projects[key]; ok {
		return fmt.Errorf("%w: project %q", store.ErrAlreadyExists, key)
	}
	t.state.projects[key] = &projectState{
		project:           p,
		resources:         map[string]*resourceState{},
		appTokens:         map[string]store.AppToken{},
		publishIntents:    map[string]store.PublishIntent{},
		publishDispatches: map[string][]store.PublishDispatch{},
		publishTargets:    map[string]store.PublishTarget{},
		consumerSightings: map[string]store.ConsumerSighting{},
	}
	return nil
}

// --- drift events ---

func (t *memTx) AppendDriftEvent(key store.ProjectKey, e store.DriftEvent) error {
	p, err := t.project(key)
	if err != nil {
		return err
	}
	if e.DetectedAt.IsZero() {
		e.DetectedAt = time.Now().UTC()
	}
	p.driftEvents = append(p.driftEvents, e)
	return nil
}

func (t *memTx) ListDriftEvents(key store.ProjectKey, resource string, n int) ([]store.DriftEvent, error) {
	p, err := t.project(key)
	if err != nil {
		return nil, err
	}
	if n <= 0 {
		return []store.DriftEvent{}, nil
	}

	out := make([]store.DriftEvent, 0, n)
	for i := len(p.driftEvents) - 1; i >= 0 && len(out) < n; i-- {
		if p.driftEvents[i].Resource == resource {
			out = append(out, p.driftEvents[i])
		}
	}
	return out, nil
}

func (t *memTx) GetProject(key store.ProjectKey) (store.Project, error) {
	p, err := t.project(key)
	if err != nil {
		return store.Project{}, err
	}
	return p.project, nil
}

func (t *memTx) ListProjects() ([]store.Project, error) {
	out := make([]store.Project, 0, len(t.state.projects))
	for _, p := range t.state.projects {
		out = append(out, p.project)
	}
	// Deterministic order: map iteration is randomised, and a list endpoint
	// that reshuffles between calls is a wire difference nobody intended.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Ns != out[j].Ns {
			return out[i].Ns < out[j].Ns
		}
		return out[i].App < out[j].App
	})
	return out, nil
}

// --- resources ---

func (t *memTx) CreateResource(key store.ProjectKey, r store.Resource) error {
	p, err := t.project(key)
	if err != nil {
		return err
	}
	if _, ok := p.resources[r.Name]; ok {
		return fmt.Errorf("%w: resource %q in %q", store.ErrAlreadyExists, r.Name, key)
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	if r.SettingRaw == "" {
		r.SettingRaw = "{}"
	}
	p.resources[r.Name] = &resourceState{
		resource: r,
		releases: map[uint32]store.Release{},
		history:  map[uint32][]store.DeploymentHistoryEntry{},
	}
	return nil
}

func (t *memTx) GetResource(key store.ProjectKey, name string) (store.Resource, error) {
	r, err := t.resource(key, name)
	if err != nil {
		return store.Resource{}, err
	}
	return r.resource, nil
}

func (t *memTx) PutResource(key store.ProjectKey, r store.Resource) error {
	existing, err := t.resource(key, r.Name)
	if err != nil {
		return err
	}
	// Encrypted decides how every stored release is interpreted, so flipping
	// it would reinterpret bytes that already exist. v0 exposes no endpoint
	// to change it; the store refuses outright.
	if existing.resource.Encrypted != r.Encrypted {
		return fmt.Errorf("resource %q: Encrypted is immutable after creation "+
			"(it determines how every existing release is interpreted)", r.Name)
	}
	r.CreatedAt = existing.resource.CreatedAt
	if r.SettingRaw == "" {
		r.SettingRaw = "{}"
	}
	existing.resource = r
	return nil
}

func (t *memTx) ListResourceNames(key store.ProjectKey) ([]string, error) {
	p, err := t.project(key)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(p.resources))
	for name := range p.resources {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// --- releases ---

func (t *memTx) CreateRelease(
	key store.ProjectKey, resource string, expectedLatest uint32, r store.Release,
) (store.Release, error) {
	rs, err := t.resource(key, resource)
	if err != nil {
		return store.Release{}, err
	}

	if rs.latest != expectedLatest {
		return store.Release{}, fmt.Errorf(
			"%w: expected latest version %d, current is %d",
			store.ErrVersionConflict, expectedLatest, rs.latest)
	}

	var prev []byte
	if rs.latest > 0 {
		prev = rs.releases[rs.latest].Content
	}

	content := append([]byte(nil), r.Content...)

	source, err := store.NormalizeContentSource(r.ContentSource)
	if err != nil {
		return store.Release{}, err
	}

	// Computed by the store, never accepted from the caller: the digest and
	// the diff are facts about the stored bytes, not claims about them.
	r.Version = rs.latest + 1
	r.ContentSource = source
	r.Content = content
	r.ContentDigest = store.Digest(content)
	r.Diff = store.MakeDiff(prev, content)
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}

	// The write-time integrity gate. Content is authoritative so a bad diff
	// cannot corrupt what is served, but a differ that misbehaves is worth
	// refusing the write over -- it is the signal v0 discarded.
	if err := store.VerifyDiff(prev, content, r.Diff); err != nil {
		return store.Release{}, err
	}

	rs.releases[r.Version] = r
	rs.latest = r.Version
	return r, nil
}

func (t *memTx) GetRelease(key store.ProjectKey, resource string, version uint32) (store.Release, error) {
	rs, err := t.resource(key, resource)
	if err != nil {
		return store.Release{}, err
	}
	rel, ok := rs.releases[version]
	if !ok {
		return store.Release{}, fmt.Errorf("%w: %q version %d", store.ErrNotFound, resource, version)
	}
	rel.Content = append([]byte(nil), rel.Content...)
	return rel, nil
}

func (t *memTx) ListReleases(key store.ProjectKey, resource string) ([]store.Release, error) {
	rs, err := t.resource(key, resource)
	if err != nil {
		return nil, err
	}
	out := make([]store.Release, 0, len(rs.releases))
	for _, rel := range rs.releases {
		cp := rel
		cp.Content = append([]byte(nil), rel.Content...)
		out = append(out, cp)
	}
	// Highest first: a wire contract, not a convenience.
	sort.Slice(out, func(i, j int) bool { return out[i].Version > out[j].Version })
	return out, nil
}

func (t *memTx) LatestVersion(key store.ProjectKey, resource string) (uint32, error) {
	rs, err := t.resource(key, resource)
	if err != nil {
		return 0, err
	}
	return rs.latest, nil
}

// --- active pointer ---

func (t *memTx) ActiveVersion(key store.ProjectKey, resource string) (uint32, error) {
	rs, err := t.resource(key, resource)
	if err != nil {
		return 0, err
	}
	return rs.active, nil
}

func (t *memTx) SetActiveVersion(key store.ProjectKey, resource string, version uint32) error {
	rs, err := t.resource(key, resource)
	if err != nil {
		return err
	}
	if _, ok := rs.releases[version]; !ok {
		return fmt.Errorf("%w: cannot activate %q version %d, which does not exist",
			store.ErrNotFound, resource, version)
	}
	rs.active = version
	return nil
}

// --- deployment history ---

func (t *memTx) AppendDeploymentHistory(
	key store.ProjectKey, resource string, e store.DeploymentHistoryEntry,
) error {
	rs, err := t.resource(key, resource)
	if err != nil {
		return err
	}
	if e.DeployedAt.IsZero() {
		e.DeployedAt = time.Now().UTC()
	}
	rs.history[e.Version] = append(rs.history[e.Version], e)
	return nil
}

func (t *memTx) ListDeploymentHistory(
	key store.ProjectKey, resource string, version uint32,
) ([]store.DeploymentHistoryEntry, error) {
	rs, err := t.resource(key, resource)
	if err != nil {
		return nil, err
	}
	// Append order is insertion order, which is oldest first. v0 keyed audit
	// entries by a second-granularity timestamp and silently lost two events
	// in the same second; a slice cannot.
	return append([]store.DeploymentHistoryEntry(nil), rs.history[version]...), nil
}

// --- gatekeeper script history ---

func (t *memTx) AppendGatekeeperHistory(
	key store.ProjectKey, resource string, e store.GatekeeperHistoryEntry,
) error {
	rs, err := t.resource(key, resource)
	if err != nil {
		return err
	}
	if e.UpdatedAt.IsZero() {
		e.UpdatedAt = time.Now().UTC()
	}
	rs.gkHistory = append(rs.gkHistory, e)
	return nil
}

func (t *memTx) ListGatekeeperHistory(
	key store.ProjectKey, resource string,
) ([]store.GatekeeperHistoryEntry, error) {
	rs, err := t.resource(key, resource)
	if err != nil {
		return nil, err
	}
	// Newest first. Reversing on read rather than prepending on write keeps
	// the append path O(1) and the ordering decision in one visible place.
	out := make([]store.GatekeeperHistoryEntry, 0, len(rs.gkHistory))
	for i := len(rs.gkHistory) - 1; i >= 0; i-- {
		out = append(out, rs.gkHistory[i])
	}
	return out, nil
}

// --- app tokens ---

func (t *memTx) PutAppToken(key store.ProjectKey, tok store.AppToken) error {
	p, err := t.project(key)
	if err != nil {
		return err
	}
	if tok.CreatedAt.IsZero() {
		tok.CreatedAt = time.Now().UTC()
	}
	p.appTokens[tok.ID] = tok
	return nil
}

func (t *memTx) GetAppToken(key store.ProjectKey, id string) (store.AppToken, error) {
	p, err := t.project(key)
	if err != nil {
		return store.AppToken{}, err
	}
	tok, ok := p.appTokens[id]
	if !ok {
		return store.AppToken{}, fmt.Errorf("%w: app token %q in %q", store.ErrNotFound, id, key)
	}
	return tok, nil
}

func (t *memTx) ListAppTokens(key store.ProjectKey) ([]store.AppToken, error) {
	p, err := t.project(key)
	if err != nil {
		return nil, err
	}
	out := make([]store.AppToken, 0, len(p.appTokens))
	for _, tok := range p.appTokens {
		out = append(out, tok)
	}
	// Newest first. CreatedAt alone is not a total order -- two tokens minted
	// in the same instant would sort arbitrarily, and map iteration is
	// randomised -- so ID breaks the tie and keeps the response stable.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (t *memTx) PutAuthToken(tok store.AuthToken) error {
	if tok.CreatedAt.IsZero() {
		tok.CreatedAt = time.Now().UTC()
	}
	for id, existing := range t.state.authTokens {
		if existing.TokenHash == tok.TokenHash && id != tok.ID {
			return fmt.Errorf("%w: auth token hash already exists", store.ErrAlreadyExists)
		}
	}
	t.state.authTokens[tok.ID] = tok
	return nil
}

func (t *memTx) GetAuthTokenByHash(tokenHash string) (store.AuthToken, error) {
	for _, tok := range t.state.authTokens {
		if tok.TokenHash == tokenHash {
			return tok, nil
		}
	}
	return store.AuthToken{}, fmt.Errorf("%w: auth token", store.ErrNotFound)
}

func (t *memTx) RevokeAuthToken(id string) error {
	tok, ok := t.state.authTokens[id]
	if !ok {
		return fmt.Errorf("%w: auth token %q", store.ErrNotFound, id)
	}
	tok.Revoked = true
	t.state.authTokens[id] = tok
	return nil
}

func (t *memTx) RevokeUserTokens(email string) error {
	for id, tok := range t.state.authTokens {
		if tok.Kind == store.AuthTokenUser && tok.UserEmail == email {
			tok.Revoked = true
			t.state.authTokens[id] = tok
		}
	}
	return nil
}

func (t *memTx) UpdateReleaseContent(
	key store.ProjectKey, resource string, version uint32, content []byte, diff string,
) error {
	rs, err := t.resource(key, resource)
	if err != nil {
		return err
	}
	rel, ok := rs.releases[version]
	if !ok {
		return fmt.Errorf("%w: %q version %d", store.ErrNotFound, resource, version)
	}
	rel.Content = append([]byte(nil), content...)
	rel.ContentDigest = store.Digest(rel.Content)
	rel.Diff = diff
	rs.releases[version] = rel
	return nil
}

// --- users ---

func (t *memTx) PutUser(u store.User) error {
	cp := u
	cp.Roles = append([]string(nil), u.Roles...)
	cp.Permissions = append([]string(nil), u.Permissions...)
	cp.AllowedApps = append([]string(nil), u.AllowedApps...)
	t.state.users[u.Email] = cp
	return nil
}

func (t *memTx) GetUser(email string) (store.User, error) {
	u, ok := t.state.users[email]
	if !ok {
		return store.User{}, fmt.Errorf("%w: user %q", store.ErrNotFound, email)
	}
	return u, nil
}

// --- instance settings ---

func (t *memTx) GetSettings() (store.InstanceSettings, error) {
	if t.state.settings == nil {
		return store.InstanceSettings{}, fmt.Errorf("%w: instance settings", store.ErrNotFound)
	}
	return *t.state.settings, nil
}

func (t *memTx) PutSettings(s store.InstanceSettings) error {
	cp := s
	cp.Raw = make(map[string]any, len(s.Raw))
	for k, v := range s.Raw {
		cp.Raw[k] = v
	}
	t.state.settings = &cp
	return nil
}

// --- audit ---

func (t *memTx) AppendAudit(e store.AuditEvent) error {
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC()
	}
	t.state.audit = append(t.state.audit, e)
	return nil
}

func (t *memTx) ListAudit(n int) ([]store.AuditEvent, error) {
	if n <= 0 {
		return []store.AuditEvent{}, nil
	}

	// Newest first. Append order is the authority rather than Timestamp,
	// because two events in the same instant must both survive in the order
	// they happened -- sorting by time alone would make that pair arbitrary.
	out := make([]store.AuditEvent, 0, n)
	for i := len(t.state.audit) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, t.state.audit[i])
	}
	return out, nil
}

// --- publishing ---

func (t *memTx) CreatePublishIntent(key store.ProjectKey, intent store.PublishIntent) error {
	p, err := t.project(key)
	if err != nil {
		return err
	}
	if _, exists := p.publishIntents[intent.ID]; exists {
		return fmt.Errorf("%w: publish intent %q", store.ErrAlreadyExists, intent.ID)
	}
	p.publishIntents[intent.ID] = intent
	return nil
}

func (t *memTx) GetPublishIntent(key store.ProjectKey, id string) (store.PublishIntent, error) {
	p, err := t.project(key)
	if err != nil {
		return store.PublishIntent{}, err
	}
	intent, ok := p.publishIntents[id]
	if !ok {
		return store.PublishIntent{}, fmt.Errorf("%w: publish intent %q", store.ErrNotFound, id)
	}
	return intent, nil
}

func (t *memTx) CreatePublishDispatch(key store.ProjectKey, d store.PublishDispatch) error {
	p, err := t.project(key)
	if err != nil {
		return err
	}
	p.publishDispatches[d.IntentID] = append(p.publishDispatches[d.IntentID], d)
	return nil
}

func (t *memTx) UpdatePublishDispatch(key store.ProjectKey, d store.PublishDispatch) error {
	p, err := t.project(key)
	if err != nil {
		return err
	}
	ds := p.publishDispatches[d.IntentID]
	for i := range ds {
		if ds[i].Plug == d.Plug {
			ds[i] = d
			return nil
		}
	}
	return fmt.Errorf("%w: dispatch for plug %q under intent %q", store.ErrNotFound, d.Plug, d.IntentID)
}

func (t *memTx) ListPublishDispatches(key store.ProjectKey, intentID string) ([]store.PublishDispatch, error) {
	p, err := t.project(key)
	if err != nil {
		return nil, err
	}
	return append([]store.PublishDispatch(nil), p.publishDispatches[intentID]...), nil
}

func (t *memTx) UpsertPublishTarget(key store.ProjectKey, target store.PublishTarget) error {
	if err := store.ValidateSyncStateInvariant(target); err != nil {
		return err
	}
	p, err := t.project(key)
	if err != nil {
		return err
	}
	p.publishTargets[publishTargetKey(target.Resource, target.TargetURI)] = target
	return nil
}

func (t *memTx) GetPublishTarget(key store.ProjectKey, resource, targetURI string) (store.PublishTarget, error) {
	p, err := t.project(key)
	if err != nil {
		return store.PublishTarget{}, err
	}
	target, ok := p.publishTargets[publishTargetKey(resource, targetURI)]
	if !ok {
		return store.PublishTarget{}, fmt.Errorf("%w: publish target %q for %q",
			store.ErrNotFound, targetURI, resource)
	}
	return target, nil
}

func (t *memTx) ListPublishTargets(key store.ProjectKey, resource string) ([]store.PublishTarget, error) {
	p, err := t.project(key)
	if err != nil {
		return nil, err
	}
	out := make([]store.PublishTarget, 0, len(p.publishTargets))
	for _, target := range p.publishTargets {
		if target.Resource == resource {
			out = append(out, target)
		}
	}
	return out, nil
}

// --- consumer sightings ---

func (t *memTx) UpsertConsumerSighting(key store.ProjectKey, s store.ConsumerSighting) error {
	p, err := t.project(key)
	if err != nil {
		return err
	}
	p.consumerSightings[consumerSightingKey(s.Resource, s.Consumer)] = s
	return nil
}

func (t *memTx) ListConsumerSightings(key store.ProjectKey, resource string) ([]store.ConsumerSighting, error) {
	p, err := t.project(key)
	if err != nil {
		return nil, err
	}
	if _, err := t.resource(key, resource); err != nil {
		return nil, err
	}
	out := make([]store.ConsumerSighting, 0, len(p.consumerSightings))
	for _, s := range p.consumerSightings {
		if s.Resource == resource {
			out = append(out, s)
		}
	}
	return out, nil
}
