-- Optional, operator-applied role for internal/reconcile's database
-- connection. NOT run automatically by pgstore.Migrate -- creating roles
-- requires privileges well beyond what a normal application migration
-- should hold, and this is a deployment choice, not a schema requirement.
--
-- The reconciler never needs to create a publish, only to read targets and
-- record what it observed. Connecting as a role that cannot even reach
-- publish_intent/publish_dispatch means a bug that somehow constructed the
-- wrong call is refused by Postgres itself, independent of anything the Go
-- import-ban test (TestImportBan) already catches at build time.
--
-- Usage: after applying the main schema, run this once as a superuser (or
-- a role with CREATEROLE), then point the reconciler's connection string at
-- sailor_reconciler/<a real password you set here>.

CREATE ROLE sailor_reconciler LOGIN PASSWORD 'CHANGE_ME';

GRANT SELECT ON project, resource TO sailor_reconciler;
GRANT SELECT, UPDATE ON publish_target TO sailor_reconciler;
GRANT SELECT, INSERT ON drift_event TO sailor_reconciler;
GRANT USAGE ON SEQUENCE drift_event_id_seq TO sailor_reconciler;

-- Deliberately no grant at all on publish_intent or publish_dispatch: the
-- reconciler has no legitimate reason to ever read or write either, and
-- "no legitimate reason" is exactly where a privilege should be absent
-- rather than merely unused.
