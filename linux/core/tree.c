/* tree.c - folders, the admin bin and directory rename / trash / restore (catalog schema v2).
 *
 * Each mutation (including each directory processed by trash-empty) is ONE commit in the directory's chain, using the full
 * write protocol (mutate_ex: fences on all R members, write proof, prepare, decision, publication).
 * A tree mutation is therefore atomic (a folder rename or delete of any size is a single
 * generation), survives the loss of okdisk.db (rebuild folds the same records), and is refused
 * whenever a plain put would be. The index effect of each record is defined in catalog.c (fold_*).
 *
 * Tree model of one directory:
 *   file F            a live entry at F
 *   explicit folder   a folders row (folder-create, or the parent kept after a removal)
 *   implied folder    any proper prefix of a live entry or of an explicit folder
 * Paths use the logical-path rules of put; a path is never both a file and a folder (checked by the
 * commands; legacy data that already has both is shown as both by browse).
 *
 * The bin: delete moves a file, folder-delete a folder (with live and compatible binned descendants) into the bin of
 * its directory as one item whose id is the txid of the trashing commit; dir-delete moves a whole
 * directory to the bin (its own id is the txid of that commit). Payloads of bin items are retained
 * like live files (OKD_Q_RETAINED: cleanup, repair, rebalance, rebuild and check all use it).
 * trash-restore never overwrites: it refuses (conflict) when the target exists. Permanent purge
 * drops references, not store objects; only maintenance reclaims bytes. The core has no bin ACL.
 */
#include "okd.h"
#include <stdlib.h>
#include <string.h>

/* ---------------- tree queries over the index ---------------- */

static char *cat2(const char *a, const char *b) {
    size_t la = strlen(a), lb = strlen(b);
    char *p = malloc(la + lb + 1);
    memcpy(p, a, la);
    memcpy(p + la, b, lb + 1);
    return p;
}

static int query_exists(okd_ctx *c, const char *sql, const char *dir_id, const char *a2, const char *a3, const char *a4) {
    sqlite3_stmt *st = db_prep(c, sql);
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    if (a2) sqlite3_bind_text(st, 2, a2, -1, SQLITE_TRANSIENT);
    if (a3) sqlite3_bind_text(st, 3, a3, -1, SQLITE_TRANSIENT);
    if (a4) sqlite3_bind_text(st, 4, a4, -1, SQLITE_TRANSIENT);
    int row = db_row(c, st, "tree");
    int yes = row == 1 && sqlite3_column_int(st, 0);
    sqlite3_finalize(st);
    return row < 0 ? -1 : yes;
}

int tree_is_file(okd_ctx *c, const char *dir_id, const char *path) {
    return query_exists(c, "SELECT EXISTS(SELECT 1 FROM entries WHERE dir_id=?1 AND path=?2 AND deleted=0)", dir_id, path,
                        NULL, NULL);
}

int tree_folder_exists(okd_ctx *c, const char *dir_id, const char *path) {
    char *lo = cat2(path, "/"), *hi = cat2(path, "0");
    int rc = query_exists(c,
                          "SELECT EXISTS(SELECT 1 FROM folders WHERE dir_id=?1 AND (path=?2 OR (path>=?3 AND path<?4)))"
                          " OR EXISTS(SELECT 1 FROM entries WHERE dir_id=?1 AND deleted=0 AND path>=?3 AND path<?4)",
                          dir_id, path, lo, hi);
    free(lo);
    free(hi);
    return rc;
}

int tree_ancestor_file(okd_ctx *c, const char *dir_id, const char *path) {
    char *p = strdup(path);
    int rc = 0;
    for (char *s = strchr(p, '/'); s && rc == 0; s = strchr(s + 1, '/')) {
        *s = 0;
        rc = tree_is_file(c, dir_id, p);
        *s = '/';
    }
    free(p);
    return rc;
}

/* a live directory other than except_id uses name: 1, 0, -1 read error */
static int name_taken(okd_ctx *c, const char *name, const char *except_id) {
    return query_exists(c, "SELECT EXISTS(SELECT 1 FROM dirs WHERE name=?2 AND trash_id='' AND dir_id!=?1)", except_id,
                        name, NULL, NULL);
}

/* ---------------- browse ---------------- */

typedef struct {
    char *name;
    char *path;
    int folder, explicit_folder;
    long long size, gen;
    char attrs[OKD_ATTRS_CAP];
    char sha[OKD_SHA_HEX + 1];
} child;

static int cmp_child(const void *a, const void *b) {
    const child *x = a, *y = b;
    if (x->folder != y->folder) return y->folder - x->folder; /* folders first */
    int c = strcmp(x->name, y->name);
    return c ? c : y->explicit_folder - x->explicit_folder;
}

static int emit_children(okd_ctx *c, const char *dir_id, const char *path, const char *trash_id, size_t strip) {
    char *lo = path ? cat2(path, "/") : strdup(""), *hi = path ? cat2(path, "0") : NULL;
    size_t pl = strlen(lo);
    child *v = NULL;
    size_t n = 0, cap = 0;
    int rc = -1, row = 0;
    for (int pass = 0; pass < 2; pass++) {
        const char *sql = trash_id
            ? "SELECT path, size, object, generation, attrs FROM trash WHERE dir_id=?1 AND trash_id=?4"
              " AND kind=?5 AND path>=?2 AND path<?3"
            : pass == 0
            ? (path ? "SELECT path, size, object, generation, attrs FROM entries WHERE dir_id=?1 AND deleted=0 AND path>=?2 AND"
                      " path<?3"
                    : "SELECT path, size, object, generation, attrs FROM entries WHERE dir_id=?1 AND deleted=0")
            : (path ? "SELECT path, 0, '', generation, attrs FROM folders WHERE dir_id=?1 AND path>=?2 AND path<?3"
                    : "SELECT path, 0, '', generation, attrs FROM folders WHERE dir_id=?1");
        sqlite3_stmt *st = db_prep(c, sql);
        if (!st) goto out;
        sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
        if (path) {
            sqlite3_bind_text(st, 2, lo, -1, SQLITE_TRANSIENT);
            sqlite3_bind_text(st, 3, hi, -1, SQLITE_TRANSIENT);
        }
        if (trash_id) {
            sqlite3_bind_text(st, 4, trash_id, -1, SQLITE_STATIC);
            sqlite3_bind_text(st, 5, pass ? "folder" : "file", -1, SQLITE_STATIC);
        }
        while ((row = db_row(c, st, trash_id ? "trash" : pass ? "folders" : "entries")) == 1) {
            const char *p = (const char *)sqlite3_column_text(st, 0);
            const char *rest = p + pl;
            const char *slash = strchr(rest, '/');
            if (n == cap) {
                cap = cap ? cap * 2 : 64;
                v = realloc(v, cap * sizeof *v);
            }
            child *ch = &v[n++];
            memset(ch, 0, sizeof *ch);
            ch->folder = pass == 1 || slash != NULL;
            ch->name = slash ? strndup(rest, (size_t)(slash - rest)) : strdup(rest);
            ch->path = strndup(p, (size_t)(rest - p) + strlen(ch->name));
            ch->explicit_folder = pass && !slash;
            if (!ch->folder) {
                ch->size = sqlite3_column_int64(st, 1);
                snprintf(ch->sha, sizeof ch->sha, "%s", (const char *)sqlite3_column_text(st, 2));
            }
            if (!ch->folder || ch->explicit_folder) {
                ch->gen = sqlite3_column_int64(st, 3);
                snprintf(ch->attrs, sizeof ch->attrs, "%s", sqlite3_column_text(st, 4));
            }
        }
        sqlite3_finalize(st);
        if (row < 0) goto out;
    }
    if (n) qsort(v, n, sizeof *v, cmp_child);
    jw_arr(&c->out, "entries");
    for (size_t i = 0; i < n; i++) {
        if (i && v[i].folder && v[i - 1].folder && !strcmp(v[i].name, v[i - 1].name)) continue; /* one row per folder */
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "name", v[i].name);
        jw_str(&c->out, "path", v[i].path + strip);
        jw_str(&c->out, "kind", v[i].folder ? "folder" : "file");
        if (!v[i].folder) {
            jw_int(&c->out, "size", v[i].size);
            jw_str(&c->out, "sha256", v[i].sha);
        }
        if (v[i].gen) jw_int(&c->out, "generation", v[i].gen);
        attrs_emit(&c->out, v[i].attrs);
        jw_end_obj(&c->out);
    }
    jw_end_arr(&c->out);
    rc = 0;
