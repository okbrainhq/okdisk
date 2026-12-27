/* okd.h - internal shared declarations for the OKDisk C core. */
#ifndef OKD_INTERNAL_H
#define OKD_INTERNAL_H

#define _GNU_SOURCE 1
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <sys/types.h>
#include <sqlite3.h>

#include "okdisk.h"

#define OKD_ID_HEX 32           /* random ids: 128-bit lowercase hex */
#define OKD_SHA_HEX 64
/* Non-hex: cannot be passed as a restorable bin item ID. */
#define OKD_PURGED_DIR "purged"
#define OKD_MAX_R 16
#define OKD_MAX_PATH 1024       /* logical file path inside a directory */
#define OKD_MAX_NAME 255
#define OKD_MAX_KEY 200         /* idempotency key */
#define OKD_MAX_RECORD (256 * 1024)
#define OKD_PLAN_TTL_SECONDS (24 * 3600)
#define OKD_SCHEMA_VERSION 3   /* optional replicated per-path metadata */
#define OKD_ATTRS_CAP 72
#define OKD_MAX_ATTR_TIME 4294967295999999999LL

/* ---------- errors ---------- */
typedef struct {
    char code[48];
    char msg[512];
} okd_err;

int okd_fail(okd_err *e, const char *code, const char *fmt, ...)
    __attribute__((format(printf, 3, 4)));
int okd_exit_for(const char *code);
const char *okd_errno_code(int er); /* ENOSPC/EDQUOT -> "no_space", else "io_error" */

/* ---------- growable buffer ---------- */
typedef struct {
    char *p;
    size_t len, cap;
} okd_buf;

void buf_init(okd_buf *b);
void buf_free(okd_buf *b);
void buf_reset(okd_buf *b);
void buf_put(okd_buf *b, const void *d, size_t n);
void buf_puts(okd_buf *b, const char *s);
void buf_printf(okd_buf *b, const char *fmt, ...) __attribute__((format(printf, 2, 3)));
char *buf_take(okd_buf *b);   /* returns NUL-terminated string, resets buffer */
const char *buf_cstr(okd_buf *b);

/* ---------- JSON writer ---------- */
typedef struct {
    okd_buf b;
    int depth;
    unsigned char comma[64];
} okd_jw;

void jw_init(okd_jw *w);          /* fields mode: depth 0 holds "k":v,... */
void jw_free(okd_jw *w);
void jw_obj(okd_jw *w, const char *key);
void jw_end_obj(okd_jw *w);
void jw_arr(okd_jw *w, const char *key);
void jw_end_arr(okd_jw *w);
void jw_str(okd_jw *w, const char *key, const char *v);   /* NULL -> null */
void jw_int(okd_jw *w, const char *key, long long v);
void jw_bool(okd_jw *w, const char *key, int v);
void jw_null(okd_jw *w, const char *key);
void jw_raw(okd_jw *w, const char *key, const char *raw);
void json_escape(okd_buf *b, const char *s);

/* ---------- JSON parser (small DOM, bounded) ---------- */
typedef enum { JN_NULL, JN_BOOL, JN_NUM, JN_STR, JN_ARR, JN_OBJ } jn_type;
typedef struct jnode {
    jn_type t;
    long long num;
    int is_int;
    int b;
    char *s;               /* string value */
    char *key;             /* member key when inside an object */
    struct jnode *kids;    /* first child */
    struct jnode *next;    /* sibling */
    size_t n;
} jnode;

jnode *json_parse(const char *text, size_t len, okd_err *e);
void json_free(jnode *n);
const jnode *jget(const jnode *obj, const char *key);
const char *jstr(const jnode *obj, const char *key);         /* NULL if absent/not string */
int jint(const jnode *obj, const char *key, long long *out);  /* 0 ok, -1 absent/not int */

/* ---------- sha256 ---------- */
typedef struct {
    uint32_t h[8];
    uint64_t len;
    unsigned char buf[64];
    size_t used;
} okd_sha;
void sha_init(okd_sha *s);
void sha_update(okd_sha *s, const void *d, size_t n);
void sha_final(okd_sha *s, unsigned char out[32]);
void sha_final_hex(okd_sha *s, char out[OKD_SHA_HEX + 1]);
void sha_hex(const void *d, size_t n, char out[OKD_SHA_HEX + 1]);

