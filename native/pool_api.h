/* pool_api.h - entry points of the shared-directory (pool) module of the native OKDisk app.
 *
 *   pool_recover  once at startup, before any request is served: loads <root>/service/pools.json
 *                 and pool-ops.json (never overwriting a file it cannot use), settles an
 *                 interrupted drain, converges whole-pool operations, replays pending journal
 *                 steps and resumes drains as jobs. 0 when pools can be served, -1 when they are
 *                 refused (the reason is logged; every pool route then answers 500).
 *   pool_handle   for every request: 1 = not a pool route (the caller serves it), 0 = handled
 *                 (the response is set), -1 = internal failure (no response was set).
 *   pool_registered_member  1 when DIR_ID is a member directory of a registered shared directory
 *                 (any state), 0 when it is not, -1 when the registry or journal cannot be used
 *                 (then nothing can be told apart: callers fail closed). admin.c's /admin/bin
 *                 mutations use it with the reserved member name.
 *
 * pool_handle, pool_recover and pool_registered_member take the locks they need; call them
 * without holding a->mu or a->data_mu. */
#ifndef OKDISK_POOL_API_H
#define OKDISK_POOL_API_H

#include "app.h"

int pool_handle(app *a, const ok_request *req, ok_response *res);
int pool_recover(app *a);
int pool_registered_member(const char *dir_id);

/* ---- for admin.c (Go: linux/server/admin.go calling pools.go / pool_bin.go) ----
 *
 * /api/status (apiStatus):
 *   pool_status_registry_json  service.pool_registry (statusView: path, loaded, error, corrupt,
 *                              rebuild_pending, rebuilt {at, pools, needs_review, notes},
 *                              writes_refused / write_error). malloc'd JSON object, NULL on OOM.
 *   pool_status_journal_json   service.pool_journal (journalView).
 *   pool_group_status          core `status` object text -> the same object with member
 *                              directories taken out of dirs / trashed_dirs / purged_dirs, each
 *                              served pool once in dirs (mode, members, state, stores,
 *                              stores_online, writable) and core.pool_members (groupStatus).
 *                              Keys re-encoded sorted. NULL on OOM or when the text is not an
 *                              object (then send the core object unchanged + pool_members []).
 * /api/insights (apiInsights):
 *   pool_group_insights        core `insights` text -> grouped (groupInsights): one entry per
 *                              served pool (members summed, per store too), largest files name
 *                              the pool, summary.dir_count. NULL as above.
 * Plain directory names (apiMkdir, rename of a plain directory, a plain dir restored from the bin):
 *   pool_check_plain_dir_name  0 = free; 1 = refused and the reply is set (400 invalid_argument
 *                              for the reserved ".okdisk-pool/" prefix, 409 exists for the name
 *                              of a live shared directory); -1 = reply failure.
 * The bin (/admin/bin...). The caller runs its own guard (fixture, stores) first, then HOLDS
 * a->data_mu around the call and, when the answer is 1, around its own core command too, so the
 * decision and the change are one step for every pool write:
 *   pool_bin_rows              GET /admin/bin: the core's `trash-list` object text -> malloc'd
 *                              {"items":[...]} (binRows: member items shown as items of their pool
 *                              with dir/dir_name/mode/member, the items of one journal entry as
 *                              one group row, one row per deleted pool; reserved-name items of no
 *                              registered pool flagged pool_member_unregistered; while the
 *                              registry cannot be used member items are left out). Needs no lock.
 *                              NULL on OOM or when the text has no items list.
 *   pool_bin_browse            GET /admin/bin/ID/browse (path "" = the item's root; already
 *                              validated by the caller): 1 = not a pool row (run trash-browse),
 *                              0 = reply set (merged listing of the members), -1 = failure.
 *   pool_bin_restore           POST /admin/bin/restore {id, name?}: 1 = plain (run trash-restore),
 *                              0 = reply set: the pool restore of a deleted shared directory,
 *                              the restore of one item or one group of a live one (conflict
 *                              check across members, 409/503 like Go), 409 for a plain directory
 *                              whose name is a live pool's, 409 for items of a pool that is not
 *                              live, 500 pool_registry_unavailable while the registry, journal
 *                              or a lost registry's rebuild leaves pool items unknown.
 *   pool_bin_purge             POST /admin/bin/purge (confirm checked by the caller): same, with
 *                              the permanent delete of a deleted shared directory.
 *   pool_bin_empty_prepare     POST /admin/bin/empty (confirmed), before `trash-empty`: 0 = go on
 *                              (*pools_purged deleted shared directories were purged through the
 *                              pool layer: add "shared_directories_purged" to the answer when > 0),
 *                              1 = refused, reply set (409 needs review / still restoring, 500
 *                              registry unknown, or the purge error).
 *   pool_bin_empty_done        after a successful `trash-empty`: forgets the bin groups. */
