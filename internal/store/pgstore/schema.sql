-- sailor v1 schema.
--
-- Scope matches the Store interface: projects, resources, materialised
-- releases, the active-version pointer, deployment and gatekeeper history,
-- app tokens, users, instance settings, audit, and the publish/dispatch/
-- target tables Phase 7 added. The reconciler's observation writes (Phase 9)
-- land in the publish_target rows already shaped for them.
--
-- Two shapes here are load-bearing rather than incidental:
--
--   * resource_version.content is the FULL bytes for that version, not a
--     diff. v0 rebuilt content by replaying diff-match-patch patches from
--     version 0 forward and discarded the per-hunk success flags, so a
--     partially-applied patch produced silently wrong config. The diff
--     column survives only to show what changed.
--
--   * resource.active_version is a pointer, distinct from the highest
--     version that exists. Creating a version does not publish it, and the
--     API keeps the two strictly apart.

CREATE TABLE IF NOT EXISTS project (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    ns          text NOT NULL,
    app         text NOT NULL,
    -- Generated rather than stored by the caller, so the "<ns>_<app>"
    -- spelling the wire uses cannot drift from its parts.
    project_key text GENERATED ALWAYS AS (ns || '_' || app) STORED UNIQUE,
    created_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (ns, app)
);

CREATE TABLE IF NOT EXISTS resource (
    id                bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    project_id        bigint NOT NULL REFERENCES project(id) ON DELETE CASCADE,
    name              text NOT NULL,
    encrypted         boolean NOT NULL DEFAULT false,
    lang              text NOT NULL DEFAULT 'json',
    gatekeeper_script text NOT NULL DEFAULT '',
    -- Verbatim JSON of the resource's setting block
    -- (`{"lang":...,"signals":{...}}`), the way instance_settings.raw
    -- preserves blocks this package does not interpret. Stored as TEXT
    -- rather than jsonb deliberately: jsonb normalises key order and
    -- whitespace, and GET .../setting must reproduce what was last written
    -- byte-for-byte, not a re-serialised equivalent.
    setting_raw       text NOT NULL DEFAULT '{}',
    -- 0 means nothing is published. Never a valid deploy target.
    active_version    integer NOT NULL DEFAULT 0,
    created_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (project_id, name)
);

CREATE TABLE IF NOT EXISTS resource_version (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    resource_id    bigint NOT NULL REFERENCES resource(id) ON DELETE CASCADE,
    version        integer NOT NULL CHECK (version > 0),
    description    text NOT NULL DEFAULT '',
    content        bytea NOT NULL,
    content_digest text NOT NULL CHECK (content_digest ~ '^sha256:[0-9a-f]{64}$'),
    -- How these bytes came to exist. 'materialized' is a writer's own bytes;
    -- 'imported_from_diff' is sailimport's reconstruction of a v0 patch chain,
    -- which nothing independently witnesses. The CHECK keeps the set closed so
    -- a third, unexamined value cannot appear and get read as trustworthy.
    content_source text NOT NULL DEFAULT 'materialized'
                   CHECK (content_source IN ('materialized', 'imported_from_diff')),
    diff           text NOT NULL DEFAULT '',
    is_rollback    boolean NOT NULL DEFAULT false,
    rollback_from  integer NOT NULL DEFAULT 0,
    rollback_to    integer NOT NULL DEFAULT 0,
    created_by     text NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    -- The optimistic-concurrency check relies on this: two concurrent
    -- creates computing the same next version collide here rather than one
    -- silently overwriting the other.
    UNIQUE (resource_id, version)
);

