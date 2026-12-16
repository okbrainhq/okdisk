/* pool_int.h - internal declarations shared by the files of the shared-directory module. */
#ifndef OKDISK_POOL_INT_H
#define OKDISK_POOL_INT_H

#include <pthread.h>
#include <stddef.h>

#include "app.h"
#include "pool_cli.h"
#include "pool_journal.h"
#include "pool_json.h"
#include "pool_reg.h"
#include "pool_util.h"

#define POOL_RETRY_AFTER 30
#define POOL_PATHBUF 4096

/* ---------------- errors ---------------- */

typedef enum {
    PK_NONE,
    PK_UNAVAILABLE,   /* 503 replica_unavailable */
    PK_CONFLICT,      /* 409 conflict */
    PK_NOSPACE,       /* 507 no_space */
    PK_EXISTS,        /* 409 exists */
    PK_MEMBER_FAILED, /* 500 member_error */
    PK_INVALID,       /* 400 invalid_argument */
    PK_IS_FOLDER,     /* 409 is_directory */
    PK_NOT_EMPTY,     /* 409 not_empty */
    PK_NOT_DIRECTORY, /* 409 not_directory */
    PK_NOT_FOUND,     /* 404 not_found */
    PK_POOL_STATE,    /* 409 conflict */
    PK_INSUFFICIENT,  /* 503 insufficient_stores */
    PK_CORE,          /* the core's code, status by HTTPStatusForCode */
    PK_INTERNAL,      /* 500 internal_error */
    PK_STEP_WAITS,    /* a step waits for the pool or member state */
    PK_MEMBER_MISSING,/* the member directory is not in the catalog */
    PK_REGISTRY,      /* 500 pool_registry_unavailable */
    PK_JOURNAL,       /* 500 pool_journal_unavailable */
    PK_VERIFY,        /* 500 verification_failed */
    PK_STOPPED,       /* a crash-test hook stopped the run */
    PK_DRAIN_OVER,    /* internal: the drain has nothing left to run */
    PK_DRAIN_CHANGED, /* internal: the file changed since the listing */
    PK_DRAIN_MORE,    /* internal: the drained member still holds files */
} perr_kind;

typedef struct perr {
    perr_kind kind;
    int status;
    int retry; /* a 503 that would carry Retry-After: 30 */
    char code[64];
    char msg[800];
    char clash[24]; /* folder_at_path, file_at_path, file_at_ancestor, parent_missing */
    int seq;
    char dir[POOL_ID_LEN + 1];
    char *extra; /* extra members of the error body: ,"k":v,... (malloc'd) */
    int file_error; /* drain: one file could not be moved (DrainFileError) */
    int in_doubt;   /* the registry/journal file was replaced but not made durable: the change is
                     * in memory and on disk, so the caller must not roll back what it describes */
} perr;

void perr_clear(perr *e);
/* *dst = *src without leaking dst's extra; src keeps nothing. */
void perr_move(perr *dst, perr *src);
int perr_set(perr *e, perr_kind kind, const char *fmt, ...) __attribute__((format(printf, 3, 4)));
/* From a failed CLI run: kind PK_CORE with the core's code (or the runner's). */
int perr_cli(perr *e, const pcli_res *r, const char *what);
/* Appends ,"key":<json> to e->extra. */
void perr_extra(perr *e, const char *key, const char *json);
int perr_is_core(const perr *e, const char *code);
/* The CLI code maps to "unavailable" (503) */
int perr_unavailable(const perr *e);
int pool_http_status_for_code(const char *code);

/* ---------------- module state (pool_state.c) ---------------- */

typedef struct pool_failmemo {
    char id[POOL_ID_LEN + 1];
    long long at_ms;
} pool_failmemo;