/* ---------- util ---------- */
int okd_random_id(char out[OKD_ID_HEX + 1], okd_err *e);
long long okd_now(void);
int is_hex_id(const char *s, size_t n);
int valid_logical_path(const char *p);
int valid_name(const char *p);
int valid_idem_key(const char *p);
int path_is_within(const char *inner, const char *outer); /* component-wise, both absolute canonical */
char *okd_realpath(const char *p);  /* malloc'd or NULL */
char *okd_realpath_parent(const char *p); /* realpath of parent + basename for not-yet-existing paths */
int fsync_dirfd_path(int dirfd, const char *rel, okd_err *e);
int read_file_at(int dirfd, const char *rel, size_t max, okd_buf *out, okd_err *e); /* 1 ok, 0 missing, -1 err */
int write_all(int fd, const void *d, size_t n);
int write_sparse(int fd, const void *d, size_t n); /* fresh sequential output only; caller sets final length */
int set_sparse_size(int fd, off_t size);
int mkdirs_at(int dirfd, const char *rel, okd_err *e); /* mkdir -p with parent fsync */

/* fault / crash injection for tests (env driven, no-ops otherwise) */
void okd_crashpoint(const char *name);
int okd_failpoint(const char *name);

/* opt-in structured progress reporting on stderr (enabled when OKDISK_PROGRESS=1) */
void okd_progress(const char *phase, int percent, long long current, long long total, const char *fmt, ...)
    __attribute__((format(printf, 5, 6)));

/* ---------- optional verified range index ---------- */
#define OKD_BLOCK_BYTES 65536
#define OKD_RANGE_LAZY_LIMIT (256LL << 20)
#define OKD_RANGE_DEPTH 19 /* 32 GiB / 64 KiB = 2^19 leaves */
typedef struct {
    unsigned char (*leaves)[32];
    size_t count, capacity, used;
    long long total, limit;
    okd_sha block;
} okd_range_builder;                              /* zero limit disables collection */
void range_feed(okd_range_builder *b, const void *data, size_t n);
void range_discard(okd_range_builder *b);
void range_publish(okd_range_builder *b, const char *state, const char *catalog, const char *object,
                   long long size, long long file_limit);

typedef struct {
    int fd;
    size_t base;
    unsigned char root[32];
    struct { size_t node; unsigned char digest[32]; } siblings[OKD_RANGE_DEPTH]; /* per read only */
    long long bytes_read;
} okd_range_index;
void range_open(okd_range_index *idx, const char *state, const char *catalog, const char *object, long long size);
void range_close(okd_range_index *idx);
int range_leaf(okd_range_index *idx, size_t block, unsigned char out[32]); /* 0 if authenticated */
int range_block_matches(const void *data, size_t n, const unsigned char want[32]);

/* ---------- stores ---------- */
typedef struct {
    char id[OKD_ID_HEX + 1];
    char *path;
    long long ino, dev;
    int fd;            /* store root dirfd, -1 when closed */
    int lock_fd;       /* store lock fd */
    int online;
    char reason[64];   /* offline reason */
    long long cur_dev; /* st_dev observed */
} okd_store;

/* open + verify marker identity (catalog, id, root inode). Sets online/reason. readonly: open nothing for write */
int store_open(okd_store *s, const char *catalog_id, int check_ino);
void store_close(okd_store *s);
int store_reason_missing(const char *reason);
int store_probe_missing(okd_store *s, const char *catalog_id);
int store_lock(okd_store *s, int exclusive, okd_err *e);
int store_read_marker(int fd, char id[OKD_ID_HEX + 1], char cat[OKD_ID_HEX + 1], okd_err *e);

/* durable no-replace file publish into rel path (dirs created). Returns 0 ok, 1 exists-identical,
 * -1 error (e set; code "conflict" when exists with different bytes). */
int store_publish(okd_store *s, const char *rel, const void *data, size_t n, okd_err *e);
/* durable replace (for fence files) */
int store_replace(okd_store *s, const char *rel, const void *data, size_t n, okd_err *e);
/* object helpers */
void object_rel(const char *sha, char out[128]);
/* Optional PATCH hint: one already verified, open base fd per destination store (or -1).
 * The complete input stream is authoritative; only this range differs from the base before resize. */