out:
    for (size_t i = 0; i < n; i++) {
        free(v[i].name);
        free(v[i].path);
    }
    free(v);
    free(lo);
    free(hi);
    return rc;
}

int op_browse(okd_ctx *c, const char *dir_id, const char *path) {
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1;
    if (path && *path == 0) path = NULL; /* "" is the root */
    if (path && !valid_logical_path(path)) return okd_fail(&c->err, "invalid_path", "invalid folder path");
    okd_proof pf;
    if (proof_dir(c, &d, PROOF_READ, &pf)) return -1;
    int unproven = !pf.index_verified || !pf.head_proven;
    if (path) {
        int f = tree_is_file(c, d.id, path);
        if (f < 0) return -1;
        if (f) return okd_fail(&c->err, "invalid_argument", "path is a file, not a folder");
        int e = tree_folder_exists(c, d.id, path);
        if (e < 0) return -1;
        if (!e) {
            if (unproven)
                return okd_fail(&c->err, "replica_unavailable", "cannot prove the folder is absent: %s",
                                pf.note[0] ? pf.note : "no reachable member holds the catalog head");
            return okd_fail(&c->err, "not_found", "folder not found");
        }
    }
    jw_str(&c->out, "id", d.id);
    jw_str(&c->out, "name", d.name);
    jw_str(&c->out, "path", path ? path : "");
    jw_int(&c->out, "generation", d.head_gen);
    jw_bool(&c->out, "latest_unknown", unproven || !strcmp(d.state, "partial") || !strcmp(d.state, "unavailable"));
    jw_bool(&c->out, "index_verified", pf.index_verified);
    jw_bool(&c->out, "head_proven", pf.head_proven);
    if (unproven)
        ctx_warn(c, "currency_unproven", "listed from an index that could not be proven current: %s",
                 pf.note[0] ? pf.note : "no reachable member holds the catalog head");
    return emit_children(c, d.id, path, NULL, 0);
}

/* ---------------- folders ---------------- */

static int validate_folder_create(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    int f = tree_is_file(c, d->id, t->path);
    if (f < 0) return -1;
    if (f) return okd_fail(&c->err, "exists", "a file exists at that path");
    int e = tree_folder_exists(c, d->id, t->path);
    if (e < 0) return -1;
    if (e) return okd_fail(&c->err, "exists", "folder already exists");
    int a = tree_ancestor_file(c, d->id, t->path);
    if (a < 0) return -1;
    if (a) return okd_fail(&c->err, "conflict", "a parent folder of that path is a file");
    return attrs_resolve(&c->err, t->attrs, NULL, arg, 0);
}

/* the source must be a folder (explicit or implied) */
static int require_folder(okd_ctx *c, okd_dir *d, const char *path) {
    int e = tree_folder_exists(c, d->id, path);
    if (e < 0) return -1;
    if (e) return 0;
    int f = tree_is_file(c, d->id, path);
    if (f < 0) return -1;
    if (f) return okd_fail(&c->err, "invalid_argument", "path is a file, not a folder");
    return okd_fail(&c->err, "not_found", "folder not found");
}

/* nothing (file, folder) may exist at a target, and no parent of it may be a file */
static int require_free(okd_ctx *c, okd_dir *d, const char *path) {
    int f = tree_is_file(c, d->id, path);
    if (f < 0) return -1;
    int e = f ? 0 : tree_folder_exists(c, d->id, path);
    if (e < 0) return -1;
    if (f || e) return okd_fail(&c->err, "conflict", "the target %s already exists (never overwritten)", path);
    int a = tree_ancestor_file(c, d->id, path);
    if (a < 0) return -1;
    if (a) return okd_fail(&c->err, "conflict", "a parent folder of the target is a file");
    return 0;
}

/* Proper descendants, optionally restricted to paths too long to move. */
static int tree_has_children(okd_ctx *c, const char *dir_id, const char *path, int max_bytes) {
    char lo[OKD_MAX_PATH + 2], hi[OKD_MAX_PATH + 2];
    snprintf(lo, sizeof lo, "%s/", path);
    snprintf(hi, sizeof hi, "%s0", path);
    const char *sql =
        "SELECT EXISTS(SELECT 1 FROM folders WHERE dir_id=?1 AND path>=?2 AND path<?3"
        " AND length(CAST(path AS BLOB))>?4) OR EXISTS(SELECT 1 FROM entries WHERE dir_id=?1 AND deleted=0"
        " AND path>=?2 AND path<?3 AND length(CAST(path AS BLOB))>?4)";
    sqlite3_stmt *st = db_prep(c, sql);
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_STATIC);
    sqlite3_bind_text(st, 2, lo, -1, SQLITE_STATIC);
    sqlite3_bind_text(st, 3, hi, -1, SQLITE_STATIC);
    sqlite3_bind_int(st, 4, max_bytes);
    int row = db_row(c, st, "move subtree");
    int found = row == 1 && sqlite3_column_int(st, 0);
    sqlite3_finalize(st);
    return row < 0 ? -1 : found;
}

int tree_validate_rmdir(okd_ctx *c, const char *dir_id, const char *path) {
    int ancestor = tree_ancestor_file(c, dir_id, path);
    if (ancestor < 0) return -1;
    if (ancestor) return okd_fail(&c->err, "not_directory", "a parent of the rmdir path is a file");
    int file = tree_is_file(c, dir_id, path);
    if (file < 0) return -1;
    if (file) return okd_fail(&c->err, "not_directory", "rmdir path is a file");
    int folder = tree_folder_exists(c, dir_id, path);
    if (folder < 0) return -1;
    if (!folder) return okd_fail(&c->err, "not_found", "folder not found");
    int nonempty = tree_has_children(c, dir_id, path, 0);
    if (nonempty < 0) return -1;
    if (nonempty) return okd_fail(&c->err, "not_empty", "folder is not empty");
    return 0;
}

static int validate_rmdir(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    return tree_validate_rmdir(c, d->id, t->path);
}

/* Filesystem-style creation and moves cannot silently recreate a removed parent. */
int tree_require_parent(okd_ctx *c, const char *dir_id, const char *path) {
    int a = tree_ancestor_file(c, dir_id, path);
    if (a < 0) return -1;
    if (a) return okd_fail(&c->err, "not_directory", "a parent of the path is a file");
    const char *slash = strrchr(path, '/');
    if (slash) {
        char parent[OKD_MAX_PATH + 1];
        size_t n = (size_t)(slash - path);
        memcpy(parent, path, n);
        parent[n] = 0;
        int exists = tree_folder_exists(c, dir_id, parent);
        if (exists < 0) return -1;
        if (!exists) return okd_fail(&c->err, "not_found", "parent folder does not exist");
    }
    return 0;
}