typedef struct pool_sys {
    app *a;
    int inited;
    int ready; /* registry and journal loaded */
    char service[POOL_PATHBUF], reg_path[POOL_PATHBUF], jr_path[POOL_PATHBUF], tmp[POOL_PATHBUF];
    pthread_mutex_t mu;
    int reg_loaded, reg_corrupt;
    int reg_missing; /* pools.json did not exist at the last load */
    char reg_err[600];
    pool_reg reg;
    int jr_loaded, jr_corrupt;
    char jr_err[600];
    pool_jr jr;
    unsigned long long jr_seq;
    pool_failmemo failed[64];
    size_t nfailed;
    long long last_reconcile;
    int reconcile_seconds;
    /* drains with a running job */
    char drains[16][POOL_ID_LEN + 1];
    size_t ndrains;
    char stops[16][POOL_ID_LEN + 1];
    size_t nstops;
    /* OKDISK_POOL_TEST_PAUSE=POINT:N:MARKERFILE */
    char hook_point[40];
    long hook_n, hook_seen;
    char hook_marker[POOL_PATHBUF];
    /* OKDISK_POOL_TEST_HOLD=POINT:N:MARKERFILE (waits until the marker is removed) */
    char hold_point[40];
    long hold_n, hold_seen;
    char hold_marker[POOL_PATHBUF];
    /* OKDISK_POOL_TEST_FAULT=POINT:N (the Nth pass of POINT fails) */
    char fault_point[40];
    long fault_n, fault_seen;
    /* A registry or journal write whose rename happened but whose directory fsync failed: the
     * new state is adopted in memory (memory and disk agree) and every later change is refused
     * until the daemon restarts and loads the files again (pool_recover). */
    int fenced;
    char fence_err[400];
} pool_sys;

extern pool_sys S;

int sys_init(app *a);
int sys_load(void); /* loads registry and journal; 0 when both are usable */
int sys_ok(perr *e); /* 0 when pools can be served, else e is the refusal */
int sys_writable(perr *e); /* sys_ok and not fenced by an in-doubt registry/journal write */

/* Copies; 0 when found. */
int sys_pool(const char *id, pool_def *out);
int sys_reg_snapshot(pool_reg *out);
typedef int (*reg_fn)(pool_reg *r, void *arg, perr *e);
int sys_reg_update(reg_fn fn, void *arg, perr *e);

int sys_jr_add(const pool_op *op, perr *e);
typedef int (*op_fn)(pool_op *o, void *arg, perr *e);
/* Applies fn to a copy, stamps finished, writes the journal. out (if not NULL) gets a copy of the
 * stored entry. */
int sys_jr_update(const char *id, op_fn fn, void *arg, pool_op *out, perr *e);
typedef int (*step_match)(const pool_step *s, void *arg);
int sys_jr_cancel(const char *id, const char *result, step_match match, void *arg, pool_op *out, perr *e);
int sys_jr_get(const char *id, pool_op *out);
int sys_jr_pending(const char *pool_id, pool_jr *out); /* pool_id NULL: every pool */
int sys_jr_all(pool_jr *out);
int sys_jr_has_pending(const char *pool_id);
int sys_jr_blocking(const char *pool_id);
/* 1 when the member has a pending step on a path (not dir-level). */
int sys_jr_member_owes(const char *pool_id, const char *dir_id);
int sys_hides(pool_hides *out, unsigned long long *seq);
unsigned long long sys_jr_seq(void);
void sys_note_failure(const char *op_id);
int sys_throttled(const char *op_id);

int sys_drain_claim(const char *op_id); /* 1 when this caller now runs the drain */
void sys_drain_release(const char *op_id);
int sys_drain_running(const char *op_id);
/* A cancel asks the runner to stop before its next file. */
void sys_drain_stop(const char *op_id, int on);
int sys_drain_stopping(const char *op_id);

/* The crash-test hook. Never returns when it fires (it waits to be killed). */
void pool_hook(const char *point, const pool_op *op, size_t step);
int pool_fault(const char *point); /* 1 on the Nth pass of OKDISK_POOL_TEST_FAULT's POINT */

/* 1 when the staging directory has room for size more bytes (plus a margin). */
int sys_staging_room(long long size);
/* Removes leftovers of an earlier run from the staging directory (start-up only). */

/* Runs okdiskctl on the app's state. */
int core_run(pcli_res *r, const char *const args[]);
/* Same, mapped to perr on failure. */
int core_do(pcli_res *r, perr *e, const char *const args[]);

/* ---------------- views and facts (pool_view.c) ---------------- */

enum { PF_ERROR, PF_PROVEN, PF_UNAVAIL };
enum { K_NONE, K_FILE, K_FOLDER };

typedef struct prow {
    char *path;
    long long size, gen;
    char sha[65];
} prow;

typedef struct pchild {
    char *name;
    int folder, explicit_;
    long long size, gen;
    char sha[65];
    char *attrs; /* raw JSON object or NULL */
} pchild;

typedef struct pbrowse {
    char *folder;
    int status; /* 0 listed, 1 not_found, 2 unprovable/absent, 3 a file, -1 error */
    int proven;
    size_t n;
    pchild *c;
} pbrowse;

