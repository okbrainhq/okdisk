/* dav_engine.h - the native DAV / direct API's in-process bridge to libokdisk.a (linux/core/okd.h).
 *
 * Hot paths run directly against okd_ctx / SQLite / op_* without okd_execute() JSON round-trips,
 * redundant status/browse probes, whole-file get staging+fsync, or upload stage_copy+fsync.
 *
 * Locking discipline:
 *   - Read-only helpers (de_dirs, de_find_dir, de_list, de_stat, de_lookup_dav, de_open_file,
 *     de_open_dav_file, de_read_mem, de_direct_*) may run concurrently without a->data_mu; each
 *     opens a strict read-only okd_ctx (shared flock on state/okdisk.lock) and closes it before
 *     streaming or hashing replica objects.
 *   - Mutating helpers (de_put_*, de_folder_create, de_setattrs, de_delete, de_move, de_rmdir,
 *     de_trash_restore, de_cmd) must be called with a->data_mu held so check-then-act sequences
 *     are atomic with /v1, pool.c and admin.c; other processes are fenced by the engine's lock. */
#ifndef NATIVE_DAV_ENGINE_H
#define NATIVE_DAV_ENGINE_H

#include "app.h"
#include "dav_json.h"
#include "dav_stream.h"
#include <stdint.h>

typedef struct {
    char code[48];   /* engine error code ("not_found", "exists", ...) or a local one ("io_error") */
    char msg[200];
} de_err;

/* Live (not binned) directory visible as a DAV collection: its name is one valid segment. */
typedef struct {
    char id[33];
    char name[256];
    int pool;        /* set by dav.c for a shared directory listed at the root (id = pool id) */
} de_dir;

typedef struct {
    char *name;      /* last segment */
    int folder;
    uint64_t size;
    char sha[65];    /* files only */
    int has_mtime;   /* attrs.mtime of the catalog row (files, explicit folders) */
    int64_t mtime;   /* seconds, -1 when absent */
    long long gen;   /* row generation (0 when the engine reports none) */
} de_entry;

typedef struct {
    int exists;
    int folder;
    int parent_ok;   /* the parent folder exists (always 1 for a top-level item) */
    uint64_t size;
    char sha[65];
    int has_mtime;
    int64_t mtime;   /* -1 when absent (always for a directory root) */
    long long gen;
} de_item;

/* Opened snapshot of one file (or folder) with healthy replica fds ready for verified streaming. */
typedef struct {
    int exists;
    int folder;
    char catalog_id[33];
    char dir_id[33];
    uint64_t size;
    char sha[65];
    int has_mtime;
    int64_t mtime;
    long long gen;
    int fds[DAV_MAX_REPLICAS];
    int nfds;
    int saw_corrupt; /* at least one online replica failed size/type check */
} de_open_res;

void de_open_res_close(de_open_res *r);

/* Live directories in catalog order (no store probing). 0, or -1 with e set. Free with free(). */
int de_dirs(app *a, de_dir **out, size_t *n, de_err *e);
/* Resolve a top-level live directory name to its id in one SQLite query. 0; -1 with e->code
 * "not_found" when absent or ambiguous, other codes on engine failure. */
int de_find_dir(app *a, const char *name, char id[33], de_err *e);
/* Children of folder rel ("" = root) of dir. Free with de_entries_free. */
int de_list(app *a, const char *dir, const char *rel, de_entry **out, size_t *n, de_err *e);
void de_entries_free(de_entry *v, size_t n);
/* What rel ("" = root) is. A missing item is not an error (exists = 0). */
int de_stat(app *a, const char *dir, const char *rel, de_item *it, de_err *e);

/* Single-open WebDAV lookup for plain directory top + rel, optionally returning immediate children
 * in the same proven snapshot (PROPFIND Depth: 1). On missing top dir, returns -1 with
 * e->code "not_found" so callers can check shared directories. */
int de_lookup_dav(app *a, const char *top, const char *rel, int include_children, char dir_id[33],
                  de_item *self, de_entry **children, size_t *nchildren, de_err *e);

/* Single-open metadata + replica fd open for a known dir_id (or plain top name).
 * Closes SQLite immediately before returning so streaming/hashing holds no catalog lock. */
int de_open_file(app *a, const char *dir_id, const char *rel, int open_fds, de_open_res *out, de_err *e);
int de_open_dav_file(app *a, const char *top, const char *rel, int open_fds, de_open_res *out, de_err *e);

/* Read and verify a small file (<= max_bytes) straight into a heap buffer with hardware SHA-NI
 * (zero staging files, zero fsync). Caller frees *buf_out. 0 or -1 with e set. */
int de_read_mem(app *a, const char *dir_id, const char *rel, uint64_t max_bytes,
                char **buf_out, size_t *len_out, char sha_out[65], de_err *e);

/* Verified whole-file read into a private unlinked fd (no fsync; Merkle/SHA-NI verified) while
 * holding expected_size bytes of the shared transfer reservation. Release with de_get_close(). */
int de_get(app *a, const char *dir, const char *rel, uint64_t expected_size, uint64_t max, int *fd, uint64_t *size,
           char sha[65], long long *reserved_out, de_err *e);