typedef struct {
    const int *base_fds;
    long long offset, length;
} okd_object_overlay;
int store_put_object_from_fd(okd_store **stores, int n, int infd, const okd_object_overlay *overlay,
                             char sha_out[OKD_SHA_HEX + 1], long long *size_out, okd_range_builder *range, okd_err *e);
/* 1 ok, 0 missing, -2 proven corrupt (content/size mismatch or not a regular file),
 * -1 could not be read (I/O error, e set): never evidence of corruption */
int store_verify_object(okd_store *s, const char *sha, long long size, okd_err *e);
int store_copy_object(okd_store *src, okd_store *dst, const char *sha, long long size, okd_err *e);
int store_quarantine(okd_store *s, const char *rel, okd_err *e);
int store_exists(okd_store *s, const char *rel);
void commit_rel(const char *dir_id, long long gen, char out[256]);

/* ---------- records ---------- */
/* mode, atime, mtime, ctime. Times are packed seconds * 1e9 + nanoseconds.
 * -1 means absent, and -2 is accepted only in requests (server time). */
int attrs_parse(const char *text, long long out[4], int request);
int attrs_resolve(okd_err *e, char out[OKD_ATTRS_CAP], const char *old, const char *request, int touch);
void attrs_emit(okd_jw *w, const char *attrs);

typedef struct {
    char *raw;             /* exact bytes */
    size_t rawlen;
    char hash[OKD_SHA_HEX + 1];
    char catalog_id[OKD_ID_HEX + 1];
    char dir_id[OKD_ID_HEX + 1];
    long long gen;
    char parent[OKD_SHA_HEX + 1];
    char txid[OKD_ID_HEX + 1];
    long long epoch;
    long long replicas;
    int nstores;
    char stores[OKD_MAX_R][OKD_ID_HEX + 1];
    char op[16];          /* create | put | put_excl | delete | assign | trash | trash_folder | rmdir |
                           * trash_subtree | rmdir_grouped | folder_create |
                           * folder_rename | move | restore | dir_rename | dir_trash | dir_restore |
                           * trash_purge | trash_empty | dir_purge */
    char *name;           /* create, dir_rename, dir_restore */
    char *path;           /* put/delete/trash/trash_folder/folder_create/folder_rename (source)/restore (target) */
    char *new_path;       /* folder_rename / move target; serialized only when set */
    char trash[OKD_ID_HEX + 1]; /* restore or purge: the bin item (txid of the trashing commit) */
    char object[OKD_SHA_HEX + 1];
    long long size;
    char *idem;
    char prepare[OKD_SHA_HEX + 1];
    char old_store[OKD_ID_HEX + 1];
    char new_store[OKD_ID_HEX + 1];
    char transition[OKD_ID_HEX + 1];
    long long time;
    char attrs[OKD_ATTRS_CAP];
} okd_record;

void record_free(okd_record *r);
int record_parse(const char *raw, size_t n, okd_record *r, okd_err *e);
void record_serialize(const okd_record *r, okd_buf *out); /* canonical bytes */
/* read commit gen of dir from store: 1 ok, 0 missing, -1 invalid (e set) */
int store_read_commit(okd_store *s, const char *dir_id, long long gen, okd_record *r, okd_err *e);
/* 1 when both records claim the same transaction (catalog, dir, generation, txid) */
int record_same_transaction(const okd_record *a, const okd_record *b);

/* ---------- context ---------- */
typedef struct {
    char *state_dir;
    char *db_path;
    char *lock_path;
    sqlite3 *db;
    int lock_fd;
    int strict_readonly;
    char catalog_id[OKD_ID_HEX + 1];
    char kind[24];
    okd_jw out;          /* result fields */
    okd_buf warnings;    /* JSON array items, comma separated */
    int nwarn;
    okd_err err;
    okd_store *stores;
    int nstores;
} okd_ctx;

void ctx_warn(okd_ctx *c, const char *code, const char *fmt, ...) __attribute__((format(printf, 3, 4)));