typedef struct pmem {
    int seq;
    char dir[POOL_ID_LEN + 1];
    int proof;
    char err[64], errmsg[400];
    int listed; /* files below were read */
    prow *files;
    size_t nfiles;
    int have_store;
    char store[POOL_ID_LEN + 1];
    int online, writable;
    long long avail;
    int nonew;
    int excluded; /* left out of placement (the member a drain empties) */
    pbrowse *bc;
    size_t nbc;
} pmem;

typedef struct pview {
    pool_def pool;
    pool_hides hides;
    int raw;
    pmem *m;
    size_t n;
} pview;

enum { VIEW_ROOT = 0, VIEW_LIST = 1 };     /* what each member's look reads */
enum { STORES_NONE = 0, STORES_STATUS = 1, STORES_INSIGHTS = 2 };

/* Opens a view of the members of p: dirs (NULL = the active members, in seq order), read with
 * VIEW_LIST (every file, for facts) or VIEW_ROOT (the proof only). raw: without the hide filters.
 * The read is repeated while the journal changes under it (StableHides). */
int view_open(pview *v, const pool_def *p, const char *const *dirs, size_t ndirs, int mode, int stores, int raw, perr *e);
/* A view of the given member directories without a pool (seq 0). */
int view_open_dirs(pview *v, const char *const *dirs, size_t n, int mode, int stores, int raw, perr *e);
void view_close(pview *v);
pmem *view_member(pview *v, const char *dir_id);

typedef struct pfacts {
    int kind;
    const prow *file;
    int explicit_;
    long long folder_gen;
    int file_at_ancestor;
    long long stem_files, group_files;
    int explicit_group;
    int held;
} pfacts;

int view_facts(pview *v, pmem *m, const char *path, int stem, const char *group, pfacts *f, perr *e);
int mem_usable(const pmem *m, const pfacts *f);
int mem_has_room(const pmem *m, long long size, long long reserve);

typedef struct plocated {
    int kind;
    pmem *member;  /* the holder a read goes to (lowest seq) */
    int available;
    const prow *file;
    pmem *holders[64];
    size_t nholders;
    pmem *unavail[64];
    size_t nunavail;
    int explicit_; /* a folder held explicitly by some member */
} plocated;

int view_locate(pview *v, const char *path, plocated *loc, perr *e);

typedef struct pplace {
    pmem *member;
    int existing;
    int parent_on_member;
    const char *reason;
    int spilled;
} pplace;

int view_place(pview *v, const char *path, long long size, const char *group_override, pplace *out, perr *e);
int view_place_folder(pview *v, const char *path, pplace *out, perr *e);
/* Members excluded from a placement (drain source). */
void view_exclude(pview *v, const char *dir_id);

/* Raw browse of one member folder (cached in the view). */
pbrowse *view_browse(pview *v, pmem *m, const char *folder, perr *e);

/* ---------------- engine (pool_engine.c) ---------------- */

/* Catalog places of a directory (`status`). */
enum { WHERE_ABSENT, WHERE_LIVE, WHERE_BIN, WHERE_PURGED };
typedef struct pcatalog {
    pj_val *doc;
    int usable;
} pcatalog;
int catalog_load(pcatalog *c, perr *e);
void catalog_free(pcatalog *c);
int catalog_where(const pcatalog *c, const char *dir_id, const char **trash_id);
const pj_val *catalog_dir(const pcatalog *c, const char *dir_id);

int op_new(pool_op *o, const char *kind, const char *pool_id, int ordered, const char *const *kv);
/* Runs every pending step that can run now; o is updated to the stored entry. */
int engine_start(pool_op *o, const pool_def *p, perr *e);
int engine_reconcile_pool(const char *pool_id, int force, int *replayed, perr *e); /* caller holds a->data_mu */
void engine_reconcile_all(const char *why);       /* takes a->data_mu */
void engine_before_request(const char *pool_id);  /* takes a->data_mu only when something can run */
int engine_write_gate(pool_def *p, perr *e);      /* caller holds a->data_mu; p is refreshed */
int engine_converge(const char *pool_id, pool_jr *created, int *pending, int *removed, perr *e); /* caller holds a->data_mu */
int engine_exec_step(pool_op *o, size_t i, perr *runerr);