/* Shared by the writer and replay. Distinguish absence from unreadable index rows. */
int tree_validate_move(okd_ctx *c, const char *dir_id, const char *path, const char *new_path, int *is_file) {
    int a = tree_ancestor_file(c, dir_id, path);
    if (a < 0) return -1;
    if (a) return okd_fail(&c->err, "not_directory", "a source ancestor is a file");
    int file = tree_is_file(c, dir_id, path);
    if (file < 0) return -1;
    int folder = tree_folder_exists(c, dir_id, path);
    if (folder < 0) return -1;
    if (file && folder) return okd_fail(&c->err, "conflict", "move source is both a file and a folder");
    if (!file && !folder) return okd_fail(&c->err, "not_found", "move source does not exist");
    *is_file = file;
    if (!strcmp(path, new_path)) return 1;
    if (folder && logical_within(new_path, path))
        return okd_fail(&c->err, "invalid_argument", "a folder cannot be moved into its own subtree");
    if (tree_require_parent(c, dir_id, new_path)) return -1;
    int dest_file = tree_is_file(c, dir_id, new_path);
    if (dest_file < 0) return -1;
    int dest_folder = tree_folder_exists(c, dir_id, new_path);
    if (dest_folder < 0) return -1;
    if (dest_file && dest_folder) return okd_fail(&c->err, "conflict", "move destination is both a file and a folder");
    if (file && dest_folder) return okd_fail(&c->err, "is_directory", "a file cannot replace a folder");
    if (folder && dest_file) return okd_fail(&c->err, "not_directory", "a folder cannot replace a file");
    if (dest_folder) {
        int nonempty = tree_has_children(c, dir_id, new_path, 0);
        if (nonempty < 0) return -1;
        if (nonempty) return okd_fail(&c->err, "not_empty", "move destination folder is not empty");
    }
    if (folder) {
        int max_bytes = OKD_MAX_PATH + (int)strlen(path) - (int)strlen(new_path);
        int too_long = tree_has_children(c, dir_id, path, max_bytes);
        if (too_long < 0) return -1;
        if (too_long) return okd_fail(&c->err, "invalid_path", "a moved descendant would exceed the path limit");
    }
    return 0;
}

static int validate_move(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    return tree_validate_move(c, d->id, t->path, t->new_path, arg);
}

/* Direct file rename must never replace a concurrently created destination.
 * Check this inside mutate_ex, after reconciliation, not just in the server. */
static int validate_file_move_free(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    int rc = validate_move(c, d, t, arg);
    if (rc < 0) return rc;
    if (!*(int *)arg) return okd_fail(&c->err, "is_directory", "source must be a file");
    return require_free(c, d, t->new_path);
}

int op_move(okd_ctx *c, const char *dir_id, const char *path, const char *new_path) {
    return op_move_checked(c, dir_id, path, new_path, 0);
}

int op_move_checked(okd_ctx *c, const char *dir_id, const char *path, const char *new_path, int file_only_free) {
    if (!valid_logical_path(path) || !valid_logical_path(new_path))
        return okd_fail(&c->err, "invalid_path", "invalid move path");
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d) || state_blocks_write(c, &d)) return -1;
    okd_record t = {.op = "move", .path = (char *)path, .new_path = (char *)new_path}, rec;
    int is_file;
    if (mutate_ex(c, &d, &t, -1, NULL, file_only_free ? validate_file_move_free : validate_move,
                  &is_file, &rec)) return -1;
    if (!rec.gen) {
        jw_str(&c->out, "id", d.id);
        jw_int(&c->out, "generation", d.head_gen);
    }
    jw_str(&c->out, "path", path);
    jw_str(&c->out, "new_path", new_path);
    jw_str(&c->out, "kind", is_file ? "file" : "folder");
    record_free(&rec);
    return 0;
}

static int validate_folder_rename(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    if (require_folder(c, d, t->path)) return -1;
    return require_free(c, d, t->new_path);
}

static int validate_folder_delete(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    return require_folder(c, d, t->path);
}

static int tree_mutation(okd_ctx *c, const char *dir_id, const char *op, const char *path, const char *new_path,
                         okd_validate_fn v, void *arg) {
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1;
    if (!valid_logical_path(path) || (new_path && !valid_logical_path(new_path)))
        return okd_fail(&c->err, "invalid_path", "invalid folder path");
    if (new_path && (logical_within(new_path, path) || logical_within(path, new_path)))
        return okd_fail(&c->err, "invalid_argument", "a folder cannot be moved into itself or onto its own parent chain");
    if (state_blocks_write(c, &d)) return -1;
    okd_record t, rec;
    memset(&t, 0, sizeof t);
    snprintf(t.op, sizeof t.op, "%s", op);
    t.path = (char *)path;
    t.new_path = (char *)new_path;
    if (mutate_ex(c, &d, &t, -1, NULL, v, arg, &rec)) return -1;
    jw_str(&c->out, "path", path);
    if (new_path) jw_str(&c->out, "new_path", new_path);
    if (!strcmp(op, "trash_subtree") || !strcmp(op, "rmdir_grouped")) jw_str(&c->out, "trash_id", rec.txid);
    record_free(&rec);
    return 0;
}

int op_folder_create(okd_ctx *c, const char *dir_id, const char *path, const char *attrs) {
    return tree_mutation(c, dir_id, "folder_create", path, NULL, validate_folder_create, (void *)attrs);
}

int op_folder_rename(okd_ctx *c, const char *dir_id, const char *path, const char *new_path) {
    return tree_mutation(c, dir_id, "folder_rename", path, new_path, validate_folder_rename, NULL);
}

int op_rmdir(okd_ctx *c, const char *dir_id, const char *path) {
    return tree_mutation(c, dir_id, "rmdir_grouped", path, NULL, validate_rmdir, NULL);
}

int op_folder_delete(okd_ctx *c, const char *dir_id, const char *path) {
    return tree_mutation(c, dir_id, "trash_subtree", path, NULL, validate_folder_delete, NULL);
}

/* ---------------- directories ---------------- */

/* Refresh the advisory catalog hint (catalog/<dir_id>.json) after a rename/restore, so a rebuild
 * that finds no history for the directory still reports its current name. Best effort. */
static void refresh_hint(okd_ctx *c, okd_dir *d, const char *name) {
    okd_jw w;
    jw_init(&w);
    jw_obj(&w, NULL);
    jw_str(&w, "format", "okdisk-dirhint-v1");
    jw_str(&w, "catalog_id", c->catalog_id);
    jw_str(&w, "dir_id", d->id);
    jw_str(&w, "name", name);
    jw_int(&w, "replicas", d->replicas);
    jw_arr(&w, "stores");
    for (int i = 0; i < d->nmembers; i++) jw_str(&w, NULL, d->members[i]);
    jw_end_arr(&w);
    jw_end_obj(&w);
    buf_put(&w.b, "\n", 1);
    char rel[128];
    snprintf(rel, sizeof rel, "catalog/%s.json", d->id);
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (!s->path || (s->fd < 0 && store_open(s, c->catalog_id, 1) != 0) || !s->online) continue;
        okd_err e = {{0}, {0}};
        if (store_replace(s, rel, w.b.p, w.b.len, &e) < 0)
            ctx_warn(c, "hint_write_failed", "store %s: %s", s->id, e.msg);
    }
    jw_free(&w);
}

static int validate_dir_name(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    if (!strcmp(t->op, "dir_restore")) {
        /* re-read under the proof: the directory must still be in the bin under this id */
        okd_dir now;
        int lr = dir_load(c, d->id, &now);
        if (lr < 0) return -1;
        if (lr == 0 || strcmp(now.trash_id, t->trash)) return okd_fail(&c->err, "not_found", "bin item not found");
    }
    int taken = name_taken(c, t->name, d->id);
    if (taken < 0) return -1;
    if (taken)
        return okd_fail(&c->err, !strcmp(t->op, "dir_rename") ? "exists" : "conflict",
                        "a directory named %s already exists (never overwritten)", t->name);
    return 0;
}