char *pool_status_registry_json(void);
char *pool_status_journal_json(void);
char *pool_group_status(const char *core_json, size_t len);
char *pool_group_insights(const char *core_json, size_t len);
int pool_check_plain_dir_name(const char *name, ok_response *res);
char *pool_bin_rows(const char *trash_list_json, size_t len);
int pool_bin_browse(app *a, const char *id, const char *path, ok_response *res);
int pool_bin_restore(app *a, const char *id, const char *name, ok_response *res);
int pool_bin_purge(app *a, const char *id, ok_response *res);
int pool_bin_empty_prepare(app *a, ok_response *res, int *pools_purged);
void pool_bin_empty_done(void);

/* ---- for the network share and the listener hooks (pool_share.c; dav.c, net_wire.c) ----
 *
 *   pool_share_served  the live shared directories served at the share root under their served
 *                      names (Go Registry.ServedNames over the catalog's plain names: a plain
 *                      directory keeps a clashing name, the pool gets its fallback name). 0 and a
 *                      malloc'd array (free()), or -1 when the registry or catalog is unusable.
 *   pool_share_find    1 and id when NAME is a served shared directory, 0 when not, -1 unusable.
 *   pool_share_locate  PATH ("" = its root) inside live pool POOL_ID for a read: 0 and the item
 *                      (folder, the member directory holding it: a file's holder, the lowest seq
 *                      member for a folder; available), else an HTTP status (404 missing).
 *   pool_share_list    the merged children of folder PATH (lowest seq holder per name, sorted by
 *                      name): 0, or an HTTP status (404 missing, 409 a file). Free with
 *                      pool_share_list_free. */
typedef struct pool_served {
    char id[33];
    char name[1024];
} pool_served;
typedef struct pool_share_item {
    int folder;
    int available;
    char member[33];
} pool_share_item;
typedef struct pool_share_child {
    char *name;
    int folder;
    int available; /* its holder is proven now (else listed from the catalog only) */
    char member[33];
} pool_share_child;
int pool_share_served(pool_served **out, size_t *n);
int pool_share_find(const char *name, char id[33]);
int pool_share_locate(const char *pool_id, const char *path, pool_share_item *it);
int pool_share_list(const char *pool_id, const char *folder, pool_share_child **out, size_t *n);
void pool_share_list_free(pool_share_child *c, size_t n);
/* pool_share_before_request: Go Engine.BeforeRequest: replays the pending journal steps of the
 * pool that can run now (takes a->data_mu itself only then): call WITHOUT a->data_mu held,
 * before a request inside the pool is served. */
void pool_share_before_request(const char *pool_id);