/* Folder operations (caller holds a->data_mu, gate passed). The entry (if written) goes to *op. */
int engine_delete_folder(pool_def *p, const char *path, pool_op *op, int *wrote, perr *e);
int engine_rmdir(pool_def *p, const char *path, pool_op *op, int *wrote, perr *e);
#define DEST_FREE 0
#define DEST_REPLACE_EMPTY 1
#define DEST_REPLACE 2 /* WebDAV MOVE with Overwrite: T: a file or folder at the destination is binned first */
int engine_move_folder(pool_def *p, const char *from, const char *to, int dest_mode, int require_parent, pool_op *op,
                       int *wrote, int *dest_existed, perr *e);
int engine_move_file_over(pool_def *p, const char *from, const char *to, pool_op *op, int *wrote, perr *e);
/* replace_folder: a folder at the destination goes into the bin too (WebDAV MOVE with Overwrite:
 * T onto a collection, Go MoveFileOver(replaceFolder)); *dest_existed as Go OpResult.DestExisted. */
int engine_move_file_over_ex(pool_def *p, const char *from, const char *to, int replace_folder, pool_op *op, int *wrote,
                             int *dest_existed, perr *e);
int unfinished_error(const pool_def *p, const pool_op *op, const char *path, perr *e);

/* Lifecycle */
int engine_rename_pool(const char *pool_id, const char *name, char *old_name, size_t cap, pool_jr *ops, int *pending,
                       perr *deferred, perr *e);
int engine_delete_pool(const char *pool_id, pool_jr *ops, int *pending, perr *deferred, perr *e);
int engine_restore_pool(const char *pool_id, const char *new_name, char *old_name, size_t cap, pool_jr *ops, int *pending,
                        perr *deferred, perr *e);
int engine_purge_pool(const char *pool_id, pool_jr *ops, int *pending, int *removed, perr *deferred, perr *e);

/* Plain directory names of the catalog (live, reserved names left out). */
int catalog_plain_names(const pcatalog *c, char ***names, size_t *n);
void free_names(char **names, size_t n);

/* ---------------- in-place writes (pool_write.c) ---------------- */

/* PATCH of a file (write-at, write-at-if-generation, resize) and POST .../attrs (setattrs) of a
 * live pool: resolved to the one member holding the path, never placed (pool_write.go). Both
 * take a->data_mu and the write gate themselves and set the response. */
int pool_route_patch(app *a, const ok_request *req, ok_response *res, pool_def *p, const char *path);
int pool_route_attrs(app *a, const ok_request *req, ok_response *res, pool_def *p);

/* Request and reply helpers of pool.c used by pool_write.c (same semantics as the routes). */
int pw_reply_code(ok_response *res, int status, const char *code, const char *msg);
int pw_reply_perr(ok_response *res, perr *e);
int pw_header(const ok_request *req, const char *name, char *out, size_t cap); /* 1 once, 0 absent, -1 repeated/too long */
int pw_json_body(const ok_request *req, ok_response *res, pj_val **obj);       /* reply set and *obj NULL on failure */
int pw_body_path(ok_response *res, const pj_val *body, const char *key, char *out, size_t cap, int *done);
int pw_begin_write(app *a, pool_def *p, perr *e); /* a->data_mu + write gate; released on failure */
int pw_reply_member_result(ok_response *res, int status, pj_val *doc, const char *member, const char *pool_id);
int pw_valid_attrs_tuple(const char *s);
int pw_stage_file(char *out, size_t cap, int *fd);

/* ---------------- drain (pool_drain.c) ---------------- */

int drain_start(const char *pool_id, int seq, int discard_bin, pool_op *op, perr *e); /* caller holds a->data_mu */
int drain_run(const char *op_id, int (*cancelled)(void *), void *ctx, perr *e);     /* takes a->data_mu per file */
int drain_settle_transfer(const char *op_id, perr *e);                              /* caller holds a->data_mu */
int drain_settle_interrupted(const char *pool_id, perr *e);                         /* caller holds a->data_mu */
void drain_settle_all(void);                                                        /* takes a->data_mu */
int drain_cancel(const char *pool_id, pool_op *op, perr *e);                        /* caller holds a->data_mu */
void drain_status_json(pj_buf *b, const pool_op *op);
int drain_is_op(const pool_op *op);
/* Submits a job for a pending drain (or runs nothing when it already runs). */
void drain_launch(const char *op_id);
void drain_launch_pending(void);

/* ---------------- registry rebuild (pool_rebuild.c) ---------------- */

#define POOL_MIN_STORES 2

typedef struct rb_note {
    char pool[POOL_ID_LEN + 1];
    char dir[POOL_ID_LEN + 1];
    char detail[700];
} rb_note;

typedef struct rb_notes {
    size_t n;
    rb_note v[512];
} rb_notes;