CREATE TABLE IF NOT EXISTS deployment_history (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    -- Keyed by (resource, version), not version alone. v0 named the bucket
    -- "ver.<version>_history", so two resources reaching the same number
    -- shared one bucket and overwrote each other. See BREAK-002.
    resource_id   bigint NOT NULL REFERENCES resource(id) ON DELETE CASCADE,
    version       integer NOT NULL,
    deployed_by   text NOT NULL DEFAULT '',
    deployed_at   timestamptz NOT NULL DEFAULT now(),
    is_rollback   boolean NOT NULL DEFAULT false,
    rollback_from integer NOT NULL DEFAULT 0,
    rollback_to   integer NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS deployment_history_lookup
    ON deployment_history (resource_id, version, id);

CREATE TABLE IF NOT EXISTS gatekeeper_history (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    resource_id bigint NOT NULL REFERENCES resource(id) ON DELETE CASCADE,
    script      text NOT NULL,
    updated_by  text NOT NULL DEFAULT '',
    updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS gatekeeper_history_lookup
    ON gatekeeper_history (resource_id, id);

CREATE TABLE IF NOT EXISTS app_token (
    -- The JWT's jti, and the revocation key.
    id         text PRIMARY KEY,
    project_id bigint NOT NULL REFERENCES project(id) ON DELETE CASCADE,
    note       text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    -- Revocation is an UPDATE, never a DELETE: the record survives for audit
    -- and a presented token stays distinguishable from one that never
    -- existed.
    revoked    boolean NOT NULL DEFAULT false,
    signed     text NOT NULL
);

CREATE INDEX IF NOT EXISTS app_token_by_project
    ON app_token (project_id, created_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS sailor_user (
    email         text PRIMARY KEY,
    username      text NOT NULL DEFAULT '',
    -- Raw SHA-256. Unsalted and single-round, carried as-is because v0
    -- persists and SERVES it; replacing it is a registered divergence.
    password_hash bytea NOT NULL,
    permissions   text[] NOT NULL DEFAULT '{}',
    roles         text[] NOT NULL DEFAULT '{}',
    allowed_apps  text[] NOT NULL DEFAULT '{}',
    -- An OIDC login stashed between the provider callback and the client's
    -- pickup, which clears it.
    token         text NOT NULL DEFAULT '',
    fingerprint   text NOT NULL DEFAULT ''
);

-- Singleton: the CHECK plus the boolean primary key makes a second row
-- impossible, so "the settings" is never ambiguous.
CREATE TABLE IF NOT EXISTS instance_settings (
    only_row   boolean PRIMARY KEY DEFAULT true CHECK (only_row),
    access_key text  NOT NULL DEFAULT '',
    secret_key text  NOT NULL DEFAULT '',
    token_key  text  NOT NULL DEFAULT '',
    host_url   text  NOT NULL DEFAULT '',
    -- Blocks v1 does not model (oidc, s3, rxs, console, manifest), preserved
    -- verbatim so GET /setting reproduces v0's body exactly.
    raw        jsonb NOT NULL DEFAULT '{}'
);

CREATE TABLE IF NOT EXISTS audit_event (
    -- Append-only. v0 keyed entries by a second-granularity RFC3339
    -- timestamp, so two actions in the same second silently overwrote each
    -- other; its own tests sleep 1.1s to observe both. An identity column
    -- cannot lose one, and it is also the ordering authority: append order,
    -- not the timestamp, which two simultaneous events share.
    id        bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    ts        timestamptz NOT NULL,
    username  text NOT NULL DEFAULT '',
    namespace text NOT NULL DEFAULT '',
    app       text NOT NULL DEFAULT '',
    action    text NOT NULL,
    details   jsonb
);

-- Publishing: the durable half of the three-state model internal/publish and
-- internal/signal reason over. See internal/publishstatus for the pure
-- Derive() function and internal/store's PublishIntent/PublishDispatch/
-- PublishTarget doc comments for the full design rationale; this is only the
-- storage shape.

CREATE TABLE IF NOT EXISTS publish_intent (
    -- Caller-generated (internal/publish), not database-generated: the id
    -- has to be known BEFORE the write transaction opens, so it can be
    -- embedded in every publish_dispatch row created alongside it and later
    -- sent as DeployRequest.intent_id to each plug.
    id          text PRIMARY KEY,
    resource_id bigint NOT NULL REFERENCES resource(id) ON DELETE CASCADE,
    version     integer NOT NULL,
    created_by  text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS publish_dispatch (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    intent_id  text NOT NULL REFERENCES publish_intent(id) ON DELETE CASCADE,
    plug       text NOT NULL,
    -- Empty until the dispatch actually runs: a plug's target identity (its
    -- URI, kind, name) is something only the plug itself reports, via
    -- DeployResponse.target, so it cannot be known at write-tx time.
    target_uri text NOT NULL DEFAULT '',
    attempt    integer NOT NULL DEFAULT 0,
    status     text NOT NULL DEFAULT 'pending'
               CHECK (status IN ('pending', 'applying', 'reported')),

    -- The Reported half of the three-state model, flattened onto this row.
    reported_known             boolean NOT NULL DEFAULT false,
    reported_version           integer NOT NULL DEFAULT 0,
    reported_payload_digest    text NOT NULL DEFAULT '',
    reported_outcome           text NOT NULL DEFAULT 'unspecified',
    reported_verified_readback boolean NOT NULL DEFAULT false,
    reported_indeterminate     boolean NOT NULL DEFAULT false,
    reported_at                timestamptz,

    message text NOT NULL DEFAULT '',

    -- One row per plug per intent: a dispatch is re-used across retries
    -- (Attempt increments on the SAME row) rather than multiplying rows,
    -- which is what keeps "the fan-out for this intent" a fixed-size list
    -- regardless of how many times any one plug was retried.
    UNIQUE (intent_id, plug)
);

CREATE INDEX IF NOT EXISTS publish_dispatch_by_intent
    ON publish_dispatch (intent_id, id);

CREATE TABLE IF NOT EXISTS publish_target (
    resource_id bigint NOT NULL REFERENCES resource(id) ON DELETE CASCADE,
    target_uri  text NOT NULL,
    plug        text NOT NULL DEFAULT '',
    -- Plug-reported target kind ("configmap", "secret", ...). Display only;
    -- it plays no part in sync_state.
    kind        text NOT NULL DEFAULT '',

    desired_known          boolean NOT NULL DEFAULT false,
    desired_version        integer NOT NULL DEFAULT 0,
    desired_content_digest text NOT NULL DEFAULT '',
    desired_payload_digest text NOT NULL DEFAULT '',
    desired_digest_source  text NOT NULL DEFAULT 'none',
    desired_set_at         timestamptz,

    reported_known             boolean NOT NULL DEFAULT false,
    reported_version           integer NOT NULL DEFAULT 0,
    reported_payload_digest    text NOT NULL DEFAULT '',
    reported_outcome           text NOT NULL DEFAULT 'unspecified',
    reported_verified_readback boolean NOT NULL DEFAULT false,
    reported_indeterminate     boolean NOT NULL DEFAULT false,
    reported_at                timestamptz,

    observed_known          boolean NOT NULL DEFAULT false,
    observed_presence       text NOT NULL DEFAULT 'unspecified',
    observed_version        integer NOT NULL DEFAULT 0,
    observed_payload_digest text NOT NULL DEFAULT '',
    observed_owner          text NOT NULL DEFAULT '',
    observed_at             timestamptz,

    -- The OUTPUT of publishstatus.Derive, never recomputed by this table --
    -- callers compute it and the two CHECKs below are the backstop against a
    -- caller (or a hand-run UPDATE) that gets it wrong, not a replacement
    -- for calling Derive.
    sync_state     text NOT NULL DEFAULT 'pending',
    unknown_reason text NOT NULL DEFAULT 'none',

    PRIMARY KEY (resource_id, target_uri),

    -- in_sync is UNREPRESENTABLE without a matching independent observation.
    -- No code path, no migration, no admin UPDATE can produce a false green.
    CONSTRAINT in_sync_requires_match CHECK (
        sync_state <> 'in_sync' OR (
            observed_presence = 'present'
            AND observed_payload_digest = desired_payload_digest
            AND observed_version = desired_version
            AND observed_at IS NOT NULL)),

    -- "I don't know" is only actionable if it says what would make it
    -- knowable: a reason with no Unknown is stale, an Unknown with no reason
    -- discards the one thing an operator could act on.
    CONSTRAINT unknown_has_reason CHECK (
        (sync_state = 'unknown') = (unknown_reason <> 'none'))
);

-- A consumer's self-reported "I am currently serving this resource at this
-- version" -- the half of "is it actually deployed" no plug can answer on
-- its own, since a plug can only prove a target OBJECT holds the right
-- bytes, never that any consumer has actually loaded them. Upsert-by-key
-- like publish_target, not append-only: a consumer reports its own current
-- state, not a history of past ones. Deliberately carries no reference to a
-- plug or a publish target -- generic across every deployment shape.
CREATE TABLE IF NOT EXISTS consumer_sighting (
    resource_id bigint NOT NULL REFERENCES resource(id) ON DELETE CASCADE,
    -- Free-text identity the caller chooses -- typically a hostname, which
    -- in Kubernetes equals the pod name by default. Opaque to this table.
    consumer    text NOT NULL,
    -- Best-effort: some fetch modes (reading a locally mounted volume) have
    -- no version number to report at all. Digest is the one fact every
    -- consumer can always compute, so it carries no default-empty caveat.
    version     text NOT NULL DEFAULT '',
    digest      text NOT NULL,
    details     jsonb,
    reported_at timestamptz NOT NULL,

    PRIMARY KEY (resource_id, consumer)
);

-- Append-only drift findings (internal/reconcile, Phase 9). Never updated,
-- never written by anything but the reconciler -- see
-- sailor_reconciler's grants at the bottom of this file.
CREATE TABLE IF NOT EXISTS drift_event (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    resource_id bigint NOT NULL REFERENCES resource(id) ON DELETE CASCADE,
    target_uri  text NOT NULL,
    kind        text NOT NULL CHECK (kind IN ('drifted', 'missing')),
    detail      text NOT NULL DEFAULT '',
    detected_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS drift_event_by_target
    ON drift_event (resource_id, target_uri, detected_at DESC);