int op_dir_rename(okd_ctx *c, const char *dir_id, const char *name) {
    if (!valid_name(name)) return okd_fail(&c->err, "invalid_argument", "invalid directory name");
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1;
    if (strcmp(c->kind, "authoritative")) return okd_fail(&c->err, "read_only", "catalog is not authoritative");
    if (!strcmp(d.name, name)) {
        /* already called that: nothing to record (a retry after success is not an error) */
        jw_str(&c->out, "id", d.id);
        jw_str(&c->out, "name", d.name);
        jw_int(&c->out, "generation", d.head_gen);
        jw_bool(&c->out, "unchanged", 1);
        return 0;
    }
    int taken = name_taken(c, name, d.id);
    if (taken < 0) return -1;
    if (taken) return okd_fail(&c->err, "exists", "a directory named that already exists");
    if (state_blocks_write(c, &d)) return -1;
    okd_record t, rec;
    memset(&t, 0, sizeof t);
    strcpy(t.op, "dir_rename");
    t.name = (char *)name;
    if (mutate_ex(c, &d, &t, -1, NULL, validate_dir_name, NULL, &rec)) return -1;
    record_free(&rec);
    jw_str(&c->out, "name", name);
    jw_str(&c->out, "old_name", d.name);
    refresh_hint(c, &d, name);
    return 0;
}

int op_dir_delete(okd_ctx *c, const char *dir_id) {
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1;
    if (state_blocks_write(c, &d)) return -1;
    okd_record t, rec;
    memset(&t, 0, sizeof t);
    strcpy(t.op, "dir_trash");
    if (mutate_ex(c, &d, &t, -1, NULL, NULL, NULL, &rec)) return -1;
    jw_str(&c->out, "name", d.name);
    jw_str(&c->out, "trash_id", rec.txid);
    record_free(&rec);
    return 0;
}

/* ---------------- dir-forget ----------------
 *
 * Drops a LIVE directory whose assigned stores are all missing from disk. dir-delete cannot do
 * that (it is a commit, so it needs every member online) and unregister refuses a store that still
 * holds a live directory, so without this a lost disk could never be removed from the catalog.
 *
 * The condition is the one under which purge_dir() purges a binned directory in the catalog only:
 * every member fails the identity check with path_missing or marker_missing. The core cannot tell
 * a disk that is unplugged for a while from one that is gone for good; it relies on the operator's
 * decision, writes nothing to any store, and never merges the directory back by itself: history
 * that reappears later is an unknown directory (check), and promote refuses a candidate holding it.
 *
 * Refused, with nothing written, whenever something of the directory is or might be reachable:
 *   - a member is online, or unavailable for any other reason (wrong, foreign or unreadable
 *     marker, replaced root, unreadable path);
 *   - another registered store holds dirs/<id> (a retired or staged copy), cannot be probed, or is
 *     unavailable for a reason other than missing from disk;
 *   - the directory is in doubt, frozen, partial, in conflict or needs repair, or the catalog is
 *     not authoritative (state_blocks_write, like every other mutation);
 *   - the index is known to disagree with the recorded proof of the history (proof_dir).
 *
 * One catalog transaction removes every index row of the directory and records the receipt
 * (proof_record_forgotten). A failure or a crash before its commit leaves the catalog as it was. */
int op_dir_forget(okd_ctx *c, const char *dir_id) {
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1; /* already forgotten: not_found, from the receipt */
    if (state_blocks_write(c, &d)) return -1;
    if (d.nmembers < 1 || d.nmembers != d.replicas)
        return okd_fail(&c->err, "conflict", "assignment has %d stores but R=%lld", d.nmembers, d.replicas);
    sqlite3_stmt *q = db_prep(c, "SELECT EXISTS(SELECT 1 FROM transitions WHERE dir_id=?1 AND phase NOT IN ('done','aborted'))");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, d.id, -1, SQLITE_STATIC);
    int row = db_row(c, q, "transitions");
    int moving = row == 1 && sqlite3_column_int(q, 0);
    sqlite3_finalize(q);
    if (row < 0) return -1;
    if (row != 1) return okd_fail(&c->err, "corrupt", "catalog database read (transitions): no result row");
    if (moving) return okd_fail(&c->err, "frozen", "directory has an unfinished rebalance");

    /* 1. every assigned store must be missing from disk */
    for (int i = 0; i < d.nmembers; i++) {
        okd_store *s = ctx_store(c, d.members[i]);
        if (!s)
            return okd_fail(&c->err, "corrupt", "assigned store %s of live directory %s is not registered", d.members[i], d.id);
        if (!s->path)
            return okd_fail(&c->err, "replica_unavailable", "assigned store %s has no known path", s->id);
        if ((s->fd >= 0 && s->online) || store_open(s, c->catalog_id, 1) == 0) {
            jw_str(&c->out, "store", s->id);
            return okd_fail(&c->err, "refused", "assigned store %s is online: directory %s is not lost (remove it with "
                            "dir-delete and trash-purge)", s->id, d.id);
        }
        if (!store_reason_missing(s->reason))
            return okd_fail(&c->err, "replica_unavailable", "assigned store %s is unavailable (%s)", s->id, s->reason);
    }
    /* 2. no other registered store holds, or might hold, history of the directory. A store that is
     * itself missing from disk cannot be asked (as in the bin inventory): if it returns with a
     * copy, that copy is reported as an unknown directory. */
    char rel[128];
    snprintf(rel, sizeof rel, "dirs/%s", d.id);
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        int member = 0;
        for (int m = 0; m < d.nmembers; m++)
            if (!strcmp(d.members[m], s->id)) member = 1;
        if (member) continue;
        if (!s->path)
            return okd_fail(&c->err, "replica_unavailable", "store %s has no known path: cannot verify that it holds no "
                            "history of directory %s", s->id, d.id);
        if (!(s->fd >= 0 && s->online) && store_open(s, c->catalog_id, 1) != 0) {
            if (!store_reason_missing(s->reason))
                return okd_fail(&c->err, "replica_unavailable", "store %s is unavailable (%s): cannot verify that it holds "
                                "no history of directory %s", s->id, s->reason, d.id);
            ctx_warn(c, "store_missing", "store %s is not on disk (%s); not checked for history of directory %s", s->id,
                     s->reason, d.id);
            continue;
        }
        int pr = proof_probe(s, rel);
        if (pr < 0)
            return okd_fail(&c->err, "replica_unavailable", "store %s: cannot tell whether it holds directory %s", s->id, d.id);
        if (pr) {
            jw_str(&c->out, "store", s->id);
            return okd_fail(&c->err, "refused", "store %s holds history of directory %s (a retired or staged copy): the "
                            "directory is not lost", s->id, d.id);
        }
    }
    /* 3. the index must not be known to disagree with its history (cached proof), as for the
     * catalog-only purge */
    okd_proof pf;
    if (proof_dir(c, &d, PROOF_READ, &pf)) return -1;
    if (pf.uncertain)
        return okd_fail(&c->err, "replica_unavailable", "cannot verify directory %s: %s", d.id,
                        pf.note[0] ? pf.note : "store listing failed");

    /* 4. the receipt and the removal of every row, atomically */
    okd_dirsum sum;
    if (db_begin(c)) return -1;
    if (proof_db_sum(c->db, d.id, &sum, &c->err) || proof_record_forgotten(c, &d, &sum)) goto rollback;
    static const char *const DSQL[] = {
        "DELETE FROM entries WHERE dir_id=?1",     "DELETE FROM folders WHERE dir_id=?1",
        "DELETE FROM idem WHERE dir_id=?1",        "DELETE FROM trash_items WHERE dir_id=?1",
        "DELETE FROM trash WHERE dir_id=?1",       "DELETE FROM retired WHERE dir_id=?1",
        "DELETE FROM transitions WHERE dir_id=?1", "DELETE FROM rebuild_report WHERE dir_id=?1",
        "DELETE FROM members WHERE dir_id=?1",     "DELETE FROM meta WHERE " OKD_DETACHED_ITEMS,
    };
    int sr;
    for (size_t i = 0; i < sizeof DSQL / sizeof DSQL[0]; i++) {
        q = db_prep(c, DSQL[i]);
        if (!q) goto rollback;
        sqlite3_bind_text(q, 1, d.id, -1, SQLITE_STATIC);
        sr = sqlite3_step(q);
        sqlite3_finalize(q);
        if (sr != SQLITE_DONE) return db_step_failed(c, sr, "forget directory rows");
    }
    /* the directory row last, and only the row that was checked: live, same head, nothing pending */
    q = db_prep(c, "DELETE FROM dirs WHERE dir_id=?1 AND trash_id='' AND state='ok' AND head_gen=?2 AND head_hash=?3"
                   " AND NOT EXISTS(SELECT 1 FROM pending WHERE dir_id=?1)");
    if (!q) goto rollback;
    sqlite3_bind_text(q, 1, d.id, -1, SQLITE_STATIC);
    sqlite3_bind_int64(q, 2, d.head_gen);
    sqlite3_bind_text(q, 3, d.head_hash, -1, SQLITE_STATIC);
    sr = sqlite3_step(q);
    sqlite3_finalize(q);
    if (sr != SQLITE_DONE) return db_step_failed(c, sr, "forget directory");
    if (sqlite3_changes(c->db) != 1) {
        okd_fail(&c->err, "conflict", "directory %s changed while it was being forgotten", d.id);
        goto rollback;
    }
    /* like unregister: no plan taken with this directory in the catalog may be applied */
    if (db_exec(c, "DELETE FROM cleanup_plans WHERE state='planned'")) goto rollback;
    okd_crashpoint("forget_before_commit");
    if (db_commit(c)) goto rollback;
    okd_crashpoint("forget_after_commit");
    proof_cache_invalidate(c, d.id);
    ctx_warn(c, "store_missing", "forgot directory %s in the catalog only (all assigned stores are missing from disk)", d.id);
    jw_str(&c->out, "id", d.id);
    jw_str(&c->out, "name", d.name);
    jw_int(&c->out, "replicas", d.replicas);
    jw_int(&c->out, "generation", d.head_gen);
    jw_arr(&c->out, "stores");
    for (int i = 0; i < d.nmembers; i++) jw_str(&c->out, NULL, d.members[i]);
    jw_end_arr(&c->out);
    return 0;
