// Optional, operator-applied role for internal/reconcile's database
// connection -- the Mongo analogue of reconciler_role.sql. NOT run
// automatically by mongostore.Migrate, for the same reason: creating roles
// needs privileges well beyond what a normal application migration should
// hold, and this is a deployment choice, not a schema requirement.
//
// The reconciler never needs to create a publish, only to read targets and
// record what it observed. A role that cannot even reach
// publish_intent/publish_dispatch means a bug that somehow constructed the
// wrong call is refused by MongoDB itself, independent of anything the Go
// import-ban test (TestImportBan) already catches at build time.
//
// Usage: connect as a user with the createRole/createUser privilege against
// the target database, then run (via mongosh):
//
//   load("mongo_reconciler_role.js")
//
// then point the reconciler's connection string at
// sailor_reconciler/<a real password you set here>.

const dbName = db.getName();

db.createRole({
  role: "sailor_reconciler",
  privileges: [
    { resource: { db: dbName, collection: "project" }, actions: ["find"] },
    { resource: { db: dbName, collection: "resource" }, actions: ["find"] },
    { resource: { db: dbName, collection: "publish_target" }, actions: ["find", "update"] },
    { resource: { db: dbName, collection: "drift_event" }, actions: ["find", "insert"] },
    // drift_event's seq field comes from the shared counters collection
    // (see mongostore.go's nextSeq) -- there is no per-document
    // row-level-security equivalent in MongoDB's privilege model, so this
    // role can technically increment any collection's counter, not only
    // drift_event's. Narrower than that is not expressible here; it is
    // still a real restriction next to the alternative of a role with
    // blanket write access to the whole database.
    { resource: { db: dbName, collection: "counters" }, actions: ["find", "update"] },
  ],
  roles: [],
});

db.createUser({
  user: "sailor_reconciler",
  pwd: "CHANGE_ME",
  roles: [{ role: "sailor_reconciler", db: dbName }],
});

// Deliberately no privilege at all on publish_intent or publish_dispatch:
// the reconciler has no legitimate reason to ever read or write either, and
// "no legitimate reason" is exactly where a privilege should be absent
// rather than merely unused.
