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
//   - the MemberOps interface the two surfaces (WebDAV bridge, user/admin API) implement (ops.go).
//
// The package must not import linux/server or linux/dav. It has no cgo and no I/O apart from the
// registry file.
package pool