/* state / db */
enum { DB_READ_RECOVER = 1, DB_READ_STRICT };
int ctx_open(okd_ctx *c, const char *state_dir, int create, int exclusive, int readonly);
void ctx_close(okd_ctx *c);
int db_exec(okd_ctx *c, const char *sql);
int db_begin(okd_ctx *c);
int db_commit(okd_ctx *c);
void db_rollback(okd_ctx *c);
int db_step_failed(okd_ctx *c, int rc, const char *what); /* rollback; no_space on SQLITE_FULL */
int db_row(okd_ctx *c, sqlite3_stmt *st, const char *what); /* 1 row, 0 done, -1 read error (err set) */
sqlite3_stmt *db_prep(okd_ctx *c, const char *sql);
int db_os_error(sqlite3 *db); /* errno of the last failed OS call on db's main file in this process, else 0 */
const char *db_err_code(sqlite3 *db, int rc); /* corrupt/locked/no_space/io_error (EIO-caused CORRUPT: io_error) */
int db_fail(okd_err *e, sqlite3 *db, int rc, const char *what, const char *detail); /* always -1 */
int db_schema_create(sqlite3 *db, okd_err *e);
int db_load_stores(okd_ctx *c);
okd_store *ctx_store(okd_ctx *c, const char *id);
int db_meta_get(sqlite3 *db, const char *key, char *out, size_t n); /* 0 found, -1 absent, -2 read error */
int db_meta_set(sqlite3 *db, const char *key, const char *val);
int ctx_lock_state(okd_ctx *c, int exclusive);

/* directory row */
typedef struct {
    char id[OKD_ID_HEX + 1];
    char name[OKD_MAX_NAME + 1];
    long long replicas, epoch, head_gen;
    char head_hash[OKD_SHA_HEX + 1];
    char state[24];
    char detail[256];
    int nmembers;
    char members[OKD_MAX_R][OKD_ID_HEX + 1];
    int has_pending;
    char pending_txid[OKD_ID_HEX + 1];
    long long pending_gen;
    char trash_id[OKD_ID_HEX + 1]; /* empty for live, txid for bin, OKD_PURGED_DIR after permanent deletion */
    long long trashed_gen, trashed_at;
} okd_dir;

int dir_load(okd_ctx *c, const char *dir_id, okd_dir *d); /* 1 found, 0 missing, -1 err */
int db_apply_record(okd_ctx *c, const okd_record *r);
int db_purge_dir_rows(okd_ctx *c, const char *dir_id, const char *trash_id, int again);
/* 1 if adding a name changes a managed parent, 0 if not, -1 on read error. */
int db_put_touches_parent(okd_ctx *c, const char *dir, const char *path);     /* fold one commit into the index */
/* Exclusive verifier: -1 error, 0 unused, 1 names the live creation, 2 retired. */
int db_exclusive_status(okd_ctx *c, const char *dir_id, const char *path, const char *key);

/* ops (each returns 0 on success, -1 on error with c->err set) */
int op_status(okd_ctx *c);
int op_insights(okd_ctx *c);
int op_register(okd_ctx *c, const char *path);
int op_unregister(okd_ctx *c, const char *sid);
int op_mkdir(okd_ctx *c, const char *name, const char *rstr, int nids, char **ids);
int op_put(okd_ctx *c, const char *dir, const char *path, const char *input, const char *key, int create_only,
           const char *attrs);
int op_put_fd(okd_ctx *c, const char *dir, const char *path, int fd, const char *key, int create_only,
              const char *attrs);
int op_patch(okd_ctx *c, const char *dir, const char *path, const char *number, const char *cap,
             const char *scratch_dir, const char *input, const char *if_generation, const char *attrs, long long guard); /* input set: offset write; NULL: resize */
int op_setattrs(okd_ctx *, const char *dir_id, const char *path, const char *kind, const char *attrs,
                const char *guard, const char *size, const char *cap, const char *scratch);
int op_get(okd_ctx *c, const char *dir, const char *path, const char *output);
int op_get_range(okd_ctx *c, const char *dir, const char *path, const char *output, const char *first,
                 const char *last, const char *if_sha, const char *cap);
