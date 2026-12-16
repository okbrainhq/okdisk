/* pool_journal.h - the pending-operation journal <service-dir>/pool-ops.json (linux/pool/journal.go,
 * disks.go). Same format (version 1), same validation; entries with actions this build cannot run
 * are kept as they are and reported as stuck. */
#ifndef OKDISK_POOL_JOURNAL_H
#define OKDISK_POOL_JOURNAL_H

#include <stddef.h>

#include "pool_util.h"

#define POOL_MAX_FINISHED_OPS 100
#define POOL_MAX_STEP_ERROR 500

/* Actions */
#define ACT_FOLDER_DELETE "folder_delete"
#define ACT_RMDIR "rmdir"
#define ACT_FOLDER_RENAME "folder_rename"
#define ACT_FILE_DELETE "file_delete"
#define ACT_FILE_MOVE "file_move"
#define ACT_DIR_RENAME "dir_rename"
#define ACT_DIR_DELETE "dir_delete"
#define ACT_TRASH_RESTORE "trash_restore"
#define ACT_TRASH_PURGE "trash_purge"
#define ACT_LOST_EXPORT "lost_export"
#define ACT_DIR_FORGET "dir_forget"
#define ACT_STORE_UNREGISTER "store_unregister"
#define ACT_DRAIN_MOVE "drain_move"
#define ACT_DRAIN_REMOVE "drain_remove"

/* Results and step error codes */
#define RES_APPLIED "applied"
#define RES_ALREADY "already_applied"
#define RES_MEMBER_GONE "member_gone"
#define RES_CANCELLED "cancelled"
#define SERR_UNAVAILABLE "unavailable"
#define SERR_UNSUPPORTED "unsupported"
#define SERR_FAILED "error"
#define SERR_POOL_STATE "pool_state"
#define SERR_MEMBER_MISSING "member_missing"

#define PHASE_COPY "copy"
#define PHASE_DELETE "delete"

typedef struct pool_kv {
    char *k, *v;
} pool_kv;

typedef struct pool_args { /* string map, kept sorted by key */
    size_t n;
    pool_kv *kv;
} pool_args;

typedef struct pool_step {
    char dir_id[POOL_ID_LEN + 1];
    char *action;
    pool_args args;
    int has_hide;
    char *hide;
    int done; /* state "done" (else "pending") */
    char trash_id[POOL_ID_LEN + 1];
    char *result;     /* NULL = absent */
    long long attempts;
    char *error_code; /* NULL = absent */
    char *error;      /* NULL = absent */
    long long updated;
} pool_step;

typedef struct pool_op {
    char id[POOL_ID_LEN + 1];
    char *kind;
    char pool[POOL_ID_LEN + 1];
    pool_args args;
    long long created, finished;
    int ordered;
    size_t ns;
    pool_step *s;
} pool_op;

typedef struct pool_jr {
    size_t n;
    pool_op *ops;
} pool_jr;

typedef enum { OPST_DONE, OPST_PENDING, OPST_WAITING, OPST_STUCK } pool_opstatus;

const char *args_get(const pool_args *a, const char *k); /* NULL when absent */
long long args_int(const pool_args *a, const char *k);   /* 0 when absent, malformed or negative */
int args_set(pool_args *a, const char *k, const char *v); /* v NULL or "" deletes */
void args_free(pool_args *a);
int args_clone(const pool_args *src, pool_args *dst);

void step_free(pool_step *s);
void op_free(pool_op *o);
int op_clone(const pool_op *src, pool_op *dst);
void jr_free(pool_jr *j);
int jr_clone(const pool_jr *src, pool_jr *dst);

/* Allocates a step (action and args given as key/value pairs, NULL-terminated). */
int step_init(pool_step *s, const char *dir_id, const char *action, const char *hide /* NULL: none */,
              const char *const *kv);
int op_add_step(pool_op *o, pool_step *s); /* takes ownership */

int op_done(const pool_op *o);
size_t op_pending(const pool_op *o);
int op_blocking(const pool_op *o);
pool_opstatus pool_op_status(const pool_op *o);
const char *op_status_name(pool_opstatus s);

int action_dir_level(const char *a);
int action_known(const char *a);
int action_disk(const char *a);
int action_background(const char *a);

int jr_decode(const char *data, size_t len, pool_jr *out, char *why, size_t cap);
char *jr_encode(const pool_jr *j, size_t *len, char *why, size_t cap);
int jr_validate(const pool_jr *j, char *why, size_t cap);
/* Drops the oldest finished entries beyond POOL_MAX_FINISHED_OPS. */
void jr_prune(pool_jr *j);

pool_op *jr_find(const pool_jr *j, const char *id);

/* ---------------- hide filters (hide.go) ---------------- */

#define HIDE_NONEW "\x01no-new"
#define HIDE_LEAVING "\x01leaving"

typedef struct pool_hide {
    char dir_id[POOL_ID_LEN + 1];
    char *prefix; /* a path prefix ("" = the whole member), or HIDE_NONEW / HIDE_LEAVING */
} pool_hide;

typedef struct pool_hides {
    size_t n;
    pool_hide *h;
} pool_hides;

int jr_hides(const pool_jr *j, pool_hides *out);
void hides_free(pool_hides *h);
int hides_covers(const pool_hides *h, const char *dir_id, const char *path);
int hides_marked(const pool_hides *h, const char *dir_id, const char *mark);
int hides_any(const pool_hides *h, const char *dir_id);

#endif