rollback:
    db_rollback(c);
    return -1;
}

/* ---------------- the bin ---------------- */

/* files and bytes of a query (COUNT, SUM); -1 when it cannot be read (never a silent 0) */
static int emit_counts(okd_ctx *c, const char *sql, const char *dir_id, const char *trash_id) {
    sqlite3_stmt *st = db_prep(c, sql);
    if (!st) return -1;
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    if (trash_id) sqlite3_bind_text(st, 2, trash_id, -1, SQLITE_TRANSIENT);
    int row = db_row(c, st, "counts");
    if (row == 1) {
        jw_int(&c->out, "files", sqlite3_column_int64(st, 0));
        jw_int(&c->out, "size", sqlite3_column_int64(st, 1));
    } else if (row == 0) {
        okd_fail(&c->err, "corrupt", "catalog database read (counts): no result row");
    }
    sqlite3_finalize(st);
    return row == 1 ? 0 : -1;
}

int op_trash_list(okd_ctx *c) {
    sqlite3_stmt *st = db_prep(c, "SELECT dir_id FROM dirs ORDER BY name, dir_id");
    if (!st) return -1;
    char (*ids)[OKD_ID_HEX + 1] = NULL;
    size_t n = 0, cap = 0;
    int row;
    while ((row = db_row(c, st, "dirs")) == 1) {
        if (n == cap) {
            cap = cap ? cap * 2 : 16;
            ids = realloc(ids, cap * sizeof *ids);
        }
        snprintf(ids[n++], OKD_ID_HEX + 1, "%s", (const char *)sqlite3_column_text(st, 0));
    }
    sqlite3_finalize(st);
    int rc = -1;
    if (row < 0) goto out;
    jw_arr(&c->out, "items");
    for (size_t k = 0; k < n; k++) {
        okd_dir d;
        int lr = dir_load(c, ids[k], &d);
        if (lr < 0) goto out; /* a read error never hides bin items */
        if (lr == 0 || !strcmp(d.trash_id, OKD_PURGED_DIR)) continue;
        int has_items = 0;
        if (!d.trash_id[0]) {
            has_items = query_exists(c, "SELECT EXISTS(SELECT 1 FROM trash_items WHERE dir_id=?1)", d.id, NULL, NULL, NULL);
            if (has_items < 0) goto out;
            if (!has_items) continue;
        }
        /* answered from the index only where it agrees with the verified history */
        okd_proof pf;
        int unknown = 1;
        if (d.head_gen >= 1) {
            if (proof_dir(c, &d, PROOF_READ, &pf)) goto out;
            unknown = !pf.index_verified || !pf.head_proven;
        }
        if (d.trash_id[0]) {
            jw_obj(&c->out, NULL);
            jw_str(&c->out, "id", d.trash_id);
            jw_str(&c->out, "dir", d.id);
            jw_str(&c->out, "dir_name", d.name);
            jw_str(&c->out, "path", "");
            jw_str(&c->out, "kind", "dir");
            jw_int(&c->out, "deleted_generation", d.trashed_gen);
            jw_int(&c->out, "deleted_at", d.trashed_at);
            if (emit_counts(c, "SELECT COUNT(*), COALESCE(SUM(size),0) FROM entries WHERE dir_id=?1 AND deleted=0", d.id,
                            NULL))
                goto out;
            jw_bool(&c->out, "latest_unknown", unknown);
            jw_end_obj(&c->out);
            continue; /* items inside a directory in the bin come back with it */
        }
        st = db_prep(c, "SELECT trash_id, kind, path, generation, time FROM trash_items WHERE dir_id=?"
                        " ORDER BY generation DESC");
        if (!st) goto out;
        sqlite3_bind_text(st, 1, d.id, -1, SQLITE_TRANSIENT);
        typedef struct {
            char id[OKD_ID_HEX + 1], kind[8];
            char *path;
            long long gen, time;
        } item;
        item *it = NULL;
        size_t ni = 0, ci = 0;
        while ((row = db_row(c, st, "trash_items")) == 1) {
            if (ni == ci) {
                ci = ci ? ci * 2 : 16;
                it = realloc(it, ci * sizeof *it);
            }
            item *x = &it[ni++];
            snprintf(x->id, sizeof x->id, "%s", (const char *)sqlite3_column_text(st, 0));
            snprintf(x->kind, sizeof x->kind, "%s", (const char *)sqlite3_column_text(st, 1));
            x->path = strdup((const char *)sqlite3_column_text(st, 2));
            x->gen = sqlite3_column_int64(st, 3);
            x->time = sqlite3_column_int64(st, 4);
        }
        sqlite3_finalize(st);
        for (size_t i = 0; i < ni && row >= 0; i++) {
            jw_obj(&c->out, NULL);
            jw_str(&c->out, "id", it[i].id);
            jw_str(&c->out, "dir", d.id);
            jw_str(&c->out, "dir_name", d.name);
            jw_str(&c->out, "path", it[i].path);
            jw_str(&c->out, "kind", it[i].kind);
            jw_int(&c->out, "deleted_generation", it[i].gen);
            jw_int(&c->out, "deleted_at", it[i].time);
            if (emit_counts(c, "SELECT COUNT(*), COALESCE(SUM(size),0) FROM trash WHERE dir_id=?1 AND trash_id=?2 AND"
                               " kind='file'",
                            d.id, it[i].id))
                row = -1;
            jw_bool(&c->out, "latest_unknown", unknown);
            jw_end_obj(&c->out);
        }
        for (size_t i = 0; i < ni; i++) free(it[i].path);
        free(it);
        if (row < 0) goto out;
    }
    jw_end_arr(&c->out);
    rc = 0;
out:
    free(ids);
    return rc;
}

