// Package pool is the pure-Go model of shared directories ("pools"), as planned in
// linux/SHARED-MODE-PLAN.md.
//
// A pool is a set of ordinary R=1 core directories, one per disk ("members"). The daemon presents
// them as one tree and decides which member receives each new file. This package holds everything
// about that which needs no storage core:
//
//   - the registry (pools.json): model, validation, atomic load/save (registry.go, store.go);
//   - the name rules: pool ids, pool names, the reserved member directory name and the shared
//     namespace of pool names and plain directory names (names.go);
//   - the path helpers: filename stem, folder group and the index range-scan bounds (paths.go);
//   - the placement function and the facts it works on (facts.go, place.go);
//   - the read side: which member holds a path (resolve.go) and the union listing of a folder
//     across members (listing.go);
//   - the write side for single paths: which member takes an upload, a change in place, a file
//     move or a new folder, and where the parent folder lives (write.go), and the per-pool mutex
//     every surface holds from the probe to the commit (lock.go);
//   - pool creation: the choice of stores and the member-by-member creation with roll-back
//     (create.go);
//   - the operations that span members: the pending-operation journal pool-ops.json
//     (journal.go), the hide filters of its pending steps (hide.go), the engine that runs and
//     replays journalled steps and filters everything that is read (engine.go), and folder
//     delete, rmdir, folder rename or move and a file move over another member's file
//     (folderops.go);
//   - the pool as a whole: rename, scheduled delete, restore, permanent delete and adding a
//     member, each one registry write followed by journal steps on the member directories that
//     are derived from the registry and the catalog (lifecycle.go, catalog.go); the link between
//     the bin items one operation created, pool-bin.json (bingroups.go); the rebuild of a lost
//     registry from the member directory names (rebuild.go); and capacity (capacity.go);
//   - `pool check`, the read-only look for broken invariants (check.go);
//   - the MemberOps interface the two surfaces (WebDAV bridge, user/admin API) implement (ops.go).
//
// The package must not import linux/server or linux/dav. It has no cgo and no I/O apart from the
// registry and journal files; everything it needs from the storage core reaches it as facts (the
// JSON of the bridge in linux/dav/core_bridge.c) or through MemberOps.
package pool