/* ---- share writes (pool_share_write.c; Go linux/dav/pool_write.go over linux/pool/write.go) ----
 *
 * Every function is called with a->data_mu HELD from the request's checks to its commit (Go:
 * writeMu, then the pool's mutex). Each probes every member afresh and answers 0 or an HTTP
 * status, with Go's error kind and clash in *er (PSW_*; clash "folder_at_path", "file_at_path",
 * "file_at_ancestor", "parent_missing" or ""). A 503 carries Retry-After: 30 on the share.
 *
 *   pool_sw_begin      poolBegin: POOL_ID still live and still served under TOP (NULL/"" skips the
 *                      name check), then the write gate (journal replay; 503 while an earlier
 *                      operation is half-applied). 404 when it is not. Release with pool_sw_end.
 *   pool_sw_place      Planner.Upload / UploadInGroup (GROUP "" = none): the member that takes a
 *                      file of SIZE bytes at REL: the holder (existing = overwrite in place) or a
 *                      placement. 503 holder away, 507 no room, 409 conflict (clash
 *                      folder_at_path / file_at_ancestor).
 *   pool_sw_parent     the parent folder of REL before a commit on MEMBER: 0 when it is there
 *                      (created on MEMBER as an explicit folder when it exists on other members
 *                      only; KNOWN_ON_MEMBER skips the probe), 409 (PSW_NOT_FOUND,
 *                      parent_missing) when no member holds it. MEMBER NULL: only check.
 *   pool_sw_new_folder Planner.NewFolder: the member for a new explicit folder (409 PSW_EXISTS
 *                      when a file or folder is there on any member, available or not).
 *   pool_sw_locate     Planner.Locate (reads): kind, holder, availability, size and sha of a file.
 *   pool_sw_file       Planner.File (ResolveFile): the holder of a file for a change in place
 *                      (404, 409 PSW_IS_FOLDER, 503 holder away).
 *   pool_sw_folder     Planner.Folder (ResolveFolder): the member whose explicit row shows it.
 *   pool_sw_plan_move  Planner.Move (PlanMove): folder source, or the file's holder with
 *                      dest_exists (same member: the move replaces it) / replace (a file on
 *                      another member: journalled). PSW_EXISTS without OVERWRITE, PSW_IS_FOLDER
 *                      for a folder at the destination with it.
 *   pool_sw_delete_folder / pool_sw_rmdir / pool_sw_move_folder / pool_sw_move_file_over
 *                      Engine.DeleteFolder / RemoveEmptyFolder / MoveFolder (REPLACE: Go
 *                      DestReplace, else DestMustBeFree; the parent must exist) / MoveFileOver
 *                      (REPLACE_FOLDER): journal entry first, then the members; what a member
 *                      away could not take is completed later and the answer is 503/500. */
typedef struct pool_sw pool_sw;
enum { PSW_NONE, PSW_EXISTS, PSW_IS_FOLDER, PSW_CONFLICT, PSW_NOT_FOUND, PSW_OTHER };
enum { PSW_KIND_NONE, PSW_KIND_FILE, PSW_KIND_FOLDER };
typedef struct pool_sw_err {
    int status;
    int kind;
    char clash[24];
} pool_sw_err;
typedef struct pool_sw_place_t {
    char member[33];
    int existing;
    int parent_on_member;
} pool_sw_place_t;
typedef struct pool_sw_loc {
    int kind;
    int available;
    char member[33];
    long long size;
    char sha[65];
} pool_sw_loc;
typedef struct pool_sw_move {
    int folder;
    char member[33];
    int dest_exists;
    int replace;
} pool_sw_move;
int pool_sw_begin(const char *pool_id, const char *top, pool_sw **out, pool_sw_err *er);
void pool_sw_end(pool_sw *w);
const char *pool_sw_id(const pool_sw *w);
int pool_sw_place(pool_sw *w, const char *rel, long long size, const char *group, pool_sw_place_t *out, pool_sw_err *er);
int pool_sw_parent(pool_sw *w, const char *rel, const char *member, int known_on_member, pool_sw_err *er);
int pool_sw_new_folder(pool_sw *w, const char *rel, char member[33], pool_sw_err *er);
int pool_sw_locate(pool_sw *w, const char *rel, pool_sw_loc *out, pool_sw_err *er);
int pool_sw_file(pool_sw *w, const char *rel, char member[33], pool_sw_err *er);
int pool_sw_folder(pool_sw *w, const char *rel, char member[33], pool_sw_err *er);
int pool_sw_plan_move(pool_sw *w, const char *from, const char *to, int overwrite, pool_sw_move *plan, pool_sw_err *er);
int pool_sw_delete_folder(pool_sw *w, const char *rel, pool_sw_err *er);
int pool_sw_rmdir(pool_sw *w, const char *rel, pool_sw_err *er);
int pool_sw_move_folder(pool_sw *w, const char *from, const char *to, int replace, int *dest_existed, pool_sw_err *er);
int pool_sw_move_file_over(pool_sw *w, const char *from, const char *to, int replace_folder, int *dest_existed,
                           pool_sw_err *er);

#endif