static const char *BIN_ITEM = "SELECT i.dir_id, i.kind, i.path, i.generation, i.time FROM trash_items i JOIN dirs d USING(dir_id)"
                              " WHERE i.trash_id=?1 AND d.trash_id=''"
                              " UNION ALL SELECT dir_id, 'dir', '', trashed_gen, trashed_at FROM dirs WHERE trash_id=?1";

/* PATH is relative to the selected bin item, never a live or global bin path. */
int op_trash_browse(okd_ctx *c, const char *id, const char *path) {
    if (!is_hex_id(id, OKD_ID_HEX)) return okd_fail(&c->err, "invalid_argument", "bin item id must be 32 hex chars");
    if (!path) path = "";
    if (*path && !valid_logical_path(path)) return okd_fail(&c->err, "invalid_path", "invalid folder path");
    sqlite3_stmt *st = db_prep(c, BIN_ITEM);
    if (!st) return -1;
    sqlite3_bind_text(st, 1, id, -1, SQLITE_STATIC);
    int row = db_row(c, st, "bin item");
    char did[OKD_ID_HEX + 1], kind[8], root[OKD_MAX_PATH + 1];
    long long gen = 0, time = 0;
    if (row == 1) {
        snprintf(did, sizeof did, "%s", sqlite3_column_text(st, 0));
        snprintf(kind, sizeof kind, "%s", sqlite3_column_text(st, 1));
        snprintf(root, sizeof root, "%s", sqlite3_column_text(st, 2));
        gen = sqlite3_column_int64(st, 3);
        time = sqlite3_column_int64(st, 4);
    }
    sqlite3_finalize(st);
    if (row < 0) return -1;
    if (!row) return okd_fail(&c->err, "not_found", "bin item not found");
    if (!strcmp(kind, "file")) return okd_fail(&c->err, "invalid_argument", "bin item is a file, not a folder");

    okd_dir d;
    okd_proof pf;
    if (lookup_dir(c, did, &d) || proof_dir(c, &d, PROOF_READ, &pf)) return -1;
    if (!pf.index_verified || !pf.head_proven)
        return okd_fail(&c->err, "replica_unavailable", "cannot verify the bin contents: %s",
                        pf.note[0] ? pf.note : "no reachable member holds the catalog head");
    char full[OKD_MAX_PATH + 1];
    if (snprintf(full, sizeof full, "%s%s%s", root, *root && *path ? "/" : "", path) >= (int)sizeof full)
        return okd_fail(&c->err, "invalid_path", "folder path exceeds the path limit");
    if (*path) {
        int present;
        if (*root) {
            char *lo = cat2(full, "/");
            present = query_exists(c, "SELECT EXISTS(SELECT 1 FROM trash WHERE dir_id=?1 AND trash_id=?2"
                                      " AND ((kind='folder' AND path=?3) OR (path>=?4 AND path<?3||'0')))",
                                   did, id, full, lo);
            free(lo);
        } else {
            present = tree_folder_exists(c, did, full);
        }
        if (present < 0) return -1;
        if (!present) return okd_fail(&c->err, "not_found", "folder not found in this bin item");
    }
    jw_str(&c->out, "id", id);
    jw_str(&c->out, "dir", did);
    jw_str(&c->out, "dir_name", d.name);
    jw_str(&c->out, "kind", kind);
    jw_str(&c->out, "original_path", root);
    jw_int(&c->out, "deleted_generation", gen);
    jw_int(&c->out, "deleted_at", time);
    jw_str(&c->out, "path", path);
    return emit_children(c, did, *full ? full : NULL, *root ? id : NULL, *root ? strlen(root) + 1 : 0);
}

static int validate_restore(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    /* re-read under the proof: the item must still be in this directory's bin */
    int still = query_exists(c, "SELECT EXISTS(SELECT 1 FROM trash_items WHERE dir_id=?1 AND trash_id=?2)", d->id,
                             t->trash, NULL, NULL);
    if (still < 0) return -1;
    if (!still) return okd_fail(&c->err, "not_found", "bin item not found");
    return require_free(c, d, t->path);
}

int op_trash_restore(okd_ctx *c, const char *id, const char *target) {
    if (!is_hex_id(id, OKD_ID_HEX)) return okd_fail(&c->err, "invalid_argument", "bin item id must be 32 hex chars");
    if (target && !*target) target = NULL;
    sqlite3_stmt *st = db_prep(c, "SELECT dir_id, kind, path FROM trash_items WHERE trash_id=?");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, id, -1, SQLITE_TRANSIENT);
    int row = db_row(c, st, "trash_items");
    char did[OKD_ID_HEX + 1] = "", kind[8] = "", root[OKD_MAX_PATH + 1] = "";
    if (row == 1) {
        snprintf(did, sizeof did, "%s", (const char *)sqlite3_column_text(st, 0));
        snprintf(kind, sizeof kind, "%s", (const char *)sqlite3_column_text(st, 1));
        snprintf(root, sizeof root, "%s", (const char *)sqlite3_column_text(st, 2));
    }
    sqlite3_finalize(st);
    if (row < 0) return -1;
    okd_dir d;
    okd_record t, rec;
    memset(&t, 0, sizeof t);
    memcpy(t.trash, id, OKD_ID_HEX + 1);
    if (row == 1) {
        /* a file or folder back into its directory */
        if (lookup_dir(c, did, &d)) return -1;
        if (d.trash_id[0])
            return okd_fail(&c->err, "refused", "its directory is in the bin: restore the directory (%s) first", d.trash_id);
        const char *dst = target ? target : root;
        if (!valid_logical_path(dst)) return okd_fail(&c->err, "invalid_path", "invalid restore path");
        if (state_blocks_write(c, &d)) return -1;
        strcpy(t.op, "restore");
        t.path = (char *)dst;
        if (mutate_ex(c, &d, &t, -1, NULL, validate_restore, NULL, &rec)) return -1;
        record_free(&rec);
        jw_str(&c->out, "trash_id", id);
        jw_str(&c->out, "kind", kind);
        jw_str(&c->out, "path", dst);
        jw_str(&c->out, "original_path", root);
        return 0;
    }
    /* a whole directory */
    st = db_prep(c, "SELECT dir_id FROM dirs WHERE trash_id=?");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, id, -1, SQLITE_TRANSIENT);
    row = db_row(c, st, "dirs");
    if (row == 1) snprintf(did, sizeof did, "%s", (const char *)sqlite3_column_text(st, 0));
    sqlite3_finalize(st);
    if (row < 0) return -1;
    if (row == 0) return okd_fail(&c->err, "not_found", "bin item not found");
    if (lookup_dir(c, did, &d)) return -1;
    const char *name = target ? target : d.name;
    if (!valid_name(name)) return okd_fail(&c->err, "invalid_argument", "invalid directory name");
    if (state_blocks_write(c, &d)) return -1;
    strcpy(t.op, "dir_restore");
    t.name = (char *)name;
    if (mutate_ex(c, &d, &t, -1, NULL, validate_dir_name, NULL, &rec)) return -1;
    record_free(&rec);
    jw_str(&c->out, "trash_id", id);
    jw_str(&c->out, "kind", "dir");
    jw_str(&c->out, "name", name);
    refresh_hint(c, &d, name);
    return 0;
}