void de_get_close(app *a, int fd, long long reserved);

/* ---- Single-open OKPhotos direct API helpers (plain directories) ---- */
typedef int (*de_marker_fn)(const char *buf, size_t len, void *ctx);
typedef int (*de_walk_fn)(const char *rel_path, uint64_t size, int has_mtime, int64_t mtime, void *ctx);

/* Check root (plain top + prefix + in-RAM SHA-NI marker verification when check_marker != 0) and
 * stat `rel` in ONE SQLite open and ONE proof_dir.
 * Sets *not_plain = 1 (and returns -1) when top is not a plain live directory (caller tries pool).
 * Sets *root_offline = 1 (and returns -1) when root/prefix/marker validation fails (-> "offline"). */
int de_direct_stat(app *a, const char *top, const char *prefix, const char *rel,
                   int check_marker, de_marker_fn marker_ok, void *marker_ctx,
                   char dir_id[33], de_item *it, int *not_plain, int *root_offline, de_err *e);

/* Same single-open root+marker check, opening replica fds for file `rel` (closes SQLite before
 * returning). */
int de_direct_open(app *a, const char *top, const char *prefix, const char *rel,
                   int check_marker, de_marker_fn marker_ok, void *marker_ctx,
                   int open_fds, de_open_res *out, int *not_plain, int *root_offline, de_err *e);

/* Same single-open root+marker check + single SQLite range scan for `walk` under `rel`. */
int de_direct_walk(app *a, const char *top, const char *prefix, const char *rel,
                   int check_marker, de_marker_fn marker_ok, void *marker_ctx,
                   char dir_id[33], de_walk_fn cb, void *cb_ctx,
                   int *not_plain, int *root_offline, de_err *e);

/* One metadata item resolved in a single-open direct batch query. */
typedef struct {
    char *path;        /* root-relative path (owned by caller) */
    int exists;
    int folder;
    uint64_t size;
    char sha[65];
    const char *err;   /* pre-set error code if invalid/missing/folder */
    int missing;
} de_batch_item;

/* Single-open root+marker check + metadata lookup for direct `batch` (both explicit paths and
 * ranged directory queries). Duplicates up to DAV_MAX_REPLICAS online store dirfds into
 * store_fds[0..*nstore_fds-1] (caller closes them) and copies catalog_id so the caller can
 * stream-verify each admitted file in memory with SQLite closed and at most R+1 open fds. */
int de_direct_batch_prepare(app *a, const char *top, const char *prefix,
                            int check_marker, de_marker_fn marker_ok, void *marker_ctx,
                            int ranged, const char *dirp, const char *from, const char *to, size_t limit,
                            de_batch_item *items, size_t *nitems, int *more_out,
                            char catalog_id[33], char dir_id[33],
                            int store_fds[DAV_MAX_REPLICAS], int *nstore_fds,
                            int *not_plain, int *root_offline, de_err *e);

/* Open healthy replica object fds for (sha, size) from already-verified store dirfds. */
int de_open_replicas_from_stores(const int *store_fds, int nstore_fds, const char *sha, uint64_t size,
                                 int fds_out[DAV_MAX_REPLICAS], int *saw_corrupt);

/* ---- Mutations (require a->data_mu held) ---- */
typedef struct {
    char sha[65];
    uint64_t size;
    long long gen;
} de_put_result;

/* Publish n bytes directly from regular fd src_fd (or empty when n == 0) via op_put_fd — zero
 * stage_copy and zero extra fsync — while accounting n bytes against the shared transfer budget. */
int de_put_fd(app *a, const char *dir, const char *rel, int src_fd, uint64_t n, const char *cmd, de_err *e);
int de_put_mtime(app *a, const char *dir, const char *rel, int src_fd, uint64_t n, int create_only, int64_t mtime_ns,
                 de_put_result *out, de_err *e);
/* folder-create DIR PATH [-1:-1:NS] */
int de_folder_create(app *a, const char *dir, const char *rel, int64_t mtime_ns, de_err *e);
/* setattrs DIR PATH file|folder -1:-1:NS GUARD ("" when guard <= 0) */
int de_setattrs(app *a, const char *dir, const char *rel, int folder, int64_t mtime_ns, long long guard, de_err *e);
/* delete / folder-delete; trash_id (optional, 65 bytes) gets the bin item id. */
int de_delete(app *a, const char *dir, const char *rel, int folder, char *trash_id, de_err *e);
/* trash-restore ID [TARGET] */
int de_trash_restore(app *a, const char *id, const char *target, de_err *e);
/* move DIR SRC DST */
int de_move(app *a, const char *dir, const char *src, const char *dst, de_err *e);
/* rmdir DIR PATH */
int de_rmdir(app *a, const char *dir, const char *rel, de_err *e);

/* Any other engine command with literal arguments ("move", "rmdir", ...). */
int de_cmd(app *a, de_err *e, int argc, const char *const *argv);

/* Engine/local error code -> HTTP status / direct API code. */
int de_http_status(const char *code);
int de_http_read(const char *code);
const char *de_direct_code(const char *code);
const char *de_direct_read_code(const char *code);

#endif