int op_delete(okd_ctx *c, const char *dir, const char *path);
int op_preflight(okd_ctx *c, const char *dir);
int op_capacity(okd_ctx *c, const char *dir_id, const char *staging, const char *reserve,
                const char *budget, const char *scratch);
int op_check(okd_ctx *c);
int op_repair(okd_ctx *c, const char *dir);
int op_rebalance(okd_ctx *c, const char *dir, const char *old_id, const char *new_id);
int op_cleanup_plan(okd_ctx *c);
int op_cleanup_apply(okd_ctx *c, const char *plan_id);
int op_rebuild(okd_ctx *c, const char *candidate, int nstores, char **paths);
int op_promote(okd_ctx *c, const char *candidate);
int op_list(okd_ctx *c, const char *dir);
/* tree.c: folders, bin, directory rename/trash/restore */
int op_browse(okd_ctx *c, const char *dir, const char *path);
int op_folder_create(okd_ctx *c, const char *dir, const char *path, const char *attrs);
int op_folder_rename(okd_ctx *c, const char *dir, const char *path, const char *new_path);
int op_move_checked(okd_ctx *c, const char *dir, const char *path, const char *new_path, int file_only_free);
int op_move(okd_ctx *c, const char *dir, const char *path, const char *new_path);
int op_rmdir(okd_ctx *c, const char *dir, const char *path);
int op_folder_delete(okd_ctx *c, const char *dir, const char *path);
int op_dir_rename(okd_ctx *c, const char *dir, const char *name);
int op_dir_delete(okd_ctx *c, const char *dir);
int op_dir_forget(okd_ctx *c, const char *dir);
int op_trash_list(okd_ctx *c);
int op_trash_browse(okd_ctx *c, const char *id, const char *path);
int op_trash_restore(okd_ctx *c, const char *id, const char *target);
int op_trash_purge(okd_ctx *c, const char *id);
int op_trash_empty(okd_ctx *c);

/* shared helpers between ops */
int verify_member_fence(okd_ctx *c, okd_dir *d, okd_store *s, okd_err *e);
int verify_member_fence_ex(okd_ctx *c, okd_dir *d, okd_store *s, okd_err *e, const char *allow_tid);
int load_member_stores(okd_ctx *c, char ids[][OKD_ID_HEX + 1], int n, okd_store **out, int lock, int require_all);
int finish_publication(okd_ctx *c, const okd_record *rec, okd_store **targets, int n);
int report_store_failure(okd_ctx *c, const char *other_code, const char *what);
int seal_record(okd_ctx *c, okd_record *draft, okd_record *sealed);
int transition_phase(okd_ctx *c, const char *tid, char phase[24]);
int lookup_dir(okd_ctx *c, const char *dir_id, okd_dir *d);
/* lookup_dir for user-level operations: a directory in the bin is not_found (proven like a read) */
int lookup_live_dir(okd_ctx *c, const char *dir_id, okd_dir *d);
/* One mutation of a directory through the full write protocol (fences on all R members, proof,
 * optional payload, prepare, decision, publication). draft carries op/path/new_path/name/trash;
 * validate (optional) runs after the fences and the write proof, against the proven index.
 * Return 0 to proceed, -1 on failure, or 1 for a verified no-op (sealed_out remains empty). */
typedef int (*okd_validate_fn)(okd_ctx *c, okd_dir *d, okd_record *draft, void *arg);
int mutate_ex(okd_ctx *c, okd_dir *d, okd_record *draft, int infd, const char *key, okd_validate_fn validate,
              void *arg, okd_record *sealed_out);
/* Purge mutation allowing stores absent from disk (path_missing/marker_missing/unregistered):
 * 0 committed on online members, 2 all members missing (caller does catalog-only purge), -1 error. */
int mutate_purge_stores(okd_ctx *c, okd_dir *d, okd_record *tmpl, okd_validate_fn validate, void *arg);
/* 1 all members missing from disk, 0 at least one online (rest missing), -1 non-missing offline error. */
int dir_members_missing_status(okd_ctx *c, const okd_dir *d);
int purge_dir(okd_ctx *c, okd_dir *d, const char *op, const char *id);
/* Publish the catalog-only purges of d as ordinary purge commits on its online members (no-op without
 * receipts or without an online member), then reload d. */