static int validate_purge(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    (void)arg;
    if (!strcmp(t->op, "dir_purge")) {
        if (!strcmp(d->trash_id, t->trash)) return 0;
    } else if (!d->trash_id[0]) {
        int exists = query_exists(c, "SELECT EXISTS(SELECT 1 FROM trash_items WHERE dir_id=?1 AND (?2='' OR trash_id=?2))",
                                  d->id, t->trash, NULL, NULL);
        if (exists < 0) return -1;
        if (exists) return 0;
    }
    return okd_fail(&c->err, "not_found", "bin item not found");
}

static int validate_settle_dir(okd_ctx *c, okd_dir *d, okd_record *t, void *arg) {
    (void)arg;
    if (proof_detached_bin_id(c, d, t->trash)) return -1;
    if (!strcmp(t->trash, OKD_PURGED_DIR)) return 1; /* already in the history */
    if (!t->trash[0])
        return okd_fail(&c->err, "corrupt", "detached purge receipt of directory %s does not match a binned directory",
                        d->id);
    return 0;
}

/*
 * A catalog-only purge (below) leaves its receipts in meta and the item, or the whole directory, in
 * the history of the missing stores. Once members are back, publish the purge as ordinary commits
 * before anything else extends the history. Each commit removes its receipts in the transaction
 * that folds it (fold_purge), so a crash leaves either the receipt or an in-doubt purge that repair
 * rolls forward. The result fields of the calling command are left alone.
 */
int settle_detached_purges(okd_ctx *c, okd_dir *d) {
    int whole = !strcmp(d->trash_id, OKD_PURGED_DIR);
    int any = query_exists(c, whole ? "SELECT EXISTS(SELECT 1 FROM meta WHERE " OKD_DETACHED_DIR ")"
                                    : "SELECT EXISTS(SELECT 1 FROM meta WHERE " OKD_DETACHED_ITEMS ")", d->id, NULL, NULL, NULL);
    if (any <= 0) return any;
    int gone = dir_members_missing_status(c, d);
    if (gone) return gone < 0 ? -1 : 0; /* every member is still away: the receipts stay */
    /* the receipts are about to become history: check them against it, not against a cached digest */
    proof_cache_invalidate(c, d->id);
    if (whole) {
        okd_record t = {0};
        strcpy(t.op, "dir_purge");
        okd_jw keep = c->out;
        jw_init(&c->out);
        int prc = mutate_purge_stores(c, d, &t, validate_settle_dir, NULL);
        jw_free(&c->out);
        c->out = keep;
        if (prc) return prc == 2 ? 0 : -1;
        int lr = dir_load(c, d->id, d);
        return lr == 1 ? 0 : lr < 0 ? -1 : okd_fail(&c->err, "internal", "directory vanished");
    }
    char (*ids)[OKD_ID_HEX + 1] = NULL;
    size_t n = 0, cap = 0;
    size_t prefix_len = strlen(OKD_DETACHED_PREFIX) + strlen(d->id) + 1;
    sqlite3_stmt *st = db_prep(c, "SELECT key FROM meta WHERE " OKD_DETACHED_ITEMS " ORDER BY key");
    if (!st) return -1;
    sqlite3_bind_text(st, 1, d->id, -1, SQLITE_TRANSIENT);
    int row;
    while ((row = db_row(c, st, "purge receipts")) == 1) {
        const char *key = (const char *)sqlite3_column_text(st, 0);
        if (!key || strlen(key) != prefix_len + OKD_ID_HEX || !is_hex_id(key + prefix_len, OKD_ID_HEX)) {
            row = okd_fail(&c->err, "corrupt", "malformed purge receipt for directory %s", d->id);
            break;
        }
        if (n == cap) {
            size_t next = cap ? cap * 2 : 16;
            char (*p)[OKD_ID_HEX + 1] = realloc(ids, next * sizeof *ids);
            if (!p) { row = okd_fail(&c->err, "internal", "allocate purge receipts"); break; }
            ids = p;
            cap = next;
        }
        snprintf(ids[n++], OKD_ID_HEX + 1, "%s", key + prefix_len);
    }
    sqlite3_finalize(st);
    int rc = row < 0 ? -1 : 0;
    /* nothing else in the bin: one commit empties it, else one per purged item */
    int others = rc || !n ? 0 : query_exists(c, "SELECT EXISTS(SELECT 1 FROM trash_items WHERE dir_id=?1)", d->id, NULL, NULL, NULL);
    if (others < 0) rc = -1;
    okd_jw saved = c->out;
    jw_init(&c->out);
    for (size_t i = 0; i < n && !rc; i++) {
        okd_record t = {0};
        snprintf(t.op, sizeof t.op, "%s", others ? "trash_purge" : "trash_empty");
        if (others) memcpy(t.trash, ids[i], sizeof t.trash);
        rc = mutate_purge_stores(c, d, &t, NULL, NULL);
        if (rc == 2) { rc = 0; break; } /* every member is still away: the receipts stay */
        if (rc) break;
        int lr = dir_load(c, d->id, d);
        if (lr != 1) rc = lr < 0 ? -1 : okd_fail(&c->err, "internal", "directory vanished");
        if (!others) break;
    }
    jw_free(&c->out);
    c->out = saved;
    free(ids);
    return rc ? -1 : 0;
}

int purge_dir(okd_ctx *c, okd_dir *d, const char *op, const char *id) {
    if (state_blocks_write(c, d)) return -1;
    if (!strcmp(op, "trash_purge") && settle_detached_purges(c, d)) return -1; /* trash_empty covers them */
    okd_record t = {0};
    snprintf(t.op, sizeof t.op, "%s", op);
    if (id) memcpy(t.trash, id, sizeof t.trash);
    int rc = mutate_purge_stores(c, d, &t, validate_purge, NULL);
    if (rc != 2) return rc;

    /* All assigned stores of this directory are missing from disk: purge in the catalog. */
    if (db_begin(c)) return -1;
    if (!strcmp(op, "dir_purge")) {
        sqlite3_stmt *q = db_prep(c, "UPDATE dirs SET trash_id='" OKD_PURGED_DIR "', trashed_gen=0, trashed_at=0"
                                     " WHERE dir_id=?1 AND trash_id=?2");
        if (!q) goto rollback;
        sqlite3_bind_text(q, 1, d->id, -1, SQLITE_STATIC);
        sqlite3_bind_text(q, 2, id, -1, SQLITE_STATIC);
        int sr = sqlite3_step(q);
        sqlite3_finalize(q);
        if (sr != SQLITE_DONE) return db_step_failed(c, sr, "purge directory");
        if (sqlite3_changes(c->db) != 1) {
            okd_fail(&c->err, "conflict", "directory purge does not match the current bin item");
            goto rollback;
        }
        static const char *const DSQL[] = {
            "DELETE FROM entries WHERE dir_id=?1",
            "DELETE FROM folders WHERE dir_id=?1",
            "DELETE FROM idem WHERE dir_id=?1",
            "DELETE FROM trash_items WHERE dir_id=?1",
            "DELETE FROM trash WHERE dir_id=?1",
        };
        for (size_t i = 0; i < sizeof DSQL / sizeof DSQL[0]; i++) {
            q = db_prep(c, DSQL[i]);
            if (!q) goto rollback;
            sqlite3_bind_text(q, 1, d->id, -1, SQLITE_STATIC);
            sr = sqlite3_step(q);
            sqlite3_finalize(q);
            if (sr != SQLITE_DONE) return db_step_failed(c, sr, "purge directory rows");
        }
        okd_dirsum sum;
        if (proof_db_sum(c->db, d->id, &sum, &c->err) || proof_record_detached_purge(c, &sum)) goto rollback;
    } else {
        /* the stores may come back with these items still in their history: the receipts say that
         * exactly these are gone on purpose */
        sqlite3_stmt *q = db_prep(c, "INSERT OR REPLACE INTO meta(key,value)"
                                     " SELECT '" OKD_DETACHED_PREFIX "'||dir_id||'/'||trash_id, generation"
                                     " FROM trash_items WHERE dir_id=?1 AND (?2='' OR trash_id=?2)"
                                     " AND EXISTS(SELECT 1 FROM dirs WHERE dir_id=?1 AND trash_id='')");
        if (!q) goto rollback;
        sqlite3_bind_text(q, 1, d->id, -1, SQLITE_STATIC);
        sqlite3_bind_text(q, 2, id ? id : "", -1, SQLITE_STATIC);
        int sr = sqlite3_step(q);
        sqlite3_finalize(q);
        if (sr != SQLITE_DONE) return db_step_failed(c, sr, "record purge receipts");
        q = db_prep(c, "DELETE FROM trash_items WHERE dir_id=?1 AND (?2='' OR trash_id=?2)"
                       " AND EXISTS(SELECT 1 FROM dirs WHERE dir_id=?1 AND trash_id='')");
        if (!q) goto rollback;
        sqlite3_bind_text(q, 1, d->id, -1, SQLITE_STATIC);
        sqlite3_bind_text(q, 2, id ? id : "", -1, SQLITE_STATIC);
        sr = sqlite3_step(q);
        sqlite3_finalize(q);
        if (sr != SQLITE_DONE) return db_step_failed(c, sr, "purge bin item");
        if (!sqlite3_changes(c->db)) {
            okd_fail(&c->err, "conflict", "purge does not match the current bin contents");
            goto rollback;
        }
        q = db_prep(c, "DELETE FROM trash WHERE dir_id=?1 AND (?2='' OR trash_id=?2)");
        if (!q) goto rollback;
        sqlite3_bind_text(q, 1, d->id, -1, SQLITE_STATIC);
        sqlite3_bind_text(q, 2, id ? id : "", -1, SQLITE_STATIC);
        sr = sqlite3_step(q);
        sqlite3_finalize(q);
        if (sr != SQLITE_DONE) return db_step_failed(c, sr, "purge bin rows");
    }
    /* before the commit: the cached proof is of the rows before the purge, and a crash in between must
     * not leave it contradicting the index while no store can be asked */
    proof_cache_invalidate(c, d->id);
    okd_crashpoint("purge_before_commit");
    if (db_commit(c)) goto rollback;
    okd_crashpoint("purge_after_commit");
    ctx_warn(c, "store_missing", "purged directory %s in catalog only (all assigned stores are missing from disk)",
             d->id);
    jw_str(&c->out, "id", d->id);
    return 0;
rollback:
    db_rollback(c);
    return -1;
}