/* RebuildRegistry of linux/pool/rebuild.go from a `status` document: a valid registry in pool id
 * order (out), with notes. 0, or -1 when out of memory. */
int rebuild_registry(const pj_val *status, long long now, pool_reg *out, rb_notes *notes);
/* tryRebuild: 1 when a rebuilt registry was written. Takes rb_mu, then a->data_mu: never call it
 * while holding a->data_mu or S.mu. why: "start", "timer", "request", "create". */
int pool_try_rebuild(const char *why);
void rebuild_set_pending(int on);
int rebuild_pending(void);
/* ,"rebuild_pending":true and ,"rebuilt":{...} members of the registry view. */
void rebuild_view(pj_buf *b);

/* ---------------- bin groups (pool_bin.c) ---------------- */

void bin_load(void);                   /* <service>/pool-bin.json; one that cannot be used is left alone */
int bin_usable(void);
void bin_sync(void);                   /* records the bin items of every journal entry (start) */
void bin_record(const pool_op *o);     /* after a step that made a bin item */
void bin_remove_items(const char *const *trash_ids, size_t n);
void bin_remove_pool(const char *pool_id);
void bin_remove_dir(const char *dir_id); /* dropMember: the member's items leave every group */
/* Object obj re-encoded with sorted keys, members keys[i] replaced/added by raw JSON vals[i]. */
void pb_obj_with(pj_buf *b, const pj_val *obj, const char *const *keys, const char *const *vals, size_t n);

/* pool.c: the lifecycle answers of restore and purge (caller holds a->data_mu). */
int pool_admin_restore(ok_response *res, const char *id, const char *name);
int pool_admin_purge(ok_response *res, const char *id);
/* pool.c: the JSON views of /api/status and /api/pools. */
void pool_registry_view(pj_buf *b);
void pool_journal_view(pj_buf *b);

#ifdef OKDISK_POOL_TEST_ROUTES
int pool_test_route(app *a, const ok_request *req, ok_response *res, const char *rest); /* pool_testroutes.c */
#endif

/* ---------------- forget lost disk (pool_forget.c) ---------------- */

typedef struct forget_result {
    pool_def pool; /* the registry entry afterwards (have_pool) */
    int have_pool, removed;
    pool_member member;
    pool_op op;    /* the journal entry as stored */
    char file[200];
    long long lost_files, lost_bytes;
    char store_id[POOL_ID_LEN + 1];
    int store_unregistered, store_pending;
    char *store_kept;
} forget_result;

/* ForgetMember (caller holds a->data_mu). */
int forget_member(const char *pool_id, int seq, forget_result *out, perr *e);
void forget_result_free(forget_result *r);
/* Runs a lost_export, dir_forget or store_unregister step (from apply_dir). */
int forget_apply(const pool_op *o, const pool_step *s, const char **result, perr *e);

typedef struct lost_info {
    char name[161];
    char *pool, *pool_name, *dir, *store, *store_path, *operation;
    long long member, created, files, bytes, size_bytes;
    int index_available, complete;
} lost_info;

int lost_valid_name(const char *name);
int lost_read_info(const char *name, lost_info *li); /* 0 when it is a list of lost files */
void lost_info_free(lost_info *li);
void lost_infos_free(lost_info *l, size_t n);
int lost_list(const char *pool_id, lost_info **out, size_t *n); /* newest first; pool_id NULL: all */
void lost_info_json(pj_buf *b, const lost_info *li);           /* lostFileView */
int lost_list_json(pj_buf *b, const char *pool_id);            /* [lostFileView...] */
int lost_open(const char *name);                               /* read-only fd of a regular list, or -1 */
/* addDiskViews of one layout row: draining, store_reason, actions. */
int forget_disk_state(const char *pool_id, int *busy, int *forgetting);
int forget_member_draining(const char *pool_id, const char *dir_id);
void forget_row_views(pj_buf *b, const pcatalog *c, int have_cat, const pool_def *p, const char *dir_id, int busy, int forgetting,
                      size_t active);

/* Shared with pool_drain.c: a forget or a drain still on its way (PendingDiskOp), and dropMember. */
int pool_pending_disk_op(const char *pool_id, char id[POOL_ID_LEN + 1], char kind[32]);
int pool_drop_member(const char *pool_id, const char *dir, const char *except, perr *e);
/* When set, engine_exec_step moves the error of a failing step here (the forget reports it). */
extern __thread perr *engine_step_capture;

#endif