int settle_detached_purges(okd_ctx *c, okd_dir *d);
/* tree helpers over the (proven) index: 1 yes, 0 no, -1 read error (c->err set) */
int tree_is_file(okd_ctx *c, const char *dir_id, const char *path);
int tree_folder_exists(okd_ctx *c, const char *dir_id, const char *path);
int tree_ancestor_file(okd_ctx *c, const char *dir_id, const char *path);
int tree_require_parent(okd_ctx *c, const char *dir_id, const char *path);
int tree_validate_rmdir(okd_ctx *c, const char *dir_id, const char *path);
int tree_validate_move(okd_ctx *c, const char *dir_id, const char *path, const char *new_path, int *is_file);
int logical_within(const char *inner, const char *outer); /* inner == outer or below it */
int load_chain(okd_store *s, const char *dir_id, long long head_gen, const char *head_hash, okd_record **out,
               okd_err *e);
void free_chain(okd_record *chain, long long n);
int rm_rf_at(int dirfd, const char *rel);
int verify_chain(okd_store *s, const char *dir_id, long long head_gen, const char *head_hash,
                 long long *bad_gen, okd_err *e);
int state_blocks_write(okd_ctx *c, okd_dir *d);

/* ---------- proof: index vs verified on-store history (proof.c) ---------- */
/* index row sets covered by the proof digest: entries, idem, retired, folders, bin rows, bin items,
 * directory metadata (name and bin state) */
#define OKD_NSET 7
/* objects a directory must keep: live files plus files held in its bin */
#define OKD_Q_RETAINED                                                                                       \
    "SELECT object, size FROM entries WHERE dir_id=?1 AND deleted=0 UNION SELECT object, size FROM trash " \
    "WHERE dir_id=?1 AND kind='file'"

typedef struct {
    char dir_id[OKD_ID_HEX + 1];
    long long head_gen;
    char head_hash[OKD_SHA_HEX + 1];
    char head_row[OKD_SHA_HEX + 1];   /* digest of (head_gen, head_hash, epoch, replicas) */
    char members[OKD_SHA_HEX + 1];    /* digest of the ordered (pos, store_id) rows */
    long long n[OKD_NSET];            /* row counts per set */
    unsigned long long s[OKD_NSET][4]; /* 256-bit multiset sums of the row digests */
} okd_dirsum;

typedef struct {
    int index_verified;  /* index rows == fold of the hash-verified chain (replay or cached proof) */
    int head_proven;     /* a reachable member holds exactly the head record */
    int nreach;          /* reachable members */
    int uncertain;       /* a reachable store's history could not be listed (head_proven forced to 0) */
    char note[256];      /* why something could not be proven */
    okd_dirsum sum;      /* verified digest (when index_verified) */
} okd_proof;

enum { PROOF_READ = 0, PROOF_WRITE = 1 };

/* 0 ok (p filled; read mode may leave index_verified/head_proven 0 = unprovable), -1 refused:
 * "conflict" (a member holds newer history: catalog behind), "corrupt" (index disagrees with the
 * verified history or is unreadable); write mode also refuses anything unproven. */
int proof_dir(okd_ctx *c, okd_dir *d, int mode, okd_proof *p);
int proof_dir_absent(okd_ctx *c, const char *dir_id);
int proof_dir_inventory(okd_ctx *c);
/* Record a verified PROOF_WRITE sum in the transaction removing the last registration. */
int proof_record_detached_purge(okd_ctx *c, const okd_dirsum *sum);
/* 1 receipt matches sum, 0 absent, -1 mismatch (corrupt) or read error. */
int proof_check_detached_receipt(okd_ctx *c, const char *dir_id, const okd_dirsum *sum);
/* 1 verified detached purge, 0 not detached, -1 evidence unavailable or inconsistent. */
int proof_detached_purge(okd_ctx *c, okd_dir *d);
/* Bin items of a LIVE directory purged in the catalog only, while every member was missing from disk:
 * meta detached_purge/<dir_id>/<trash_id>, one per item, written in the purging transaction. The
 * history on the stores still holds the item until a purge commit is published
 * (settle_detached_purges), which removes the receipt in its own index transaction.
 * OKD_DETACHED_ITEMS selects the receipts of directory ?1 ('0' follows '/'). */