int op_trash_purge(okd_ctx *c, const char *id) {
    if (!is_hex_id(id, OKD_ID_HEX)) return okd_fail(&c->err, "invalid_argument", "bin item id must be 32 hex chars");
    sqlite3_stmt *st = db_prep(c, BIN_ITEM);
    if (!st) return -1;
    sqlite3_bind_text(st, 1, id, -1, SQLITE_STATIC);
    int row = db_row(c, st, "bin item"), whole = 0;
    char did[OKD_ID_HEX + 1];
    if (row == 1) {
        snprintf(did, sizeof did, "%s", sqlite3_column_text(st, 0));
        whole = !strcmp((const char *)sqlite3_column_text(st, 1), "dir");
    }
    sqlite3_finalize(st);
    if (row < 0) return -1;
    if (!row) return okd_fail(&c->err, "not_found", "bin item not found");
    okd_dir d;
    if (lookup_dir(c, did, &d) || purge_dir(c, &d, whole ? "dir_purge" : "trash_purge", id)) return -1;
    jw_str(&c->out, "trash_id", id);
    return 0;
}

int op_trash_empty(okd_ctx *c) {
    /* Prove even the directories with no indexed items before declaring the bin empty.
     * The caller holds the exclusive STATE lock across preflight and all commits. */
    if (strcmp(c->kind, "authoritative")) return okd_fail(&c->err, "read_only", "catalog is not authoritative");
    if (proof_dir_inventory(c)) { jw_int(&c->out, "purged", 0); return -1; }
    sqlite3_stmt *st = db_prep(c, "SELECT d.dir_id, (SELECT COUNT(*) FROM trash_items i WHERE i.dir_id=d.dir_id)"
                                  " FROM dirs d ORDER BY d.name, d.dir_id");
    if (!st) return -1;
    typedef struct { char id[OKD_ID_HEX + 1]; long long items; } target;
    target *targets = NULL;
    size_t n = 0, cap = 0;
    long long purged = 0;
    int row, rc = -1;
    while ((row = db_row(c, st, "bin inventory")) == 1) {
        okd_dir d;
        okd_proof pf;
        if (lookup_dir(c, (const char *)sqlite3_column_text(st, 0), &d) || state_blocks_write(c, &d)) goto out;
        int detached = proof_detached_purge(c, &d);
        if (detached < 0) goto out;
        if (detached) continue;
        if (proof_dir(c, &d, PROOF_READ, &pf)) goto out;
        if (pf.uncertain) {
            okd_fail(&c->err, "replica_unavailable", "cannot verify directory %s: %s", d.id,
                     pf.note[0] ? pf.note : "store listing failed");
            goto out;
        }
        int all_missing = dir_members_missing_status(c, &d);
        if (all_missing < 0) goto out;
        if (!pf.index_verified || !pf.head_proven) {
            if (!all_missing) {
                okd_fail(&c->err, "replica_stale",
                         "cannot verify the index against the directory history: %s; run repair",
                         pf.note[0] ? pf.note : "no member proves the catalog head");
                goto out;
            }
            if (!strcmp(d.trash_id, OKD_PURGED_DIR)) {
                okd_dirsum sum;
                if (proof_db_sum(c->db, d.id, &sum, &c->err) || proof_check_detached_receipt(c, d.id, &sum) < 0)
                    goto out;
                continue;
            }
        }
        int gone = !strcmp(d.trash_id, OKD_PURGED_DIR); /* maybe in the catalog only: published below */
        if (gone && all_missing) continue;
        long long items = gone ? 0 : d.trash_id[0] ? 1 : sqlite3_column_int64(st, 1);
        int settle = 0;
        if (!items && !gone && !all_missing) {
            settle = query_exists(c, "SELECT EXISTS(SELECT 1 FROM meta WHERE " OKD_DETACHED_ITEMS ")", d.id, NULL, NULL, NULL);
            if (settle < 0) goto out;
        }
        if (!items && !gone && !settle) continue;
        if (n == cap) {
            size_t next = cap ? cap * 2 : 16;
            target *p = realloc(targets, next * sizeof *targets);
            if (!p) { okd_fail(&c->err, "internal", "allocate bin inventory"); goto out; }
            targets = p;
            cap = next;
        }
        memcpy(targets[n].id, d.id, sizeof d.id);
        targets[n++].items = items;
    }
    if (row < 0) goto out;
    sqlite3_finalize(st);
    st = NULL;
    for (size_t i = 0; i < n; i++) {
        okd_dir d;
        if (lookup_dir(c, targets[i].id, &d)) goto out;
        if (!strcmp(d.trash_id, OKD_PURGED_DIR) || targets[i].items == 0) {
            if (settle_detached_purges(c, &d)) goto out;
            continue;
        }
        if (purge_dir(c, &d, d.trash_id[0] ? "dir_purge" : "trash_empty", d.trash_id[0] ? d.trash_id : NULL))
            goto out; /* preserve the first failing transaction's details */
        purged += targets[i].items;
        jw_free(&c->out);
        jw_init(&c->out);
    }
    rc = 0;
out:
    if (st) sqlite3_finalize(st);
    free(targets);
    jw_int(&c->out, "purged", purged);
    return rc;
}