#define OKD_DETACHED_PREFIX "detached_purge/"
#define OKD_DETACHED_DIR "key='" OKD_DETACHED_PREFIX "'||?1"
#define OKD_DETACHED_ITEMS "key>'" OKD_DETACHED_PREFIX "'||?1||'/' AND key<'" OKD_DETACHED_PREFIX "'||?1||'0'"
#define OKD_DETACHED_ANY "(" OKD_DETACHED_DIR " OR (" OKD_DETACHED_ITEMS "))"
/* Repeat the catalog-only purges of db on mem, a replay of the directory's history: the items named by
 * the receipts, or the whole directory when db holds it as purged, mem still holds it in the bin and
 * the receipt detached_purge/<dir_id> matches the rows of db. Every other difference stays visible.
 * Sets *applied (when non-NULL) to the number of detached purges applied to mem.
 * -1 (e set) on a read error, or "corrupt" when a receipt is malformed or does not match. */
int proof_apply_detached(sqlite3 *db, const char *dir_id, sqlite3 *mem, int *applied, okd_err *e);
/* Bin id of d in its verified history on the stores ("" live, OKD_PURGED_DIR purged). */
int proof_detached_bin_id(okd_ctx *c, okd_dir *d, char out[OKD_ID_HEX + 1]);
/* dir-forget receipts (meta forgotten_dir/<dir_id>): a live directory this catalog dropped on
 * purpose because all its stores were missing from disk. Recorded in the forgetting transaction. */
#define OKD_FORGET_PREFIX "forgotten_dir/"
int proof_record_forgotten(okd_ctx *c, const okd_dir *d, const okd_dirsum *sum);
/* 1 a receipt exists, 0 none, -1 unreadable or malformed (c->err set): never "not forgotten". */
int proof_forgotten(okd_ctx *c, const char *dir_id);
/* Every receipt of db in id order: fn(arg, dir_id, raw value, parsed value); fn returns nonzero to
 * stop with -1. 0 all visited, -1 read error or malformed receipt (e set). */
typedef int (*okd_forgotten_fn)(void *arg, const char *dir_id, const char *raw, const jnode *receipt);
int proof_forgotten_each(sqlite3 *db, okd_err *e, okd_forgotten_fn fn, void *arg);
int proof_probe(okd_store *s, const char *rel);
int proof_db_sum(sqlite3 *db, const char *dir_id, okd_dirsum *out, okd_err *e);
int proof_sum_equal(const okd_dirsum *a, const okd_dirsum *b);
int proof_fold(okd_record *chain, long long n, sqlite3 **mem, okd_err *e);
int proof_replay_sum(okd_ctx *c, okd_dir *d, okd_dirsum *out, sqlite3 **keep_mem, char src[OKD_ID_HEX + 1]);
void proof_cache_store(okd_ctx *c, const okd_dirsum *s);
void proof_cache_invalidate(okd_ctx *c, const char *dir_id);
int proof_row_digest(sqlite3 *db, int set, const char *dir_id, const char *key, unsigned long long w[4], int *found,
                     okd_err *e);
int proof_advance(okd_ctx *c, const okd_dirsum *before, const okd_record *r, const unsigned long long *old_entry,
                  const unsigned long long *old_idem);
/* copy one directory's (proven) index rows into a private in-memory index; NULL on any failure */
sqlite3 *proof_snapshot(okd_ctx *c, const char *dir_id);
/* fold r into the snapshot and cache the digest of the result (advisory; consumes snap) */
void proof_advance_snapshot(okd_ctx *c, sqlite3 *snap, const okd_record *r);
long long proof_store_max_gen(okd_store *s, const char *dir_id);
int proof_store_newer(okd_ctx *c, okd_dir *d, okd_store *s, long long *newer);
int proof_db_integrity(sqlite3 *db, char *msg, size_t n);
long long proof_orphan_rows(sqlite3 *db, okd_jw *w, int max);
long long proof_diff(sqlite3 *db, sqlite3 *mem, const char *dir_id, okd_jw *w, int max);
int proof_retired_fence_ok(okd_ctx *c, okd_store *s, const char *dir_id, long long epoch, long long gen,
                           const char *assign_hash);

#endif
