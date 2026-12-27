/* maint.c - read-only check, verified repair, explicit rebalance, gated two-phase cleanup. */
#include "okd.h"
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

/* ---------------- chains ---------------- */

void free_chain(okd_record *chain, long long n) {
    if (!chain) return;
    for (long long i = 0; i < n; i++) record_free(&chain[i]);
    free(chain);
}

/* Load generations 1..head_gen from a store, verifying the hash links from the expected head
 * backwards. On success *out is an array indexed gen-1. */
int load_chain(okd_store *s, const char *dir_id, long long head_gen, const char *head_hash, okd_record **out,
               okd_err *e) {
    *out = NULL;
    if (head_gen < 1) return okd_fail(e, "invalid_argument", "empty chain");
    okd_record *chain = calloc((size_t)head_gen, sizeof *chain);
    if (!chain) return okd_fail(e, "internal", "out of memory");
    char expect[OKD_SHA_HEX + 1];
    snprintf(expect, sizeof expect, "%s", head_hash);
    for (long long g = head_gen; g >= 1; g--) {
        int rc = store_read_commit(s, dir_id, g, &chain[g - 1], e);
        if (rc != 1) {
            free_chain(chain, head_gen);
            if (rc == 0) okd_fail(e, "replica_stale", "store %s lacks generation %lld", s->id, g);
            return -1;
        }
        if (strcmp(chain[g - 1].hash, expect) != 0) {
            free_chain(chain, head_gen);
            return okd_fail(e, "conflict", "store %s generation %lld does not match the verified chain", s->id, g);
        }
        snprintf(expect, sizeof expect, "%s", chain[g - 1].parent);
    }
    *out = chain;
    return 0;
}

int rm_rf_at(int base, const char *rel) {
    struct stat st;
    if (fstatat(base, rel, &st, AT_SYMLINK_NOFOLLOW) != 0) return errno == ENOENT ? 0 : -1;
    if (!S_ISDIR(st.st_mode)) return unlinkat(base, rel, 0);
    int fd = openat(base, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return -1;
    DIR *dh = fdopendir(fd);
    if (!dh) { close(fd); return -1; }
    struct dirent *de;
    int rc = 0;
    while ((de = readdir(dh)))
        if (strcmp(de->d_name, ".") && strcmp(de->d_name, "..") && rm_rf_at(dirfd(dh), de->d_name)) rc = -1;
    closedir(dh);
    if (unlinkat(base, rel, AT_REMOVEDIR) != 0) rc = -1;
    return rc;
}

/* ---------------- string sets ---------------- */

typedef struct {
    char **v;
    size_t n, cap;
    int sorted;
} strset;

static void ss_add(strset *s, const char *x) {
    if (s->n == s->cap) {
        s->cap = s->cap ? s->cap * 2 : 64;
        s->v = realloc(s->v, s->cap * sizeof *s->v);
    }
    s->v[s->n++] = strdup(x);
    s->sorted = 0;
}
static int cmpstr(const void *a, const void *b) { return strcmp(*(char *const *)a, *(char *const *)b); }
static int ss_has(strset *s, const char *x) {
    if (!s->n) return 0; /* never qsort/bsearch a NULL array (UB even with n == 0) */
    if (!s->sorted) { qsort(s->v, s->n, sizeof *s->v, cmpstr); s->sorted = 1; }
    return bsearch(&x, s->v, s->n, sizeof *s->v, cmpstr) != NULL;
}
static void ss_free(strset *s) {
    for (size_t i = 0; i < s->n; i++) free(s->v[i]);
    free(s->v);
    memset(s, 0, sizeof *s);
}

/* proof_forgotten_each callback: collect the ids of the directories dropped with dir-forget */
static int add_forgotten(void *arg, const char *dir_id, const char *raw, const jnode *receipt) {
    ss_add(arg, dir_id);
    return 0;
}

static int list_dir_ids(okd_ctx *c, strset *out) {
    sqlite3_stmt *st = db_prep(c, "SELECT dir_id FROM dirs ORDER BY name");
    if (!st) return -1;
    int row;
    while ((row = db_row(c, st, "dirs")) == 1) {
        const unsigned char *t = sqlite3_column_text(st, 0);
        ss_add(out, t ? (const char *)t : "");
    }
    sqlite3_finalize(st);
    return row < 0 ? -1 : 0;
}

static int is_member(okd_dir *d, const char *sid) {
    for (int i = 0; i < d->nmembers; i++)
        if (!strcmp(d->members[i], sid)) return 1;
    return 0;
}

/* Re-read a directory row after a step that changed it: a read error keeps its own code. */
static int reload_dir(okd_ctx *c, okd_dir *d) {
    int dl = dir_load(c, d->id, d);
    if (dl < 0) return -1;
    if (dl != 1) return okd_fail(&c->err, "internal", "directory vanished");
    return 0;
}

static int list_names(okd_store *s, const char *rel, strset *out, int *exists);

static long long count_retained(sqlite3 *db, const char *dir_id) {
    sqlite3_stmt *q = NULL;
    long long n = 0;
    if (sqlite3_prepare_v2(db, "SELECT COUNT(*) FROM (" OKD_Q_RETAINED ")", -1, &q, NULL) == SQLITE_OK) {
        sqlite3_bind_text(q, 1, dir_id, -1, SQLITE_TRANSIENT);
        if (sqlite3_step(q) == SQLITE_ROW) n = sqlite3_column_int64(q, 0);
    }
    sqlite3_finalize(q);
    return n;
}

/* ---------------- check (read-only) ---------------- */

typedef struct {
    const char *dir_name;
    const char *store_id;
    size_t dir_idx, dir_total;
    int base_pct, span_pct;
    long long done, total;
} check_prog;

/* Hash every live object of d on s. db is the replay of the verified history when available
 * (authoritative), else the index. */
static int verify_live_objects(sqlite3 *db, okd_dir *d, okd_store *s, long long *missing, long long *corrupt,
                               long long *unreadable, okd_jw *w, check_prog *prog) {
    sqlite3_stmt *q = NULL;
    /* live files and the files held in the directory's bin (retained payload) */
    if (sqlite3_prepare_v2(db, "SELECT path, object, size FROM entries WHERE dir_id=?1 AND deleted=0 UNION ALL"
                               " SELECT 'bin:' || trash_id || ':' || path, object, size FROM trash WHERE dir_id=?1 AND"
                               " kind='file' ORDER BY 1", -1, &q, NULL) != SQLITE_OK) {
        sqlite3_finalize(q);
        return -1;
    }
    sqlite3_bind_text(q, 1, d->id, -1, SQLITE_TRANSIENT);
    int listed = 0, step;
    while ((step = sqlite3_step(q)) == SQLITE_ROW) {
        okd_err e = {{0}, {0}};
        const char *obj = (const char *)sqlite3_column_text(q, 1);
        int v = store_verify_object(s, obj, sqlite3_column_int64(q, 2), &e);
        if (prog && prog->total > 0) {
            prog->done++;
            int pct = prog->base_pct + (int)((prog->span_pct * prog->done) / prog->total);
            okd_progress("Verifying directories", pct, prog->done, prog->total,
                         "%s (%zu/%zu) · store %.8s · %lld/%lld objects",
                         prog->dir_name, prog->dir_idx, prog->dir_total, prog->store_id, prog->done, prog->total);
        }
        if (v == 1) continue;
        const char *problem = v == 0 ? "missing" : v == -2 ? "corrupt" : "unreadable";
        if (v == 0) (*missing)++;
        else if (v == -2) (*corrupt)++;
        else (*unreadable)++;
        if (w && listed++ < 20) {
            jw_obj(w, NULL);
            jw_str(w, "path", (const char *)sqlite3_column_text(q, 0));
            jw_str(w, "problem", problem);
            jw_end_obj(w);
        }
    }
    sqlite3_finalize(q);
    return step == SQLITE_DONE ? 0 : -1;
}

/* the hash of generation gen in a verified chain (NULL when not available) */
static const char *chain_hash(okd_record *chain, long long n, long long gen) {
    return chain && gen >= 1 && gen <= n ? chain[gen - 1].hash : NULL;
}

int op_check(okd_ctx *c) {
    int healthy = 1;
    okd_progress("Database integrity", 2, 0, 0, "Checking catalog database integrity");
    jw_str(&c->out, "catalog_id", c->catalog_id);
    jw_str(&c->out, "kind", c->kind);
    if (strcmp(c->kind, "authoritative")) healthy = 0;
    /* structural integrity of the whole index (tables vs their indexes) */
    char integ[256];
    int integ_ok = proof_db_integrity(c->db, integ, sizeof integ) == 0;
    jw_str(&c->out, "database_integrity", integ);
    if (!integ_ok) healthy = 0;
    /* rows that belong to no directory row (a lost dirs row) */
    jw_arr(&c->out, "orphan_rows");
    long long orphans = proof_orphan_rows(c->db, &c->out, 20);
    jw_end_arr(&c->out);
    if (orphans != 0) healthy = 0;
    okd_progress("Checking stores", 6, 0, c->nstores, "Opening %d registered store(s)", c->nstores);
    jw_arr(&c->out, "stores");
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (s->path) store_open(s, c->catalog_id, 1);
        else snprintf(s->reason, sizeof s->reason, "path_unknown");
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "id", s->id);
        jw_str(&c->out, "path", s->path);
        jw_bool(&c->out, "online", s->online);
        if (!s->online) { jw_str(&c->out, "reason", s->reason); healthy = 0; }
        jw_end_obj(&c->out);
        int pct = c->nstores > 0 ? 6 + ((i + 1) * 9) / c->nstores : 15;
        okd_progress("Checking stores", pct, i + 1, c->nstores, "Checked store %.8s (%d/%d)", s->id, i + 1, c->nstores);
    }
    jw_end_arr(&c->out);

    strset ids = {0};
    if (list_dir_ids(c, &ids)) return -1;
    jw_arr(&c->out, "dirs");
    for (size_t k = 0; k < ids.n; k++) {
        okd_dir d;
        int lr = dir_load(c, ids.v[k], &d);
        if (lr < 0) { ss_free(&ids); return -1; } /* an unreadable directory row is never skipped as healthy */
        if (lr != 1) continue;
        int dir_base_pct = ids.n > 0 ? 15 + (int)((k * 75) / ids.n) : 15;
        int dir_span_pct = ids.n > 0 ? (int)(75 / ids.n) : 75;
        if (dir_span_pct < 1) dir_span_pct = 1;
        const char *dlabel = d.name[0] ? d.name : d.id;
        okd_progress("Verifying directories", dir_base_pct, (long long)(k + 1), (long long)ids.n,
                     "Directory %s (%zu/%zu)", dlabel, k + 1, ids.n);
        int dir_ok = !d.has_pending && !strcmp(d.state, "ok");
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "id", d.id);
        jw_str(&c->out, "name", d.name);
        jw_int(&c->out, "generation", d.head_gen);
        jw_str(&c->out, "state", d.has_pending ? "in_doubt" : d.state);
        if (d.has_pending) jw_str(&c->out, "pending_txid", d.pending_txid);

        /* Detached purged directories: all historical members were legitimately unregistered after
         * permanent deletion, with a cryptographic receipt in meta (detached_purge/<dir_id>). */
        int is_purged = !strcmp(d.trash_id, OKD_PURGED_DIR);
        int dp = 0;
        okd_err dp_err = {{0}, {0}};
        if (is_purged) {
            okd_err saved = c->err;
            c->err.code[0] = 0;
            dp = proof_detached_purge(c, &d);
            if (dp < 0) dp_err = c->err;
            c->err = saved;
        }
        if (dp != 0) {
            jw_bool(&c->out, "detached_purge", 1);
            jw_bool(&c->out, "index_consistent", dp == 1);
            if (dp < 0) {
                dir_ok = 0;
                jw_str(&c->out, "problem", dp_err.msg);
            }
            jw_arr(&c->out, "members");
            for (int m = 0; m < d.nmembers; m++) {
                jw_obj(&c->out, NULL);
                jw_str(&c->out, "store", d.members[m]);
                jw_bool(&c->out, "registered", 0);
                jw_bool(&c->out, "online", 0);
                jw_end_obj(&c->out);
            }
            jw_end_arr(&c->out);
            jw_arr(&c->out, "retired");
            sqlite3_stmt *q = db_prep(c, "SELECT store_id, epoch, generation, fenced FROM retired WHERE dir_id=?");
            int rrow = q ? 0 : -1;
            if (q) {
                sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
                while ((rrow = db_row(c, q, "retired")) == 1) {
                    const char *sid = (const char *)sqlite3_column_text(q, 0);
                    long long ep = sqlite3_column_int64(q, 1), rg = sqlite3_column_int64(q, 2);
                    int fenced = sqlite3_column_int(q, 3);
                    okd_store *s = ctx_store(c, sid);
                    if (is_member(&d, sid)) continue;
                    jw_obj(&c->out, NULL);
                    jw_str(&c->out, "store", sid);
                    jw_int(&c->out, "epoch", ep);
                    jw_int(&c->out, "generation", rg);
                    jw_bool(&c->out, "fenced", fenced);
                    jw_bool(&c->out, "online", s && s->online);
                    if (s && s->online) {
                        int fv = proof_retired_fence_ok(c, s, d.id, ep, rg, NULL);
                        jw_bool(&c->out, "fence_present", fv == 1);
                        if (!fenced || fv != 1) dir_ok = 0;
                    }
                    jw_end_obj(&c->out);
                }
                sqlite3_finalize(q);
            }
            jw_end_arr(&c->out);
            if (rrow < 0) { ss_free(&ids); return -1; }
            jw_bool(&c->out, "healthy", dir_ok);
            if (!dir_ok) healthy = 0;
            jw_end_obj(&c->out);
            continue;
        }

        /* pass 1: every member's chain against the head; the first verified one is replayed */
        okd_record *chain = NULL;
        int chain_ok[OKD_MAX_R] = {0};
        char chain_problem[OKD_MAX_R][512];
        for (int m = 0; m < d.nmembers; m++) {
            okd_store *s = ctx_store(c, d.members[m]);
            chain_problem[m][0] = 0;
            if (!s || !s->online) continue;
            okd_err e = {{0}, {0}};
            okd_record *mc = NULL;
            chain_ok[m] = d.head_gen > 0 && load_chain(s, d.id, d.head_gen, d.head_hash, &mc, &e) == 0;
            if (chain_ok[m] && !chain) chain = mc;
            else free_chain(mc, d.head_gen);
            if (!chain_ok[m]) snprintf(chain_problem[m], sizeof chain_problem[m], "%s", e.msg);
        }
        /* the index must equal the fold of the verified history (missing, extra or stale rows) */
        sqlite3 *mem = NULL;
        int detached_err = 0;
        if (chain) {
            okd_err fe = {{0}, {0}};
            if (proof_fold(chain, d.head_gen, &mem, &fe)) mem = NULL;
            if (mem && proof_apply_detached(c->db, d.id, mem, NULL, &fe)) {
                detached_err = 1;
                dir_ok = 0;
                jw_str(&c->out, "problem", fe.msg);
            }
        }
        if (mem) {
            jw_arr(&c->out, "index_problems");
            long long diffs = proof_diff(c->db, mem, d.id, &c->out, 20);
            jw_end_arr(&c->out);
            jw_bool(&c->out, "index_consistent", diffs == 0 && !detached_err);
            if (diffs != 0 || detached_err) {
                dir_ok = 0;
                jw_str(&c->out, "index_action", "the index disagrees with the verified history: rebuild from all "
                                                "stores and promote");
            }
        } else {
            jw_null(&c->out, "index_consistent"); /* no verified history reachable: cannot tell */
            dir_ok = 0;
        }
        long long behind = 0;
        long long obj_total = count_retained(mem ? mem : c->db, d.id);
        int online_members = 0;
        for (int m = 0; m < d.nmembers; m++) {
            okd_store *s = ctx_store(c, d.members[m]);
            if (s && s->online) online_members++;
        }
        check_prog prog = {dlabel, "", k + 1, ids.n, dir_base_pct, dir_span_pct, 0,
                           obj_total * (long long)(online_members > 0 ? online_members : 1)};
        jw_arr(&c->out, "members");
        for (int m = 0; m < d.nmembers; m++) {
            okd_store *s = ctx_store(c, d.members[m]);
            jw_obj(&c->out, NULL);
            jw_str(&c->out, "store", d.members[m]);
            if (!s && is_purged) {
                /* unregistered historical member of a purged directory */
                jw_bool(&c->out, "registered", 0);
                jw_bool(&c->out, "online", 0);
                jw_end_obj(&c->out);
                continue;
            }
            if (!s || !s->online) {
                jw_bool(&c->out, "online", 0);
                dir_ok = 0;
                jw_end_obj(&c->out);
                continue;
            }
            jw_bool(&c->out, "online", 1);
            jw_bool(&c->out, "chain_ok", chain_ok[m]);
            if (!chain_ok[m]) { jw_str(&c->out, "chain_problem", chain_problem[m]); dir_ok = 0; }
            /* any generation beyond the head (gap-robust), other than our own in-doubt decision */
            long long nw = 0;
            int nr = proof_store_newer(c, &d, s, &nw);
            jw_bool(&c->out, "unknown_newer_generation", nr != 0);
            if (nr == 1) { jw_int(&c->out, "newer_generation", nw); if (nw > behind) behind = nw; }
            okd_err fe = {{0}, {0}};
            int fence_ok = chain_ok[m] && verify_member_fence(c, &d, s, &fe) == 0;
            jw_bool(&c->out, "writable", fence_ok);
            if (!fence_ok && fe.code[0]) jw_str(&c->out, "fence_problem", fe.msg);
            if (nr != 0 || !fence_ok) dir_ok = 0;
            /* every live object (from the verified history when available) */
            long long missing = 0, corrupt = 0, unreadable = 0;
            jw_arr(&c->out, "object_problems");
            prog.store_id = s->id;
            int vr = verify_live_objects(mem ? mem : c->db, &d, s, &missing, &corrupt, &unreadable, &c->out, &prog);
            jw_end_arr(&c->out);
            jw_int(&c->out, "missing_objects", missing);
            jw_int(&c->out, "corrupt_objects", corrupt);
            jw_int(&c->out, "unreadable_objects", unreadable);
            if (vr) jw_bool(&c->out, "scan_incomplete", 1);
            if (missing || corrupt || unreadable || vr) dir_ok = 0;
            jw_end_obj(&c->out);
        }
        jw_end_arr(&c->out);
        /* Also check non-member online stores holding dirs/<id> for newer/unreadable history (like proof_dir). */
        for (int i = 0; i < c->nstores; i++) {
            okd_store *s = &c->stores[i];
            if (!s->online || is_member(&d, s->id)) continue;
            char drel[128];
            snprintf(drel, sizeof drel, "dirs/%s", d.id);
            int pr = proof_probe(s, drel);
            if (pr < 0) {
                dir_ok = 0;
                continue;
            }
            if (pr == 0) continue;
            long long nw = 0;
            int nr = proof_store_newer(c, &d, s, &nw);
            if (nr != 0) {
                dir_ok = 0;
                if (nr == 1 && nw > behind) behind = nw;
            }
        }
        if (behind) {
            jw_bool(&c->out, "catalog_behind", 1);
            jw_int(&c->out, "newer_generation", behind);
            jw_str(&c->out, "action", "the catalog is older than the stores: rebuild from all stores and promote");
        }
        /* retired stores: unfenced ones, and fenced ones whose fence was lost (rolled back) */
        jw_arr(&c->out, "retired");
        sqlite3_stmt *q = db_prep(c, "SELECT store_id, epoch, generation, fenced FROM retired WHERE dir_id=?");
        int rrow = q ? 0 : -1;
        if (q) {
            sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
            while ((rrow = db_row(c, q, "retired")) == 1) {
                const char *sid = (const char *)sqlite3_column_text(q, 0);
                long long ep = sqlite3_column_int64(q, 1), rg = sqlite3_column_int64(q, 2);
                int fenced = sqlite3_column_int(q, 3);
                okd_store *s = ctx_store(c, sid);
                if (is_member(&d, sid)) continue;
                jw_obj(&c->out, NULL);
                jw_str(&c->out, "store", sid);
                jw_int(&c->out, "epoch", ep);
                jw_int(&c->out, "generation", rg);
                jw_bool(&c->out, "fenced", fenced);
                jw_bool(&c->out, "online", s && s->online);
                if (s && s->online) {
                    int fv = proof_retired_fence_ok(c, s, d.id, ep, rg, chain_hash(chain, d.head_gen, rg));
                    jw_bool(&c->out, "fence_present", fv == 1);
                    if (!fenced) {
                        jw_str(&c->out, "action", "run repair to fence this retired store");
                        dir_ok = 0;
                    } else if (fv != 1) {
                        /* e.g. restored from a pre-rebalance snapshot: it lost retired.json */
                        jw_str(&c->out, "problem", fv == 0 ? "retirement fence lost or stale on the store"
                                                           : "retirement fence unreadable");
                        jw_str(&c->out, "action", "run repair to re-fence this retired store");
                        dir_ok = 0;
                    }
                }
                jw_end_obj(&c->out);
            }
            sqlite3_finalize(q);
        }
        jw_end_arr(&c->out);
        if (mem) sqlite3_close(mem);
        free_chain(chain, d.head_gen);
        if (rrow < 0) { ss_free(&ids); return -1; } /* an unread retired list is never "nothing retired" */
        jw_bool(&c->out, "healthy", dir_ok);
        if (!dir_ok) healthy = 0;
        jw_end_obj(&c->out);
    }
    jw_end_arr(&c->out);

    /* directories found on stores (dirs/ or catalog/ hints) that this catalog does not know:
     * the index lost them, or the catalog is older than the stores */
    okd_progress("Scanning for unknown directories", 91, 0, c->nstores, "Scanning stores for unknown directories");
    /* A directory dropped with dir-forget is not in the catalog on purpose: its broadcast hints are
     * expected. Its history is not: a store that holds it (a lost disk that came back) is reported. */
    strset forgotten = {0};
    if (proof_forgotten_each(c->db, &c->err, add_forgotten, &forgotten)) {
        ss_free(&forgotten);
        ss_free(&ids);
        return -1; /* an unreadable receipt is never "nothing forgotten" */
    }
    jw_arr(&c->out, "unknown_dirs");
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (!s->online) continue;
        strset seen = {0}, names = {0};
        int exists = 0;
        if (list_names(s, "dirs", &names, &exists)) {
            healthy = 0;
        } else {
            for (size_t k = 0; k < names.n; k++) {
                const char *nm = names.v[k];
                if (!is_hex_id(nm, OKD_ID_HEX) || ss_has(&ids, nm) || ss_has(&seen, nm)) continue;
                ss_add(&seen, nm);
                jw_obj(&c->out, NULL);
                jw_str(&c->out, "store", s->id);
                jw_str(&c->out, "dir_id", nm);
                if (ss_has(&forgotten, nm)) jw_bool(&c->out, "forgotten", 1);
                jw_end_obj(&c->out);
                healthy = 0;
            }
        }
        ss_free(&names);
        if (list_names(s, "catalog", &names, &exists)) {
            healthy = 0;
        } else {
            for (size_t k = 0; k < names.n; k++) {
                const char *nm = names.v[k];
                char id[OKD_ID_HEX + 1];
                if (strlen(nm) != OKD_ID_HEX + 5 || strcmp(nm + OKD_ID_HEX, ".json")) continue;
                memcpy(id, nm, OKD_ID_HEX);
                id[OKD_ID_HEX] = 0;
                if (!is_hex_id(id, OKD_ID_HEX) || ss_has(&ids, id) || ss_has(&seen, id)) continue;
                if (ss_has(&forgotten, id)) continue; /* the expected hint of a forgotten directory */
                ss_add(&seen, id);
                jw_obj(&c->out, NULL);
                jw_str(&c->out, "store", s->id);
                jw_str(&c->out, "dir_id", id);
                jw_str(&c->out, "source", "catalog_hint");
                jw_end_obj(&c->out);
                healthy = 0;
            }
        }
        ss_free(&names);
        ss_free(&seen);
        int pct = c->nstores > 0 ? 91 + ((i + 1) * 7) / c->nstores : 98;
        okd_progress("Scanning for unknown directories", pct, i + 1, c->nstores,
                     "Scanned store %.8s (%d/%d)", s->id, i + 1, c->nstores);
    }
    jw_end_arr(&c->out);
    ss_free(&forgotten);
    ss_free(&ids);
    jw_bool(&c->out, "healthy", healthy);
    okd_progress("Finalizing", 100, 0, 0, healthy ? "Consistency check passed" : "Consistency check found issues");
    return 0;
}

/* ---------------- repair (verified, roll-forward only) ---------------- */

static int load_pending_record(okd_ctx *c, const char *dir_id, okd_record *r) {
    sqlite3_stmt *q = db_prep(c, "SELECT record FROM pending WHERE dir_id=?");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, dir_id, -1, SQLITE_TRANSIENT);
    int rc = db_row(c, q, "pending"); /* -1: unreadable, never "no decision" */
    if (rc == 1) {
        const char *raw = (const char *)sqlite3_column_text(q, 0);
        int n = sqlite3_column_bytes(q, 0);
        rc = record_parse(raw, (size_t)n, r, &c->err) == 0 ? 1 : -1;
    }
    sqlite3_finalize(q);
    return rc;
}

/*
 * Make sure a verified copy of obj is on dst, copying from a verified source. dst's copy is only
 * ever moved aside when it is PROVEN corrupt (read completely, wrong hash/size) and a verified
 * replacement is already durable on dst (store_copy_object -> ingest quarantines after writing and
 * re-verifying the new bytes). A copy that merely could not be read (EIO) is left in place and
 * reported as io_error: the bytes may be intact once the fault clears (FAULTS.md F2). Without a
 * verified source nothing on dst changes, so the last (possibly damaged) copy is never moved.
 * On failure c->err carries the most specific cause (no_space / io_error from the copy).
 */
static int ensure_object(okd_ctx *c, okd_store *dst, okd_store **srcs, int nsrc, const char *obj, long long size,
                         long long *copied) {
    okd_err e = {{0}, {0}};
    int v = store_verify_object(dst, obj, size, &e);
    if (v == 1) return 0;
    if (v == -1)
        return okd_fail(&c->err, "io_error", "object %s on store %s could not be read (left in place): %s", obj,
                        dst->id, e.msg);
    okd_err copy_err = {{0}, {0}}, read_err = {{0}, {0}};
    for (int i = 0; i < nsrc; i++) {
        if (!srcs[i] || srcs[i] == dst || !srcs[i]->online) continue;
        okd_err se = {{0}, {0}};
        int sv = store_verify_object(srcs[i], obj, size, &se);
        if (sv == -1 && !read_err.code[0]) read_err = se;
        if (sv != 1) continue;
        if (store_copy_object(srcs[i], dst, obj, size, &se) == 0) {
            (*copied)++;
            return 0;
        }
        if (!copy_err.code[0]) copy_err = se;
    }
    const char *state = v == -2 ? "corrupt copy left in place" : "missing";
    if (copy_err.code[0])
        return okd_fail(&c->err, !strcmp(copy_err.code, "no_space") ? "no_space" : "io_error",
                        "object %s (%s on store %s): copy failed: %s", obj, state, dst->id, copy_err.msg);
    if (read_err.code[0])
        return okd_fail(&c->err, "io_error", "object %s (%s on store %s): no source could be read: %s", obj, state,
                        dst->id, read_err.msg);
    return okd_fail(&c->err, "replica_unavailable", "no verified source for object %s (%s on store %s)", obj, state,
                    dst->id);
}

static int is_purge_op(const char *op) {
    return !strcmp(op, "dir_purge") || !strcmp(op, "trash_purge") || !strcmp(op, "trash_empty");
}

/* Complete an in-doubt publication. All targets must be reachable (for purge ops, members absent
 * from disk are skipped so an in-doubt missing-store purge can still roll forward); never rolls back. */
static int resolve_pending(okd_ctx *c, okd_dir *d, long long *copied) {
    okd_record rec;
    int rc = load_pending_record(c, d->id, &rec);
    if (rc <= 0) return rc;
    okd_store *t[OKD_MAX_R];
    int nt = rec.nstores;
    if (is_purge_op(rec.op)) {
        nt = 0;
        for (int i = 0; i < rec.nstores; i++) {
            okd_store *s = ctx_store(c, rec.stores[i]);
            if (!s || !s->path) continue;
            if (s->fd < 0 && store_open(s, c->catalog_id, 1) != 0) {
                if (store_reason_missing(s->reason)) continue;
                okd_fail(&c->err, "replica_unavailable", "assigned store %s is unavailable (%s)", s->id, s->reason);
                record_free(&rec);
                jw_str(&c->out, "txid", d->pending_txid);
                return okd_fail(&c->err, "in_doubt", "cannot resolve generation %lld yet: %s", rec.gen, c->err.msg);
            }
            if (store_lock(s, 1, &c->err)) {
                record_free(&rec);
                if (!strcmp(c->err.code, "locked")) return -1;
                jw_str(&c->out, "txid", d->pending_txid);
                return okd_fail(&c->err, "in_doubt", "cannot resolve generation %lld yet: %s", rec.gen, c->err.msg);
            }
            t[nt++] = s;
        }
        if (nt == 0) {
            record_free(&rec);
            jw_str(&c->out, "txid", d->pending_txid);
            return okd_fail(&c->err, "in_doubt", "cannot resolve generation %lld yet: no assigned store is available",
                            rec.gen);
        }
    } else if (load_member_stores(c, rec.stores, rec.nstores, t, 1, 1)) {
        record_free(&rec);
        jw_str(&c->out, "txid", d->pending_txid);
        return okd_fail(&c->err, "in_doubt", "cannot resolve generation %lld yet: %s", rec.gen, c->err.msg);
    }
    if (!strcmp(rec.op, "put") || !strcmp(rec.op, "put_excl"))
        for (int i = 0; i < nt; i++)
            if (ensure_object(c, t[i], t, nt, rec.object, rec.size, copied)) {
                record_free(&rec);
                return okd_fail(&c->err, "in_doubt", "cannot resolve: %s", c->err.msg);
            }
    rc = finish_publication(c, &rec, t, nt);
    record_free(&rec);
    return rc == 0 ? 1 : -1;
}

static int write_retired_fence(okd_ctx *c, okd_store *s, const char *dir_id, long long epoch, long long gen,
                               const char *tid, okd_err *e) {
    okd_buf b;
    buf_init(&b);
    buf_printf(&b,
               "{\"format\":\"okdisk-retired-v1\",\"catalog_id\":\"%s\",\"dir_id\":\"%s\",\"epoch\":%lld,"
               "\"generation\":%lld,\"transition\":\"%s\",\"time\":%lld}\n",
               c->catalog_id, dir_id, epoch, gen, tid ? tid : "", okd_now());
    char rel[256];
    snprintf(rel, sizeof rel, "dirs/%s/retired.json", dir_id);
    int rc = store_replace(s, rel, b.p, b.len, e);
    buf_free(&b);
    return rc;
}

enum { SLOT_SAME, SLOT_MISSING, SLOT_DAMAGED, SLOT_UNREADABLE, SLOT_DIVERGENT };

/*
 * Classify dst's commit slot g against the verified chain (chain[0..upto-1], proven from the
 * authoritative head). A different but valid record is only treated as damage (bitrot) when that
 * is proven; anything else is divergent history and is never overwritten:
 *   - if dst's own slot g+1 holds a valid record whose parent is the hash of dst's record g, then
 *     dst carries a history built on that record: divergent, whatever its txid says;
 *   - else it is damage when it claims the same transaction (catalog, dir, generation, txid) as the
 *     verified record (txids are random per sealed record, see record_same_transaction), or when
 *     dst's slot g+1 holds the verified record g+1 byte-for-byte (dst's history links to the
 *     verified record g, so its own copy of g no longer matches what it was built on).
 * An I/O error reading the slot proves nothing: unreadable, left alone.
 */
static int classify_slot(okd_store *dst, okd_record *chain, long long upto, long long g, okd_err *why) {
    okd_record r, next;
    okd_err re = {{0}, {0}};
    const char *dir = chain[g - 1].dir_id;
    int rc = store_read_commit(dst, dir, g, &r, &re);
    if (rc == 0) return SLOT_MISSING;
    if (rc < 0) {
        *why = re;
        /* read_file_at reports open/stat/read failures as io_error; only explicit content
         * problems (unparseable, wrong slot, not a regular file, oversized) are "corrupt" */
        return !strcmp(re.code, "corrupt") ? SLOT_DAMAGED : SLOT_UNREADABLE;
    }
    if (!strcmp(r.hash, chain[g - 1].hash)) { record_free(&r); return SLOT_SAME; }
    okd_err ne = {{0}, {0}};
    int nrc = store_read_commit(dst, dir, g + 1, &next, &ne);
    int built_on_it = nrc == 1 && !strcmp(next.parent, r.hash);
    int verified_next = nrc == 1 && g < upto && !strcmp(next.hash, chain[g].hash);
    int same_tx = record_same_transaction(&r, &chain[g - 1]);
    if (nrc == 1) record_free(&next);
    okd_fail(why, "conflict",
             "store %s holds a divergent generation %lld (txid %s, verified history has txid %s)%s", dst->id, g,
             r.txid, chain[g - 1].txid, built_on_it ? "; its next generation builds on it" : "");
    record_free(&r);
    if (built_on_it) return SLOT_DIVERGENT;
    if (nrc < 0 && !strcmp(ne.code, "io_error")) {
        /* the successor that could prove or disprove a fork cannot be read now: decide nothing */
        okd_fail(why, "io_error", "store %s generation %lld differs and generation %lld cannot be read: %s", dst->id,
                 g, g + 1, ne.msg);
        return SLOT_UNREADABLE;
    }
    if (same_tx || verified_next) {
        okd_fail(why, "corrupt", "store %s generation %lld is a damaged copy of the verified record", dst->id, g);
        return SLOT_DAMAGED;
    }
    return SLOT_DIVERGENT;
}

/*
 * Give dst the verified history 1..upto. Every slot is classified first (preflight) and nothing is
 * changed when any slot holds divergent history (code conflict). Proven-damaged records are moved
 * to quarantine/ (preserved) and replaced with the verified bytes; unreadable slots are left as
 * they are and reported (io_error) after the other slots were repaired.
 */
static int copy_chain_to(okd_store *dst, okd_record *chain, long long upto, long long *copied, okd_err *e) {
    char rel[256];
    unsigned char *cls = malloc((size_t)upto + 1);
    if (!cls) return okd_fail(e, "internal", "out of memory");
    okd_err unreadable = {{0}, {0}};
    for (long long g = 1; g <= upto; g++) {
        okd_err why = {{0}, {0}};
        cls[g] = (unsigned char)classify_slot(dst, chain, upto, g, &why);
        if (cls[g] == SLOT_DIVERGENT) {
            free(cls);
            return okd_fail(e, "conflict", "%s", why.msg);
        }
        if (cls[g] == SLOT_UNREADABLE && !unreadable.code[0]) unreadable = why;
    }
    for (long long g = 1; g <= upto; g++) {
        if (cls[g] != SLOT_MISSING && cls[g] != SLOT_DAMAGED) continue;
        commit_rel(chain[g - 1].dir_id, g, rel);
        /* the replacement bytes are chain[g-1]: hash-linked from the authoritative head */
        if (cls[g] == SLOT_DAMAGED && store_exists(dst, rel) && store_quarantine(dst, rel, e)) { free(cls); return -1; }
        if (store_publish(dst, rel, chain[g - 1].raw, chain[g - 1].rawlen, e) < 0) { free(cls); return -1; }
        (*copied)++;
    }
    free(cls);
    if (unreadable.code[0])
        return okd_fail(e, "io_error", "%s (left in place; rerun repair once the store reads cleanly)", unreadable.msg);
    return 0;
}

int op_repair(okd_ctx *c, const char *dir_id) {
    okd_dir d;
    if (lookup_dir(c, dir_id, &d)) return -1;
    if (strcmp(c->kind, "authoritative")) return okd_fail(&c->err, "read_only", "catalog is not authoritative");
    if (!strcmp(d.state, "conflict") || !strcmp(d.state, "partial") || !strcmp(d.state, "unavailable"))
        return okd_fail(&c->err, !strcmp(d.state, "conflict") ? "conflict" : "read_only",
                        "repair cannot prove the latest generation (state %s); rebuild from all stores", d.state);
    sqlite3_stmt *q = db_prep(c, "SELECT id FROM transitions WHERE dir_id=? AND phase IN ('frozen','staged','cutover')");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
    int active = db_row(c, q, "transitions"); /* unreadable is never "no rebalance in progress" */
    sqlite3_finalize(q);
    if (active < 0) return -1;
    if (active) return okd_fail(&c->err, "frozen", "a rebalance is in progress; resume it with rebalance");

    long long copied_objects = 0, copied_records = 0, fenced = 0;
    int resolved = 0;
    const char *dlabel = d.name[0] ? d.name : d.id;
    okd_progress("Preparing repair", 5, 0, 0, "Checking %s", dlabel);
    if (d.has_pending) {
        okd_progress("Resolving in-doubt write", 10, 0, 0, "Resolving pending transaction %s", d.pending_txid);
        int r = resolve_pending(c, &d, &copied_objects);
        if (r < 0) return -1;
        resolved = r;
        if (reload_dir(c, &d)) return -1;
    }
    {
        /* repair works from the index: refuse when it is behind the stores or disagrees with the
         * verified history (that needs rebuild + promote, not repair) */
        okd_progress("Verifying catalog proof", 15, 0, 0, "Proving %s against on-store history", dlabel);
        okd_proof pf;
        if (proof_dir(c, &d, PROOF_READ, &pf)) return -1;
    }
    okd_store *ms[OKD_MAX_R] = {0};
    load_member_stores(c, d.members, d.nmembers, ms, 1, 0);
    if (!strcmp(c->err.code, "locked")) return -1;
    c->err.code[0] = 0;
    /* find a member whose chain verifies against the authoritative head */
    okd_progress("Loading verified history", 20, 0, 0, "Loading commit chain for %s", dlabel);
    okd_record *chain = NULL;
    okd_store *source = NULL;
    for (int i = 0; i < d.nmembers && !chain; i++) {
        if (!ms[i] || !ms[i]->online) continue;
        okd_err e = {{0}, {0}};
        if (load_chain(ms[i], d.id, d.head_gen, d.head_hash, &chain, &e) == 0) source = ms[i];
    }
    if (!chain) return okd_fail(&c->err, "replica_unavailable", "no reachable member holds the verified history");
    long long obj_total = count_retained(c->db, d.id);
    int complete = 1;
    jw_arr(&c->out, "members");
    for (int i = 0; i < d.nmembers; i++) {
        int m_base = 20 + (d.nmembers > 0 ? (i * 65) / d.nmembers : 0);
        int m_span = d.nmembers > 0 ? 65 / d.nmembers : 65;
        if (m_span < 1) m_span = 1;
        okd_progress("Repairing replicas", m_base, i + 1, d.nmembers,
                     "Repairing store %.8s (%d/%d)", d.members[i], i + 1, d.nmembers);
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "store", d.members[i]);
        if (!ms[i] || !ms[i]->online) {
            jw_str(&c->out, "result", "unavailable");
            complete = 0;
            jw_end_obj(&c->out);
            continue;
        }
        okd_err e = {{0}, {0}};
        long long before = copied_objects;
        if (ms[i] != source && copy_chain_to(ms[i], chain, d.head_gen, &copied_records, &e)) {
            jw_str(&c->out, "result", "failed");
            jw_str(&c->out, "error_code", e.code);
            jw_str(&c->out, "error", e.msg);
            complete = 0;
            jw_end_obj(&c->out);
            continue;
        }
        q = db_prep(c, OKD_Q_RETAINED);
        if (!q) { free_chain(chain, d.head_gen); return -1; }
        sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
        int failed = 0, unreadable = 0, row;
        long long checked_objs = 0;
        okd_err first = {{0}, {0}};
        while ((row = db_row(c, q, "entries")) == 1) {
            if (ensure_object(c, ms[i], ms, d.nmembers, (const char *)sqlite3_column_text(q, 0),
                              sqlite3_column_int64(q, 1), &copied_objects)) {
                if (!first.code[0]) first = c->err;
                /* io_error: nothing proven lost, the copy is left in place; retry repair later */
                if (!strcmp(c->err.code, "io_error")) unreadable++;
                else failed++;
            }
            checked_objs++;
            if (obj_total > 0) {
                int pct = m_base + (int)((m_span * checked_objs) / obj_total);
                okd_progress("Repairing replicas", pct, checked_objs, obj_total,
                             "Store %.8s (%d/%d) · %lld/%lld objects", d.members[i], i + 1, d.nmembers,
                             checked_objs, obj_total);
            }
        }
        sqlite3_finalize(q);
        if (row < 0) {
            /* the live-object list could not be read: nothing proves this member complete */
            okd_err dbe = c->err;
            free_chain(chain, d.head_gen);
            return okd_fail(&c->err, dbe.code, "repair of %s stopped: %s", d.id, dbe.msg);
        }
        c->err.code[0] = 0;
        okd_err fe = {{0}, {0}};
        int fence_ok = verify_member_fence(c, &d, ms[i], &fe) == 0;
        jw_str(&c->out, "result", failed || unreadable || !fence_ok ? "incomplete" : "ok");
        jw_int(&c->out, "objects_copied", copied_objects - before);
        if (failed) jw_int(&c->out, "unrecoverable_objects", failed);
        if (unreadable) jw_int(&c->out, "unreadable_objects", unreadable);
        if (first.code[0]) {
            jw_str(&c->out, "error_code", first.code);
            jw_str(&c->out, "error", first.msg);
        }
        if (!fence_ok) jw_str(&c->out, "fence_problem", fe.msg);
        if (failed || unreadable || !fence_ok) complete = 0;
        jw_end_obj(&c->out);
    }
    jw_end_arr(&c->out);

    /* fence retired stores that are reachable again: give them the history up to their retirement.
     * Rows already marked fenced are re-fenced when the store lost its fence (e.g. it was restored
     * from a pre-rebalance snapshot, F4). */
    okd_progress("Fencing retired stores", 88, 0, 0, "Checking retired stores for %s", dlabel);
    q = db_prep(c, "SELECT store_id, epoch, generation, fenced FROM retired WHERE dir_id=?");
    if (!q) { free_chain(chain, d.head_gen); return -1; }
    {
        int row;
        sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
        while ((row = db_row(c, q, "retired")) == 1) {
            const char *sid = (const char *)sqlite3_column_text(q, 0);
            long long ep = sqlite3_column_int64(q, 1), gen = sqlite3_column_int64(q, 2);
            int was_fenced = sqlite3_column_int(q, 3);
            okd_store *s = ctx_store(c, sid);
            if (!s || !s->path || is_member(&d, sid) || gen < 1 || gen > d.head_gen) continue;
            if (s->fd < 0 && store_open(s, c->catalog_id, 1) != 0) continue;
            if (was_fenced && proof_retired_fence_ok(c, s, d.id, ep, gen, chain[gen - 1].hash) == 1) continue;
            okd_err e = {{0}, {0}};
            if (store_lock(s, 1, &e) || copy_chain_to(s, chain, gen, &copied_records, &e) ||
                write_retired_fence(c, s, d.id, ep, gen, NULL, &e)) {
                ctx_warn(c, "retired_fence_failed", "store %s: %s", sid, e.msg);
                complete = 0;
                continue;
            }
            /* the fence is on the store; record it. A failed update is reported (a rerun re-fences
             * idempotently), never counted as fenced. */
            sqlite3_stmt *u = db_prep(c, "UPDATE retired SET fenced=1 WHERE dir_id=? AND store_id=? AND epoch=?");
            int urc = SQLITE_ERROR;
            if (u) {
                sqlite3_bind_text(u, 1, d.id, -1, SQLITE_TRANSIENT);
                sqlite3_bind_text(u, 2, sid, -1, SQLITE_TRANSIENT);
                sqlite3_bind_int64(u, 3, ep);
                urc = sqlite3_step(u);
                if (urc != SQLITE_DONE) db_fail(&c->err, c->db, urc, "record retirement fence", sid);
                sqlite3_finalize(u);
            }
            if (urc != SQLITE_DONE) { row = -1; break; }
            fenced++;
        }
        sqlite3_finalize(q);
        if (row < 0) {
            okd_err dbe = c->err;
            free_chain(chain, d.head_gen);
            return okd_fail(&c->err, dbe.code, "repair of %s stopped: %s", d.id, dbe.msg);
        }
    }
    free_chain(chain, d.head_gen);
    if (complete && !strcmp(d.state, "needs_repair")) {
        sqlite3_stmt *u = db_prep(c, "UPDATE dirs SET state='ok', detail='' WHERE dir_id=?");
        if (!u) return -1;
        sqlite3_bind_text(u, 1, d.id, -1, SQLITE_TRANSIENT);
        int urc = sqlite3_step(u);
        if (urc != SQLITE_DONE) db_fail(&c->err, c->db, urc, "record repaired state", d.id);
        sqlite3_finalize(u);
        if (urc != SQLITE_DONE) return -1; /* the directory stays needs_repair; a rerun completes it */
    }
    if (complete && settle_detached_purges(c, &d)) return -1;
    jw_str(&c->out, "id", d.id);
    jw_int(&c->out, "generation", d.head_gen);
    jw_bool(&c->out, "resolved_in_doubt", resolved);
    jw_int(&c->out, "records_copied", copied_records);
    jw_int(&c->out, "objects_copied", copied_objects);
    jw_int(&c->out, "retired_fenced", fenced);
    jw_bool(&c->out, "complete", complete);
    if (!complete) ctx_warn(c, "repair_incomplete", "some members are unavailable or could not be repaired");
    okd_progress("Finalizing", 100, 0, 0, complete ? "Repair complete" : "Repair completed with issues");
    return 0;
}

/* ---------------- rebalance (explicit, restartable handoff) ---------------- */

typedef struct {
    char id[OKD_ID_HEX + 1];
    char old_store[OKD_ID_HEX + 1], new_store[OKD_ID_HEX + 1];
    char phase[24];
    long long base_gen;
    char base_hash[OKD_SHA_HEX + 1];
    int old_available;
} okd_transition;

static int load_active_transition(okd_ctx *c, const char *dir_id, okd_transition *t) {
    sqlite3_stmt *q = db_prep(c, "SELECT id, old_store, new_store, phase, base_gen, base_hash, old_available FROM transitions"
                                 " WHERE dir_id=? AND phase IN ('frozen','staged','cutover')");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, dir_id, -1, SQLITE_TRANSIENT);
    int found = db_row(c, q, "transitions"); /* -1: unreadable, never "no active transition" */
    if (found == 1) {
        snprintf(t->id, sizeof t->id, "%s", (const char *)sqlite3_column_text(q, 0));
        snprintf(t->old_store, sizeof t->old_store, "%s", (const char *)sqlite3_column_text(q, 1));
        snprintf(t->new_store, sizeof t->new_store, "%s", (const char *)sqlite3_column_text(q, 2));
        snprintf(t->phase, sizeof t->phase, "%s", (const char *)sqlite3_column_text(q, 3));
        t->base_gen = sqlite3_column_int64(q, 4);
        snprintf(t->base_hash, sizeof t->base_hash, "%s", (const char *)sqlite3_column_text(q, 5));
        t->old_available = sqlite3_column_int(q, 6);
    }
    sqlite3_finalize(q);
    return found;
}

static int set_phase(okd_ctx *c, const char *tid, const char *phase, const char *dir_id, const char *dir_state) {
    if (db_begin(c)) return -1;
    sqlite3_stmt *u = db_prep(c, "UPDATE transitions SET phase=? WHERE id=?");
    if (!u) { db_rollback(c); return -1; }
    sqlite3_bind_text(u, 1, phase, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(u, 2, tid, -1, SQLITE_TRANSIENT);
    int rc = sqlite3_step(u);
    sqlite3_finalize(u);
    if (rc == SQLITE_DONE && dir_state) {
        u = db_prep(c, "UPDATE dirs SET state=? WHERE dir_id=?");
        if (!u) { db_rollback(c); return -1; }
        sqlite3_bind_text(u, 1, dir_state, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(u, 2, dir_id, -1, SQLITE_TRANSIENT);
        rc = sqlite3_step(u);
        sqlite3_finalize(u);
    }
    if (rc != SQLITE_DONE) return db_step_failed(c, rc, "database");
    return db_commit(c);
}

static void remove_freeze(okd_store *s, const char *dir_id) {
    if (!s || s->fd < 0) return;
    char rel[256], parent[256];
    snprintf(rel, sizeof rel, "dirs/%s/freeze.json", dir_id);
    snprintf(parent, sizeof parent, "dirs/%s", dir_id);
    if (unlinkat(s->fd, rel, 0) == 0) {
        okd_err e;
        fsync_dirfd_path(s->fd, parent, &e);
    }
}

static int abort_transition(okd_ctx *c, okd_dir *d, okd_transition *t) {
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (!is_member(d, s->id) && strcmp(s->id, t->new_store)) continue;
        if (s->path && (s->fd >= 0 || store_open(s, c->catalog_id, 1) == 0)) {
            okd_err e;
            if (store_lock(s, 1, &e) == 0) remove_freeze(s, d->id);
        }
    }
    return set_phase(c, t->id, "aborted", d->id, "ok");
}

int op_rebalance(okd_ctx *c, const char *dir_id, const char *old_id, const char *new_id) {
    okd_dir d;
    if (lookup_dir(c, dir_id, &d)) return -1;
    if (!is_hex_id(old_id, OKD_ID_HEX) || !is_hex_id(new_id, OKD_ID_HEX) || !strcmp(old_id, new_id))
        return okd_fail(&c->err, "invalid_argument", "OLD_STORE_ID and NEW_STORE_ID must be distinct store ids");
    if (strcmp(c->kind, "authoritative")) return okd_fail(&c->err, "read_only", "catalog is not authoritative");
    okd_transition t;
    memset(&t, 0, sizeof t);
    int act = load_active_transition(c, d.id, &t);
    if (act < 0) return -1;
    if (act && (strcmp(t.old_store, old_id) || strcmp(t.new_store, new_id))) {
        if (!strcmp(t.phase, "cutover"))
            return okd_fail(&c->err, "frozen", "transition %s (%s -> %s) passed its cutover decision; resume it first",
                            t.id, t.old_store, t.new_store);
        if (abort_transition(c, &d, &t)) return -1;
        ctx_warn(c, "transition_aborted", "aborted unfinished pre-cutover transition %s", t.id);
        if (reload_dir(c, &d)) return -1;
        act = 0;
    }
    okd_store *newst = ctx_store(c, new_id);
    if (!newst || !newst->path) return okd_fail(&c->err, "not_found", "new store is not registered");

    int old_pos = -1;
    okd_store *surv[OKD_MAX_R];
    int nsurv = 0;
    if (!act) {
        if (state_blocks_write(c, &d)) return -1;
        for (int i = 0; i < d.nmembers; i++)
            if (!strcmp(d.members[i], old_id)) old_pos = i;
        if (old_pos < 0) return okd_fail(&c->err, "invalid_argument", "old store is not assigned to this directory");
        if (is_member(&d, new_id)) return okd_fail(&c->err, "invalid_argument", "new store is already assigned");
        /* publish any catalog-only purge before moving history/payloads to the new store */
        if (settle_detached_purges(c, &d)) return -1;
    } else if (!strcmp(t.phase, "cutover")) {
        goto cutover;
    } else {
        for (int i = 0; i < d.nmembers; i++)
            if (!strcmp(d.members[i], old_id)) old_pos = i;
        if (old_pos < 0) return okd_fail(&c->err, "internal", "transition does not match the assignment");
    }
    {
        /* staging copies the live objects named by the index: it must agree with the history */
        okd_progress("Validating replicas", 8, 0, 0, "Verifying %s and replica stores", d.name[0] ? d.name : d.id);
        okd_proof pf;
        if (proof_dir(c, &d, PROOF_READ, &pf)) return -1;
        if (!pf.index_verified)
            return okd_fail(&c->err, "unprovable", "cannot verify the index against the history: %s", pf.note);
    }
    /* survivors: every other member must be present with exactly the authoritative head */
    char sids[OKD_MAX_R][OKD_ID_HEX + 1];
    for (int i = 0; i < d.nmembers; i++)
        if (i != old_pos) memcpy(sids[nsurv++], d.members[i], OKD_ID_HEX + 1);
    if (nsurv > 0 && load_member_stores(c, sids, nsurv, surv, 1, 1))
        return okd_fail(&c->err, "unprovable", "every surviving replica must be online to fence and prove the head: %s",
                        c->err.msg);
    for (int i = 0; i < nsurv; i++)
        if (verify_member_fence_ex(c, &d, surv[i], &c->err, act ? t.id : NULL))
            return okd_fail(&c->err, "unprovable", "survivor %s cannot prove the head: %s", surv[i]->id, c->err.msg);
    okd_store *oldst = ctx_store(c, old_id);
    int old_avail = 0;
    if (oldst && oldst->path && (oldst->fd >= 0 || store_open(oldst, c->catalog_id, 1) == 0)) {
        okd_err e = {{0}, {0}};
        if (store_lock(oldst, 1, &e) == 0 && verify_member_fence_ex(c, &d, oldst, &e, act ? t.id : NULL) == 0)
            old_avail = 1;
        else if (!strcmp(e.code, "conflict"))
            return okd_fail(&c->err, "conflict", "old store holds history unknown to this catalog: %s", e.msg);
    }
    if (nsurv == 0 && !old_avail)
        return okd_fail(&c->err, "unprovable",
                        "no surviving replica can prove the current state (R=1 and the old store is unavailable)");
    if (store_open(newst, c->catalog_id, 1) != 0)
        return okd_fail(&c->err, "replica_unavailable", "new store is unavailable (%s)", newst->reason);
    if (store_lock(newst, 1, &c->err)) return -1;

    if (!act) {
        if (okd_random_id(t.id, &c->err)) return -1;
        snprintf(t.old_store, sizeof t.old_store, "%s", old_id);
        snprintf(t.new_store, sizeof t.new_store, "%s", new_id);
        t.base_gen = d.head_gen;
        snprintf(t.base_hash, sizeof t.base_hash, "%s", d.head_hash);
        if (db_begin(c)) return -1;
        sqlite3_stmt *ins = db_prep(c, "INSERT INTO transitions(id,dir_id,old_store,new_store,phase,base_gen,base_hash,"
                                       "old_available,created_at) VALUES(?,?,?,?,'frozen',?,?,?,?)");
        if (!ins) { db_rollback(c); return -1; }
        sqlite3_bind_text(ins, 1, t.id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(ins, 2, d.id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(ins, 3, old_id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(ins, 4, new_id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(ins, 5, t.base_gen);
        sqlite3_bind_text(ins, 6, t.base_hash, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int(ins, 7, old_avail);
        sqlite3_bind_int64(ins, 8, okd_now());
        int rc = sqlite3_step(ins);
        sqlite3_finalize(ins);
        /* only after a successful insert: a failed statement (SQLITE_FULL) may already have rolled
         * the transaction back, and the update would then autocommit a 'frozen' state without
         * any transition row (a directory stuck frozen after a full STATE disk) */
        if (rc != SQLITE_DONE) return db_step_failed(c, rc, "record transition failed"); /* keeps no_space */
        sqlite3_stmt *u = db_prep(c, "UPDATE dirs SET state='frozen' WHERE dir_id=?");
        if (!u) { db_rollback(c); return -1; }
        sqlite3_bind_text(u, 1, d.id, -1, SQLITE_TRANSIENT);
        rc = sqlite3_step(u);
        sqlite3_finalize(u);
        if (rc != SQLITE_DONE) return db_step_failed(c, rc, "record transition failed");
        if (db_commit(c)) return -1;
        snprintf(t.phase, sizeof t.phase, "frozen");
    }
    if (d.head_gen != t.base_gen || strcmp(d.head_hash, t.base_hash))
        return okd_fail(&c->err, "conflict", "head moved since the transition started");

    /* 1. durable survivor fence (and old store when reachable) before anything else */
    okd_progress("Freezing directory", 18, 0, 0, "Writing rebalance freeze fences");
    {
        okd_buf fz;
        buf_init(&fz);
        buf_printf(&fz,
                   "{\"format\":\"okdisk-freeze-v1\",\"catalog_id\":\"%s\",\"dir_id\":\"%s\",\"transition\":\"%s\","
                   "\"epoch\":%lld,\"generation\":%lld,\"head\":\"%s\",\"old_store\":\"%s\",\"new_store\":\"%s\"}\n",
                   c->catalog_id, d.id, t.id, d.epoch, t.base_gen, t.base_hash, old_id, new_id);
        char rel[256];
        snprintf(rel, sizeof rel, "dirs/%s/freeze.json", d.id);
        for (int i = 0; i < nsurv; i++)
            if (store_replace(surv[i], rel, fz.p, fz.len, &c->err)) {
                buf_free(&fz);
                char what[160];
                snprintf(what, sizeof what, "cannot fence survivor %s (transition %s stays frozen)", surv[i]->id, t.id);
                return report_store_failure(c, "unprovable", what); /* a full survivor stays no_space */
            }
        if (old_avail) {
            okd_err e = {{0}, {0}};
            if (store_replace(oldst, rel, fz.p, fz.len, &e)) {
                old_avail = 0;
                if (nsurv == 0) {
                    buf_free(&fz);
                    char what[128];
                    snprintf(what, sizeof what, "cannot fence the only replica (transition %s stays frozen)", t.id);
                    c->err = e;
                    return report_store_failure(c, "unprovable", what);
                }
            }
        }
        buf_free(&fz);
    }
    okd_crashpoint("rebalance_after_freeze");

    /* 2. stage a verified copy of the committed history and live objects on the new store */
    if (strcmp(t.phase, "staged")) {
        okd_progress("Staging commit history", 25, 0, 0, "Copying verified commit chain to store %.8s", new_id);
        okd_record *chain = NULL;
        okd_err e = {{0}, {0}};
        okd_store *srcs[OKD_MAX_R + 1];
        int nsrc = 0;
        for (int i = 0; i < nsurv; i++) srcs[nsrc++] = surv[i];
        if (old_avail) srcs[nsrc++] = oldst;
        for (int i = 0; i < nsrc && !chain; i++)
            if (load_chain(srcs[i], d.id, t.base_gen, t.base_hash, &chain, &e) != 0) chain = NULL;
        if (!chain) return okd_fail(&c->err, "unprovable", "no source holds the verified history: %s", e.msg);
        long long recs = 0, objs = 0;
        if (copy_chain_to(newst, chain, t.base_gen, &recs, &c->err)) {
            free_chain(chain, t.base_gen);
            char what[160];
            snprintf(what, sizeof what, "staging history on store %s failed, transition %s stays frozen", newst->id, t.id);
            return report_store_failure(c, NULL, what);
        }
        free_chain(chain, t.base_gen);
        long long obj_total = count_retained(c->db, d.id);
        okd_progress("Staging objects", 35, 0, obj_total, "Staging %lld object(s) to store %.8s", obj_total, new_id);
        sqlite3_stmt *q = db_prep(c, OKD_Q_RETAINED);
        if (!q) return -1;
        sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
        int fail = 0, row = 0;
        long long obj_done = 0;
        while (!fail && (row = db_row(c, q, "entries")) == 1) {
            if (ensure_object(c, newst, srcs, nsrc, (const char *)sqlite3_column_text(q, 0), sqlite3_column_int64(q, 1),
                              &objs))
                fail = 1;
            obj_done++;
            if (obj_total > 0) {
                int pct = 35 + (int)((45 * obj_done) / obj_total);
                okd_progress("Staging objects", pct, obj_done, obj_total,
                             "Staged %lld/%lld objects to store %.8s", obj_done, obj_total, new_id);
            }
        }
        sqlite3_finalize(q);
        if (row < 0) {
            /* a live-object list cut short must never be staged as complete */
            okd_err dbe = c->err;
            return okd_fail(&c->err, dbe.code, "staging stopped, transition %s stays frozen: %s", t.id, dbe.msg);
        }
        if (fail) {
            /* keep a full disk (no_space) or I/O failure recognisable; only a missing verified
             * source is "unprovable" */
            char what[96];
            snprintf(what, sizeof what, "staging failed, transition %s stays frozen", t.id);
            return report_store_failure(c, "unprovable", what);
        }
        /* verify the staged copy before it may count toward R */
        if (load_chain(newst, d.id, t.base_gen, t.base_hash, &chain, &c->err)) return -1;
        free_chain(chain, t.base_gen);
        jw_int(&c->out, "records_staged", recs);
        jw_int(&c->out, "objects_staged", objs);
        okd_crashpoint("rebalance_after_stage");
        if (set_phase(c, t.id, "staged", NULL, NULL)) return -1;
        snprintf(t.phase, sizeof t.phase, "staged");
    }

    /* 3. cutover decision: from here on we only roll forward */
    {
        okd_record draft, rec;
        memset(&draft, 0, sizeof draft);
        if (okd_random_id(draft.txid, &c->err)) return -1;
        memcpy(draft.catalog_id, c->catalog_id, sizeof draft.catalog_id);
        memcpy(draft.dir_id, d.id, sizeof draft.dir_id);
        draft.gen = d.head_gen + 1;
        memcpy(draft.parent, d.head_hash, sizeof draft.parent);
        draft.epoch = d.epoch + 1;
        draft.replicas = d.replicas;
        draft.nstores = d.nmembers;
        for (int i = 0; i < d.nmembers; i++)
            memcpy(draft.stores[i], i == old_pos ? new_id : d.members[i], OKD_ID_HEX + 1);
        strcpy(draft.op, "assign");
        memcpy(draft.old_store, old_id, OKD_ID_HEX + 1);
        memcpy(draft.new_store, new_id, OKD_ID_HEX + 1);
        memcpy(draft.transition, t.id, OKD_ID_HEX + 1);
        draft.time = okd_now();
        if (seal_record(c, &draft, &rec)) return -1;
        if (db_begin(c)) { record_free(&rec); return -1; }
        sqlite3_stmt *st = db_prep(c, "INSERT INTO pending(dir_id,txid,generation,record,record_hash,created_at) VALUES(?,?,?,?,?,?)");
        int rc = SQLITE_ERROR;
        if (st) {
            sqlite3_bind_text(st, 1, d.id, -1, SQLITE_TRANSIENT);
            sqlite3_bind_text(st, 2, rec.txid, -1, SQLITE_TRANSIENT);
            sqlite3_bind_int64(st, 3, rec.gen);
            sqlite3_bind_text(st, 4, rec.raw, (int)rec.rawlen, SQLITE_TRANSIENT);
            sqlite3_bind_text(st, 5, rec.hash, -1, SQLITE_TRANSIENT);
            sqlite3_bind_int64(st, 6, okd_now());
            rc = sqlite3_step(st);
            sqlite3_finalize(st);
        }
        st = rc == SQLITE_DONE ? db_prep(c, "UPDATE transitions SET phase='cutover', old_available=? WHERE id=?") : NULL;
        if (st) {
            sqlite3_bind_int(st, 1, old_avail);
            sqlite3_bind_text(st, 2, t.id, -1, SQLITE_TRANSIENT);
            rc = sqlite3_step(st);
            sqlite3_finalize(st);
        } else if (rc == SQLITE_DONE) rc = SQLITE_ERROR;
        record_free(&rec);
        if (rc != SQLITE_DONE) return db_step_failed(c, rc, "record cutover decision failed"); /* keeps no_space */
        if (db_commit(c)) return -1;
        okd_crashpoint("rebalance_after_decision");
        if (reload_dir(c, &d)) return -1;
        snprintf(t.phase, sizeof t.phase, "cutover");
    }

cutover:
    okd_progress("Switching assignment", 85, 0, 0, "Publishing new replica assignment");
    /* roll forward: publish the assignment to the new set (survivors first), then fence old */
    /* an unreadable directory row is never "no pending cutover": that would mark the transition
     * done without publishing the decided assignment */
    if (!d.has_pending && reload_dir(c, &d)) return -1;
    if (d.has_pending) {
        okd_record rec;
        int lr = load_pending_record(c, d.id, &rec);
        if (lr <= 0) return lr < 0 ? -1 : okd_fail(&c->err, "internal", "pending decision missing");
        okd_store *tg[OKD_MAX_R];
        if (load_member_stores(c, rec.stores, rec.nstores, tg, 1, 1)) {
            record_free(&rec);
            jw_str(&c->out, "transition", t.id);
            return okd_fail(&c->err, "in_doubt", "cutover decided; new set incomplete, rerun rebalance: %s", c->err.msg);
        }
        /* the retiring store learns about its replacement first (best effort): a DB-less rebuild
         * from it alone then sees an assignment that excludes it and reports latest-unknown */
        okd_store *op = ctx_store(c, rec.old_store);
        if (op && op->path && (op->fd >= 0 || store_open(op, c->catalog_id, 1) == 0)) {
            okd_err e = {{0}, {0}};
            okd_record prev;
            if (store_lock(op, 1, &e) == 0 && store_read_commit(op, d.id, rec.gen - 1, &prev, &e) == 1) {
                if (!strcmp(prev.hash, rec.parent)) {
                    char rel[256];
                    commit_rel(d.id, rec.gen, rel);
                    if (store_publish(op, rel, rec.raw, rec.rawlen, &e) < 0)
                        ctx_warn(c, "old_store_not_updated", "old store %s: %s", op->id, e.msg);
                    else
                        okd_crashpoint("rebalance_after_old_record");
                }
                record_free(&prev);
            }
        }
        /* order targets: survivors (members of the previous set) first, the new store last */
        okd_store *ord[OKD_MAX_R];
        int no = 0;
        for (int i = 0; i < rec.nstores; i++)
            if (strcmp(rec.stores[i], rec.new_store)) ord[no++] = tg[i];
        for (int i = 0; i < rec.nstores; i++)
            if (!strcmp(rec.stores[i], rec.new_store)) ord[no++] = tg[i];
        int rc = finish_publication(c, &rec, ord, no);
        record_free(&rec);
        if (rc) { jw_str(&c->out, "transition", t.id); return -1; }
        if (reload_dir(c, &d)) return -1;
    }
    okd_crashpoint("rebalance_after_publish");
    okd_progress("Fencing retired store", 93, 0, 0, "Fencing retired store %.8s", t.old_store);
    /* fence the retired store when reachable: assignment record + retirement fence */
    okd_store *oldp = ctx_store(c, t.old_store);
    int fenced = 0, old_online = 0;
    if (oldp && oldp->path && (oldp->fd >= 0 || store_open(oldp, c->catalog_id, 1) == 0)) {
        old_online = 1;
        okd_err e = {{0}, {0}};
        okd_record head;
        if (store_lock(oldp, 1, &e) == 0) {
            okd_store *src = NULL, *mem[OKD_MAX_R] = {0};
            load_member_stores(c, d.members, d.nmembers, mem, 1, 0);
            c->err.code[0] = 0;
            for (int i = 0; i < d.nmembers && !src; i++) {
                okd_store *m = ctx_store(c, d.members[i]);
                if (m && m->fd >= 0) src = m;
            }
            if (src && store_read_commit(src, d.id, d.head_gen, &head, &e) == 1) {
                char rel[256];
                commit_rel(d.id, d.head_gen, rel);
                okd_record prev;
                int prc = store_read_commit(oldp, d.id, d.head_gen - 1, &prev, &e);
                if (prc == 1 && !strcmp(prev.hash, head.parent) &&
                    store_publish(oldp, rel, head.raw, head.rawlen, &e) >= 0 &&
                    write_retired_fence(c, oldp, d.id, d.epoch, d.head_gen, t.id, &e) == 0)
                    fenced = 1;
                if (prc == 1) record_free(&prev);
                record_free(&head);
            }
        }
        if (!fenced) ctx_warn(c, "old_store_not_fenced", "old store %s could not be fenced: %s", t.old_store, e.msg);
    }
    if (fenced) {
        /* The assignment is committed; only the bookkeeping of the (durable, on-store) fence is
         * left. If it cannot be recorded the row stays unfenced: check reports it and repair
         * re-fences idempotently. Reported, never silently assumed. */
        sqlite3_stmt *u = db_prep(c, "UPDATE retired SET fenced=1 WHERE dir_id=? AND store_id=? AND epoch=?");
        int urc = SQLITE_ERROR;
        okd_err ue = {{0}, {0}};
        if (u) {
            sqlite3_bind_text(u, 1, d.id, -1, SQLITE_TRANSIENT);
            sqlite3_bind_text(u, 2, t.old_store, -1, SQLITE_TRANSIENT);
            sqlite3_bind_int64(u, 3, d.epoch);
            urc = sqlite3_step(u);
            if (urc != SQLITE_DONE) db_fail(&ue, c->db, urc, "database", NULL);
            sqlite3_finalize(u);
        } else {
            ue = c->err;
            c->err.code[0] = 0;
        }
        if (urc != SQLITE_DONE)
            ctx_warn(c, "retired_fence_not_recorded", "old store %s is fenced but the catalog could not record it (%s);"
                     " run repair", t.old_store, ue.msg);
    } else if (!old_online) {
        ctx_warn(c, "old_store_unfenced", "retired store %s is absent; run repair when it returns", t.old_store);
    }
    for (int i = 0; i < d.nmembers; i++) remove_freeze(ctx_store(c, d.members[i]), d.id);
    if (set_phase(c, t.id, "done", d.id, "ok")) return -1;
    jw_str(&c->out, "id", d.id);
    jw_str(&c->out, "transition", t.id);
    jw_int(&c->out, "generation", d.head_gen);
    jw_int(&c->out, "epoch", d.epoch);
    jw_arr(&c->out, "stores");
    for (int i = 0; i < d.nmembers; i++) jw_str(&c->out, NULL, d.members[i]);
    jw_end_arr(&c->out);
    jw_bool(&c->out, "old_store_fenced", fenced);
    okd_progress("Finalizing", 100, 0, 0, "Rebalance complete");
    return 0;
}

/* ---------------- cleanup: plan (dry run) and apply (revalidated, trash first) ---------------- */

/*
 * Cleanup never derives "garbage" from the index alone. Under the state lock and every store lock
 * the gate proves, for plan and again for apply:
 *   - PRAGMA integrity_check is ok and no index row belongs to a missing directory row;
 *   - every member of every directory holds the complete hash-verified chain up to the head, and
 *     no registered store holds a generation beyond it (gap-robust: the commit names are listed);
 *   - folding that chain into an empty index yields exactly the catalog's rows for the directory.
 * The keep-set of each store is then built from the verified replay (live objects of the
 * directories it is a member of), never from SQL alone. A retired store releases a directory's
 * objects only while it still carries a valid retirement fence for its recorded retirement.
 */
typedef struct {
    char store[OKD_ID_HEX + 1];
    long long epoch, gen;
    char hash[OKD_SHA_HEX + 1];
} cl_ret;

typedef struct {
    char id[OKD_ID_HEX + 1];
    long long head_gen;
    int nmembers;
    char members[OKD_MAX_R][OKD_ID_HEX + 1];
    strset live;   /* live objects of the verified replay */
    strset hist;   /* every object any verified record references */
    cl_ret *ret;
    int nret;
} cl_dir;

typedef struct {
    cl_dir *v;
    size_t n;
    strset proved_ids;
    strset unknown_refs; /* objects referenced by directories without a proved view, from
                          * every store's history and prepares (kept on every store) */
    strset affected;     /* stores that hold or are assigned data of such a directory */
} cl_proof;

static void cl_free(cl_proof *p) {
    for (size_t i = 0; i < p->n; i++) {
        ss_free(&p->v[i].live);
        ss_free(&p->v[i].hist);
        free(p->v[i].ret);
    }
    free(p->v);
    ss_free(&p->proved_ids);
    ss_free(&p->unknown_refs);
    ss_free(&p->affected);
    memset(p, 0, sizeof *p);
}

static cl_dir *cl_find(cl_proof *p, const char *id) {
    for (size_t i = 0; i < p->n; i++)
        if (!strcmp(p->v[i].id, id)) return &p->v[i];
    return NULL;
}

static int cl_is_member(const cl_dir *cd, const char *sid) {
    for (int i = 0; i < cd->nmembers; i++)
        if (!strcmp(cd->members[i], sid)) return 1;
    return 0;
}

/* Build the verified view of one directory: every member's chain, the replay, the agreement. */
static int cl_prove_dir(okd_ctx *c, okd_dir *d, cl_dir *out) {
    memset(out, 0, sizeof *out);
    snprintf(out->id, sizeof out->id, "%s", d->id);
    out->head_gen = d->head_gen;
    if (d->head_gen < 1) return okd_fail(&c->err, "refused", "cleanup refused: directory %s has no verified history", d->id);
    okd_record *chain = NULL;
    for (int m = 0; m < d->nmembers; m++) {
        okd_store *s = ctx_store(c, d->members[m]);
        if (!s && !strcmp(d->trash_id, OKD_PURGED_DIR)) continue; /* historical assignment */
        okd_record *mc = NULL;
        okd_err e = {{0}, {0}};
        if (!s || !s->online || load_chain(s, d->id, d->head_gen, d->head_hash, &mc, &e)) {
            free_chain(chain, d->head_gen);
            return okd_fail(&c->err, "refused",
                            "cleanup refused: member %s of %s does not hold the complete verified history (%s); run repair",
                            d->members[m], d->id, s && s->online ? e.msg : "offline");
        }
        if (!chain) chain = mc;
        else free_chain(mc, d->head_gen);
    }
    if (!chain) return okd_fail(&c->err, "refused", "cleanup refused: directory %s has no members", d->id);
    sqlite3 *mem = NULL;
    okd_err fe = {{0}, {0}};
    if (proof_fold(chain, d->head_gen, &mem, &fe)) {
        free_chain(chain, d->head_gen);
        return okd_fail(&c->err, "refused", "cleanup refused: %s", fe.msg);
    }
    okd_dirsum a, b;
    int rc = 0;
    /* a bin item or directory purged in the catalog only keeps its payload until the purge is in the history: a
     * rebuild from the stores alone still lists it */
    sqlite3_stmt *hq = NULL;
    int hs = sqlite3_prepare_v2(mem, OKD_Q_RETAINED, -1, &hq, NULL);
    if (hs == SQLITE_OK) hs = sqlite3_bind_text(hq, 1, d->id, -1, SQLITE_TRANSIENT);
    if (hs == SQLITE_OK)
        while ((hs = sqlite3_step(hq)) == SQLITE_ROW) ss_add(&out->live, (const char *)sqlite3_column_text(hq, 0));
    sqlite3_finalize(hq);
    if (hs != SQLITE_DONE)
        rc = okd_fail(&c->err, "refused", "cleanup refused: replay of %s unreadable", d->id);
    else if (proof_apply_detached(c->db, d->id, mem, NULL, &fe))
        rc = okd_fail(&c->err, fe.code, "cleanup refused: %s", fe.msg);
    else if (proof_db_sum(c->db, d->id, &a, &fe)) /* the catalog's own read error keeps its code */
        rc = okd_fail(&c->err, strcmp(fe.code, "corrupt") ? fe.code : "refused", "cleanup refused: %s", fe.msg);
    else if (proof_db_sum(mem, d->id, &b, &fe))
        rc = okd_fail(&c->err, "refused", "cleanup refused: %s", fe.msg);
    else if (!proof_sum_equal(&a, &b))
        rc = okd_fail(&c->err, "corrupt",
                      "cleanup refused: the catalog index of directory %s disagrees with its verified on-store history "
                      "(missing, extra or stale rows); run check, then rebuild from all stores and promote",
                      d->id);
    if (!rc && okd_failpoint("cleanup_replay"))
        rc = okd_fail(&c->err, "refused", "cleanup refused: injected failure reading the replay of %s", d->id);
    static const char *QS[3] = {"SELECT store_id FROM members WHERE dir_id=? ORDER BY pos",
                                OKD_Q_RETAINED, /* live files and the bin keep their payload */
                                "SELECT store_id, epoch, generation FROM retired WHERE dir_id=?"};
    for (int k = 0; k < 3 && !rc; k++) {
        sqlite3_stmt *q = NULL;
        int step = SQLITE_ERROR;
        if (sqlite3_prepare_v2(mem, QS[k], -1, &q, NULL) == SQLITE_OK &&
            sqlite3_bind_text(q, 1, d->id, -1, SQLITE_TRANSIENT) == SQLITE_OK) {
            while ((step = sqlite3_step(q)) == SQLITE_ROW) {
                if (k == 0) {
                    if (out->nmembers >= OKD_MAX_R) { step = SQLITE_ERROR; break; }
                    snprintf(out->members[out->nmembers++], OKD_ID_HEX + 1, "%s", (const char *)sqlite3_column_text(q, 0));
                } else if (k == 1) {
                    ss_add(&out->live, (const char *)sqlite3_column_text(q, 0));
                } else {
                    out->ret = realloc(out->ret, (size_t)(out->nret + 1) * sizeof *out->ret);
                    cl_ret *r = &out->ret[out->nret++];
                    snprintf(r->store, sizeof r->store, "%s", (const char *)sqlite3_column_text(q, 0));
                    r->epoch = sqlite3_column_int64(q, 1);
                    r->gen = sqlite3_column_int64(q, 2);
                    snprintf(r->hash, sizeof r->hash, "%s", r->gen >= 1 && r->gen <= d->head_gen ? chain[r->gen - 1].hash : "");
                }
            }
        }
        sqlite3_finalize(q);
        /* a replay that cannot be read is never an empty keep-set */
        if (step != SQLITE_DONE) rc = okd_fail(&c->err, "refused", "cleanup refused: replay of %s unreadable", d->id);
    }
    if (!rc && out->nmembers == 0) rc = okd_fail(&c->err, "refused", "cleanup refused: replay of %s has no members", d->id);
    for (long long g = 1; g <= d->head_gen && !rc; g++)
        if (chain[g - 1].object[0]) ss_add(&out->hist, chain[g - 1].object);
    sqlite3_close(mem);
    free_chain(chain, d->head_gen);
    return rc;
}

static int list_names(okd_store *s, const char *rel, strset *out, int *exists);

/* Directories found on any store (dirs/ or catalog hints) that this catalog does not know: every
 * object referenced by any store's copy of their history, and every payload of their prepare
 * records, is kept on every store. A local history may lack its tail (the payload of the last
 * commit can still be here), so histories are reconciled across all stores. Any unreadable or
 * gapped history, or an unknown directory with no history on any store, refuses cleanup. */
static int cl_unknown_refs(okd_ctx *c, strset *known, strset *detached, strset *out, strset *affected) {
    strset unk = {0};
    int rc = 0, exists = 0;
    for (int i = 0; i < c->nstores && !rc; i++) {
        okd_store *s = &c->stores[i];
        strset names = {0};
        if (list_names(s, "dirs", &names, &exists)) rc = -1;
        for (size_t k = 0; k < names.n; k++)
            if (is_hex_id(names.v[k], OKD_ID_HEX) && !ss_has(known, names.v[k])) ss_add(&unk, names.v[k]);
        ss_free(&names);
        if (!rc && list_names(s, "catalog", &names, &exists)) rc = -1;
        for (size_t k = 0; k < names.n; k++) {
            const char *n = names.v[k];
            char id[OKD_ID_HEX + 1];
            if (strlen(n) != OKD_ID_HEX + 5 || strcmp(n + OKD_ID_HEX, ".json")) continue;
            memcpy(id, n, OKD_ID_HEX);
            id[OKD_ID_HEX] = 0;
            /* Catalog hints are broadcast, even to stores that never held the directory.
             * An expected hint for a detached purge is not evidence of a local copy. */
            if (is_hex_id(id, OKD_ID_HEX) && !ss_has(known, id) && !ss_has(detached, id)) ss_add(&unk, id);
        }
        ss_free(&names);
    }
    if (rc) {
        ss_free(&unk);
        return okd_fail(&c->err, "refused", "cleanup refused: a store's directory or hint list could not be read");
    }
    const char *prev = NULL;
    if (unk.n) ss_has(&unk, ""); /* sorts */
    for (size_t u = 0; u < unk.n && !rc; u++) {
        const char *did = unk.v[u];
        if (prev && !strcmp(prev, did)) continue;
        prev = did;
        long long records = 0;
        for (int i = 0; i < c->nstores && !rc; i++) {
            okd_store *s = &c->stores[i];
            char rel[256], hrel[256];
            snprintf(rel, sizeof rel, "dirs/%s", did);
            snprintf(hrel, sizeof hrel, "catalog/%s.json", did);
            int pa = proof_probe(s, rel), pb = proof_probe(s, hrel);
            if (pa < 0 || pb < 0) { rc = -1; break; }
            if (pa || (pb && !ss_has(detached, did))) ss_add(affected, s->id);
            strset cn = {0};
            snprintf(rel, sizeof rel, "dirs/%s/commits", did);
            if (list_names(s, rel, &cn, &exists)) rc = -1;
            long long maxg = 0;
            for (size_t p = 0; p < cn.n && !rc; p++) {
                const char *nm = cn.v[p];
                char *endp;
                errno = 0;
                long long g = strtoll(nm, &endp, 10);
                if (errno || strlen(nm) != 25 || endp != nm + 20 || strcmp(endp, ".json") || g < 1) rc = -1;
                else if (g > maxg) maxg = g;
            }
            if (!rc && (long long)cn.n != maxg) rc = -1; /* gap */
            for (long long g = 1; g <= maxg && !rc; g++) {
                okd_record r;
                okd_err e;
                if (store_read_commit(s, did, g, &r, &e) != 1) { rc = -1; break; }
                if (r.object[0]) ss_add(out, r.object);
                for (int k = 0; k < r.nstores; k++) ss_add(affected, r.stores[k]);
                record_free(&r);
            }
            ss_free(&cn);
            records += maxg;
            strset pn = {0};
            snprintf(rel, sizeof rel, "dirs/%s/prepare", did);
            if (!rc && list_names(s, rel, &pn, &exists)) rc = -1;
            for (size_t p = 0; p < pn.n && !rc; p++) {
                char prel[PATH_MAX];
                snprintf(prel, sizeof prel, "%s/%s", rel, pn.v[p]);
                okd_buf b;
                buf_init(&b);
                okd_err e;
                long long base = -1;
                jnode *j = NULL;
                if (read_file_at(s->fd, prel, 65536, &b, &e) == 1) {
                    j = json_parse(b.p, b.len, NULL);
                    if (jint(j, "base_generation", &base)) base = -1;
                }
                const char *obj = jstr(j, "object");
                if (base < 0 || !obj) rc = -1;
                else if (*obj) ss_add(out, obj);
                json_free(j);
                buf_free(&b);
            }
            ss_free(&pn);
        }
        if (!rc && records == 0) {
            okd_fail(&c->err, "refused",
                     "cleanup refused: directory %s is unknown to this catalog and no store holds its history "
                     "(lost history or an older catalog); its objects cannot be attributed", did);
            ss_free(&unk);
            return -1;
        }
        if (rc) {
            okd_fail(&c->err, "refused",
                     "cleanup refused: the history of unknown directory %s is incomplete or unreadable on a store", did);
            ss_free(&unk);
            return -1;
        }
    }
    ss_free(&unk);
    return 0;
}

/* The receipt covers retired rows. Without a current member's verified chain,
 * don't authorize release on a retiree even if its local tree/fence has vanished. */
static int cl_keep_detached_retirees(okd_ctx *c, const char *did, strset *affected) {
    sqlite3_stmt *st = db_prep(c, "SELECT DISTINCT store_id FROM retired WHERE dir_id=?");
    if (!st) return -1;
    int rc = sqlite3_bind_text(st, 1, did, -1, SQLITE_STATIC);
    if (rc != SQLITE_OK) db_fail(&c->err, c->db, rc, "read detached purge retirements", did);
    else {
        while ((rc = db_row(c, st, "detached purge retirements")) == 1) {
            const char *sid = (const char *)sqlite3_column_text(st, 0);
            if (ctx_store(c, sid)) ss_add(affected, sid);
        }
    }
    sqlite3_finalize(st);
    return rc ? -1 : 0;
}

static int cleanup_gate(okd_ctx *c, cl_proof *pf, const char *phase, int pct_start, int pct_end) {
    memset(pf, 0, sizeof *pf);
    okd_progress(phase, pct_start, 0, 0, "Checking catalog state and integrity");
    if (strcmp(c->kind, "authoritative")) return okd_fail(&c->err, "read_only", "cleanup requires an authoritative catalog");
    sqlite3_stmt *q = db_prep(c, "SELECT (SELECT COUNT(*) FROM dirs WHERE state<>'ok'), (SELECT COUNT(*) FROM pending),"
                                 " (SELECT COUNT(*) FROM transitions WHERE phase IN ('frozen','staged','cutover'))");
    if (!q) return -1;
    long long bad = 0, pend = 0, tr = 0;
    int row = db_row(c, q, "cleanup gate counts");
    if (row == 1) {
        bad = sqlite3_column_int64(q, 0);
        pend = sqlite3_column_int64(q, 1);
        tr = sqlite3_column_int64(q, 2);
    }
    sqlite3_finalize(q);
    if (row < 0) return -1; /* the actual read error (io_error / corrupt / locked) */
    if (row == 0) return okd_fail(&c->err, "refused", "cleanup refused: catalog state unreadable");
    if (bad || pend || tr)
        return okd_fail(&c->err, "refused", "cleanup refused: %lld non-ok dirs, %lld in-doubt, %lld active rebalances",
                        bad, pend, tr);
    /* the index must be structurally sound (integrity_check compares every table with its
     * indexes; quick_check does not) and hold no rows of a lost directory row */
    char integ[256];
    int ir = proof_db_integrity(c->db, integ, sizeof integ);
    if (ir == -2) /* the check could not run: the read error itself, not a verdict */
        return db_os_error(c->db) ? okd_fail(&c->err, "io_error", "cleanup: %s", integ)
                                  : db_fail(&c->err, c->db, sqlite3_extended_errcode(c->db), "cleanup: integrity_check", NULL);
    if (ir) return okd_fail(&c->err, "refused", "cleanup refused: catalog database failed integrity_check: %s", integ);
    long long orphans = proof_orphan_rows(c->db, NULL, 0);
    if (orphans < 0) return db_fail(&c->err, c->db, sqlite3_extended_errcode(c->db), "cleanup: orphan-row scan", NULL);
    if (orphans != 0) return okd_fail(&c->err, "refused", "cleanup refused: index rows reference a missing directory row");
    /* every store online and locked before anything is decided */
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (!s->path || store_open(s, c->catalog_id, 1) != 0)
            return okd_fail(&c->err, "refused", "cleanup refused: store %s is unavailable (partial view)", s->id);
        if (store_lock(s, 1, &c->err)) return -1;
    }
    /* the on-store heads must match this catalog: an older or cloned catalog must never trash
     * objects that a newer catalog committed */
    strset ids = {0}, detached = {0};
    if (list_dir_ids(c, &ids)) return -1;
    /* a directory dropped with dir-forget left its broadcast hints behind, like a detached purge:
     * the hint alone is not an unknown directory (its history on a store still is) */
    if (proof_forgotten_each(c->db, &c->err, add_forgotten, &detached)) {
        ss_free(&ids);
        ss_free(&detached);
        return -1;
    }
    int rc = 0;
    for (size_t k = 0; k < ids.n && !rc; k++) {
        if (ids.n > 0) {
            int pct = pct_start + (int)(((long long)(pct_end - pct_start) * (long long)(k + 1)) / (long long)ids.n);
            okd_progress(phase, pct, (long long)(k + 1), (long long)ids.n,
                         "Verifying directory %zu/%zu", k + 1, ids.n);
        }
        okd_dir d;
        int dl = dir_load(c, ids.v[k], &d);
        if (dl < 0) { rc = -1; break; } /* the read error itself */
        if (dl != 1) {
            rc = okd_fail(&c->err, "refused", "cleanup refused: directory row %s unreadable", ids.v[k]);
            break;
        }
        char rel[256];
        for (int i = 0; i < c->nstores && !rc; i++) {
            okd_store *s = &c->stores[i];
            snprintf(rel, sizeof rel, "dirs/%s", d.id);
            if (!store_exists(s, rel)) {
                if (is_member(&d, s->id))
                    rc = okd_fail(&c->err, "refused", "cleanup refused: member %s lacks directory %s (run repair)", s->id, d.id);
                continue;
            }
            long long nw = 0;
            int nr = proof_store_newer(c, &d, s, &nw);
            if (nr == 1) {
                rc = okd_fail(&c->err, "conflict", "cleanup refused: store %s holds generation %lld of %s unknown to this catalog",
                              s->id, nw, d.id);
                break;
            }
            if (nr < 0) {
                rc = okd_fail(&c->err, "refused", "cleanup refused: cannot list the history of %s on store %s", d.id, s->id);
                break;
            }
            okd_err e = {{0}, {0}};
            if (is_member(&d, s->id)) {
                if (verify_member_fence(c, &d, s, &e))
                    rc = okd_fail(&c->err, "refused", "cleanup refused: %s", e.msg);
            } else {
                snprintf(rel, sizeof rel, "dirs/%s/freeze.json", d.id);
                okd_buf b;
                buf_init(&b);
                if (store_exists(s, rel)) {
                    char tphase[24] = "";
                    int found = 0;
                    if (read_file_at(s->fd, rel, 4096, &b, &e) == 1) {
                        jnode *j = json_parse(b.p, b.len, NULL);
                        const char *tid = jstr(j, "transition");
                        found = tid ? transition_phase(c, tid, tphase) : 0;
                        json_free(j);
                    }
                    if (found < 0) rc = -1; /* the read error itself */
                    else if (found != 1 || (strcmp(tphase, "done") && strcmp(tphase, "aborted")))
                        rc = okd_fail(&c->err, "refused", "cleanup refused: store %s has an unmatched rebalance freeze", s->id);
                }
                buf_free(&b);
            }
        }
        if (rc) break;
        /* Scan any remaining copies as unknown. Protect retired stores whose objects
         * can outlive their copy; an expected broadcast hint alone is harmless. */
        int dp = proof_detached_purge(c, &d);
        if (dp < 0) { rc = -1; break; }
        if (dp) {
            rc = cl_keep_detached_retirees(c, d.id, &pf->affected);
            ss_add(&detached, d.id);
            continue;
        }
        /* the verified view of the directory: complete chains, replay, agreement with the index */
        pf->v = realloc(pf->v, (pf->n + 1) * sizeof *pf->v);
        rc = cl_prove_dir(c, &d, &pf->v[pf->n]);
        pf->n++;
        if (!rc) ss_add(&pf->proved_ids, d.id);
    }
    if (!rc) rc = cl_unknown_refs(c, &pf->proved_ids, &detached, &pf->unknown_refs, &pf->affected);
    ss_free(&detached);
    ss_free(&ids);
    if (rc) cl_free(pf);
    return rc;
}

/* 0 ok, -1 the catalog could not be read completely (c->err set): a partial fingerprint could
 * match a plan taken from an equally partial read, so it is never computed. */
static int fingerprint(okd_ctx *c, char out[OKD_SHA_HEX + 1]) {
    okd_sha h;
    sha_init(&h);
    int row;
    sqlite3_stmt *q = db_prep(c, "SELECT dir_id, head_gen, head_hash, epoch, state FROM dirs ORDER BY dir_id");
    if (!q) return -1;
    while ((row = db_row(c, q, "dirs")) == 1) {
        char line[256];
        snprintf(line, sizeof line, "d:%s:%lld:%s:%lld:%s;", sqlite3_column_text(q, 0), sqlite3_column_int64(q, 1),
                 sqlite3_column_text(q, 2), sqlite3_column_int64(q, 3), sqlite3_column_text(q, 4));
        sha_update(&h, line, strlen(line));
    }
    sqlite3_finalize(q);
    if (row < 0) return -1;
    q = db_prep(c, "SELECT store_id, IFNULL(path,'') FROM stores ORDER BY store_id");
    if (!q) return -1;
    while ((row = db_row(c, q, "stores")) == 1) {
        okd_buf b;
        buf_init(&b);
        buf_printf(&b, "s:%s:%s;", sqlite3_column_text(q, 0), sqlite3_column_text(q, 1));
        sha_update(&h, b.p, b.len);
        buf_free(&b);
    }
    sqlite3_finalize(q);
    if (row < 0) return -1;
    sha_final_hex(&h, out);
    return 0;
}

/* Read all entry names of a directory under the store. Returns 0 ok (also when it does not exist:
 * *exists=0), -1 on any enumeration error (open, fdopendir or readdir). */
static int list_names(okd_store *s, const char *rel, strset *out, int *exists) {
    *exists = 0;
    int fd = openat(s->fd, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return errno == ENOENT ? 0 : -1;
    DIR *dh = fdopendir(fd);
    if (!dh) { close(fd); return -1; }
    *exists = 1;
    for (;;) {
        errno = 0;
        struct dirent *de = readdir(dh);
        if (!de) break;
        if (strcmp(de->d_name, ".") && strcmp(de->d_name, "..")) ss_add(out, de->d_name);
    }
    int err = errno;
    closedir(dh);
    return err ? -1 : 0;
}

/* Objects that must be kept on store s. Any incomplete scan returns -1 ("refused"): cleanup must
 * never classify data as garbage from a partial view. */
static int collect_refs(okd_ctx *c, okd_store *s, strset *refs, strset *dir_ids, okd_jw *notes, cl_proof *pf) {
    int incomplete = okd_failpoint("refs_scan");
    /* 1. live entries (from the verified replay) of directories this store is a member of.
     * Directories whose data on this store may be released: those, and directories it was retired
     * from that still carry a valid retirement fence for the recorded retirement. Every other
     * directory found on the store (unknown, unfenced or rolled-back retiree, staged leftovers)
     * keeps every object its records reference. */
    strset releasable = {0};
    for (size_t i = 0; i < pf->unknown_refs.n; i++) ss_add(refs, pf->unknown_refs.v[i]);
    for (size_t k = 0; k < pf->n && !incomplete; k++) {
        cl_dir *cd = &pf->v[k];
        if (cl_is_member(cd, s->id)) {
            for (size_t i = 0; i < cd->live.n; i++) ss_add(refs, cd->live.v[i]);
            ss_add(&releasable, cd->id);
            continue;
        }
        cl_ret *latest = NULL;
        for (int i = 0; i < cd->nret; i++)
            if (!strcmp(cd->ret[i].store, s->id) && (!latest || cd->ret[i].epoch > latest->epoch)) latest = &cd->ret[i];
        int fv = latest ? proof_retired_fence_ok(c, s, cd->id, latest->epoch, latest->gen, latest->hash[0] ? latest->hash : NULL)
                        : 0;
        if (fv == 1) {
            ss_add(&releasable, cd->id);
            continue;
        }
        char drel[128];
        snprintf(drel, sizeof drel, "dirs/%s", cd->id);
        if (!latest && !store_exists(s, drel)) continue; /* this store never held the directory */
        /* not releasable (unfenced or rolled-back retiree, staged leftovers): keep everything the
         * verified history references; the local scan below adds what this store's copy references */
        for (size_t i = 0; i < cd->hist.n; i++) ss_add(refs, cd->hist.v[i]);
        if (latest && notes) {
            jw_obj(notes, NULL);
            jw_str(notes, "store", s->id);
            jw_str(notes, "dir_id", cd->id);
            jw_str(notes, "note", fv == 0 ? "retired store lost its retirement fence: its objects are kept (run repair)"
                                          : "retirement fence unreadable: its objects are kept");
            jw_end_obj(notes);
        }
    }

    strset dnames = {0};
    int exists = 0;
    if (list_names(s, "dirs", &dnames, &exists)) incomplete = 1;
    for (size_t k = 0; k < dnames.n && !incomplete; k++) {
        const char *did = dnames.v[k];
        if (!is_hex_id(did, OKD_ID_HEX)) continue;
        int known = ss_has(dir_ids, did);
        long long hg = -1; /* unknown directory: every prepare counts as undecided */
        cl_dir *cd = known ? cl_find(pf, did) : NULL;
        if (known && !cd) { incomplete = 1; break; }
        if (cd) hg = cd->head_gen;
        char rel[256];
        /* 2. payloads of prepares this catalog has not seen decided (maybe in doubt elsewhere) */
        strset pnames = {0};
        snprintf(rel, sizeof rel, "dirs/%s/prepare", did);
        if (list_names(s, rel, &pnames, &exists)) incomplete = 1;
        for (size_t p = 0; p < pnames.n && !incomplete; p++) {
            char prel[PATH_MAX];
            snprintf(prel, sizeof prel, "%s/%s", rel, pnames.v[p]);
            okd_buf b;
            buf_init(&b);
            okd_err e;
            long long base = -1;
            jnode *j = NULL;
            if (read_file_at(s->fd, prel, 65536, &b, &e) == 1) {
                j = json_parse(b.p, b.len, NULL);
                if (jint(j, "base_generation", &base)) base = -1;
            }
            const char *obj = jstr(j, "object");
            if (base < 0 || !obj) incomplete = 1;
            else if ((hg < 0 || base >= hg) && *obj) ss_add(refs, obj);
            json_free(j);
            buf_free(&b);
        }
        ss_free(&pnames);
        if (incomplete || (known && ss_has(&releasable, did))) continue;
        /* 3. non-releasable directory: keep everything its whole history references. The history
         * must be contiguous 1..max; a gap or unreadable record means the scan is incomplete. */
        if (notes && !known) {
            jw_obj(notes, NULL);
            jw_str(notes, "store", s->id);
            jw_str(notes, "dir_id", did);
            jw_str(notes, "note", "unknown directory: its objects are kept");
            jw_end_obj(notes);
        }
        strset cnames = {0};
        snprintf(rel, sizeof rel, "dirs/%s/commits", did);
        if (list_names(s, rel, &cnames, &exists)) incomplete = 1;
        long long maxg = 0;
        for (size_t p = 0; p < cnames.n; p++) {
            const char *nm = cnames.v[p];
            char *endp;
            long long g = strtoll(nm, &endp, 10);
            if (strlen(nm) != 25 || endp != nm + 20 || strcmp(endp, ".json") || g < 1) { incomplete = 1; break; }
            if (g > maxg) maxg = g;
        }
        if (!incomplete && (long long)cnames.n != maxg) incomplete = 1; /* gap in the history */
        for (long long g = 1; g <= maxg && !incomplete; g++) {
            okd_record r;
            okd_err e;
            if (store_read_commit(s, did, g, &r, &e) != 1) { incomplete = 1; break; }
            if (r.object[0]) ss_add(refs, r.object);
            record_free(&r);
        }
        ss_free(&cnames);
    }
    ss_free(&dnames);
    ss_free(&releasable);
    if (incomplete)
        return okd_fail(&c->err, "refused",
                        "cleanup refused: reference scan of store %s is incomplete (unreadable or missing history,"
                        " prepare records, or enumeration error)", s->id);
    return 0;
}

static void add_item(okd_jw *w, const char *store, const char *kind, const char *rel, int dirfd) {
    struct stat st;
    if (fstatat(dirfd, rel, &st, AT_SYMLINK_NOFOLLOW) != 0) return;
    jw_obj(w, NULL);
    jw_str(w, "store", store);
    jw_str(w, "kind", kind);
    jw_str(w, "path", rel);
    jw_int(w, "size", S_ISDIR(st.st_mode) ? 0 : (long long)st.st_size);
    jw_int(w, "ino", (long long)st.st_ino);
    jw_end_obj(w);
}

/* A copy of an object on store s that s itself does not need (s is not a member of any directory
 * holding it live, e.g. a fenced retiree after a rebalance) may still be the last good copy: the
 * replacement member's copy may be missing or damaged. It is released only when every member of
 * every directory holding the object live has a hash-verified copy (checked now, under the locks).
 * Returns 1 when releasing is safe, 0 when the copy must be kept. Results are cached per store. */
typedef struct {
    strset ok, bad; /* "<store>:<sha>" verified / not verified */
} cl_vcache;

static int cl_release_ok(okd_ctx *c, okd_store *s, cl_proof *pf, cl_vcache *vc, const char *sha) {
    if (!is_hex_id(sha, OKD_SHA_HEX)) return 1;
    for (size_t k = 0; k < pf->n; k++) {
        cl_dir *cd = &pf->v[k];
        if (!ss_has(&cd->live, sha)) continue;
        for (int m = 0; m < cd->nmembers; m++) {
            if (!strcmp(cd->members[m], s->id)) return 0; /* needed here (never released) */
            char key[OKD_ID_HEX + 1 + OKD_SHA_HEX + 1];
            snprintf(key, sizeof key, "%s:%s", cd->members[m], sha);
            if (ss_has(&vc->ok, key)) continue;
            if (ss_has(&vc->bad, key)) return 0;
            okd_store *ms = ctx_store(c, cd->members[m]);
            okd_err e = {{0}, {0}};
            if (!ms || !ms->online || store_verify_object(ms, sha, -1, &e) != 1) {
                ss_add(&vc->bad, key);
                return 0;
            }
            ss_add(&vc->ok, key);
        }
    }
    return 1;
}

static void cl_note_kept(okd_jw *notes, const char *store, const char *path, const char *sha) {
    if (!notes) return;
    jw_obj(notes, NULL);
    jw_str(notes, "store", store);
    jw_str(notes, "path", path);
    jw_str(notes, "object", sha);
    jw_str(notes, "note", "copy of a live object kept: a current member lacks a verified copy (run repair)");
    jw_end_obj(notes);
}

/* Names cleanup-apply itself gives to the items it moves into trash/<plan_id>/ (the item path
 * with '/' flattened to '_'). Anything else in trash is not ours and is never purged. */
static int hex_prefix(const char *p, size_t n) {
    for (size_t i = 0; i < n; i++)
        if (!((p[i] >= '0' && p[i] <= '9') || (p[i] >= 'a' && p[i] <= 'f'))) return 0;
    return 1;
}

static int trash_name_recognized(const char *n) {
    size_t len = strlen(n);
    if (len == 8 + 2 + 1 + OKD_SHA_HEX && !strncmp(n, "objects_", 8) && hex_prefix(n + 8, 2) && n[10] == '_' &&
        hex_prefix(n + 11, OKD_SHA_HEX) && !strncmp(n + 8, n + 11, 2))
        return 1;
    if (len > 4 && !strncmp(n, "tmp_", 4)) return 1;
    if (len > 5 + OKD_ID_HEX && !strncmp(n, "dirs_", 5) && hex_prefix(n + 5, OKD_ID_HEX)) {
        const char *rest = n + 5 + OKD_ID_HEX;
        if (!strcmp(rest, "_freeze.json")) return 1;
        size_t rl = strlen(rest);
        if (rl > 9 + 5 && !strncmp(rest, "_prepare_", 9) && !strcmp(rest + rl - 5, ".json")) return 1;
    }
    return 0;
}

/* A trash directory trash/<plan_id> may be purged only when every entry is a regular file that
 * cleanup put there (recognized name), and none is a copy of an object this store must keep
 * unless the store also has a verified copy in objects/ (a live object trashed by mistake, or
 * revived after it was trashed). Unrecognized, nested or unlistable contents are never purged,
 * and nothing is purged on a store holding data whose history cannot be proven complete. */
static int trash_purgeable(okd_ctx *c, okd_store *s, const char *name, strset *refs, okd_jw *notes, int keep_all,
                           cl_proof *pf, cl_vcache *vc) {
    char rel[PATH_MAX];
    snprintf(rel, sizeof rel, "trash/%s", name);
    struct stat st;
    int ok = 1;
    const char *why = NULL;
    char which[OKD_SHA_HEX + 1] = "";
    strset names = {0};
    int exists = 0;
    if (fstatat(s->fd, rel, &st, AT_SYMLINK_NOFOLLOW) != 0) return 0;
    if (!is_hex_id(name, OKD_ID_HEX) || !S_ISDIR(st.st_mode)) {
        ok = 0;
        why = "unrecognized trash entry: not purged";
    } else if (keep_all) {
        ok = 0;
        why = "store holds data of a directory whose history cannot be proven complete: trash kept";
    } else if (list_names(s, rel, &names, &exists)) {
        ok = 0;
        why = "trash directory could not be listed: not purged";
    }
    for (size_t i = 0; i < names.n && ok; i++) {
        const char *n = names.v[i];
        char erel[PATH_MAX];
        int el = snprintf(erel, sizeof erel, "%s/%s", rel, n);
        struct stat est;
        if (el < 0 || (size_t)el >= sizeof erel || !trash_name_recognized(n) || fstatat(s->fd, erel, &est, AT_SYMLINK_NOFOLLOW) != 0 || !S_ISREG(est.st_mode)) {
            ok = 0;
            why = "trash holds an entry cleanup did not put there: not purged";
            continue;
        }
        if (strncmp(n, "objects_", 8)) continue;
        /* objects/<aa>/<sha> is trashed as objects_<aa>_<sha> */
        const char *sha = n + 11;
        if (!ss_has(refs, sha)) {
            /* not needed here, but maybe the last good copy of an object live elsewhere */
            if (!cl_release_ok(c, s, pf, vc, sha)) {
                ok = 0;
                why = "trash holds a copy of a live object that a current member lacks: not purged (run repair)";
                snprintf(which, sizeof which, "%s", sha);
            }
            continue;
        }
        okd_err e = {{0}, {0}};
        if (store_verify_object(s, sha, -1, &e) != 1) {
            ok = 0;
            why = "trash holds the only local copy of a live object: not purged (restore it or run repair)";
            snprintf(which, sizeof which, "%s", sha);
        }
    }
    ss_free(&names);
    if (!ok && notes) {
        jw_obj(notes, NULL);
        jw_str(notes, "store", s->id);
        jw_str(notes, "path", rel);
        if (which[0]) jw_str(notes, "object", which);
        jw_str(notes, "note", why);
        jw_end_obj(notes);
    }
    return ok;
}

static int scan_store(okd_ctx *c, okd_store *s, strset *dir_ids, okd_jw *items, okd_jw *notes, cl_proof *pf) {
    strset refs = {0};
    if (collect_refs(c, s, &refs, dir_ids, notes, pf)) { ss_free(&refs); return -1; }
    char rel[PATH_MAX];
    /* a store holding data of a directory this catalog does not know cannot prove that a local
     * object is unreferenced (its history may lack a tail nobody else holds): keep every object */
    int keep_all = ss_has(&pf->affected, s->id);
    cl_vcache vc = {{0}, {0}};
    if (keep_all && notes) {
        jw_obj(notes, NULL);
        jw_str(notes, "store", s->id);
        jw_str(notes, "note", "store may hold data of a directory without verified history: no object or trash is released here");
        jw_end_obj(notes);
    }
    /* unreferenced objects */
    int ofd = keep_all ? -1 : openat(s->fd, "objects", O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (ofd >= 0) {
        DIR *oh = fdopendir(ofd);
        struct dirent *de;
        while (oh && (de = readdir(oh))) {
            /* only two-hex-digit fan-out dirs; never ".", ".." or anything else */
            if (!is_hex_id(de->d_name, 2) || de->d_type == DT_LNK) continue;
            snprintf(rel, sizeof rel, "objects/%s", de->d_name);
            int sfd = openat(s->fd, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
            if (sfd < 0) continue;
            DIR *sh = fdopendir(sfd);
            struct dirent *fe;
            while (sh && (fe = readdir(sh))) {
                if (!strcmp(fe->d_name, ".") || !strcmp(fe->d_name, "..")) continue;
                snprintf(rel, sizeof rel, "objects/%s/%s", de->d_name, fe->d_name);
                struct stat est;
                if (!is_hex_id(fe->d_name, OKD_SHA_HEX) || strncmp(fe->d_name, de->d_name, 2) != 0 ||
                    fstatat(s->fd, rel, &est, AT_SYMLINK_NOFOLLOW) != 0 || !S_ISREG(est.st_mode)) {
                    if (notes) {
                        jw_obj(notes, NULL);
                        jw_str(notes, "store", s->id);
                        jw_str(notes, "path", rel);
                        jw_str(notes, "note", "unrecognized entry in objects directory: left in place");
                        jw_end_obj(notes);
                    }
                    continue;
                }
                if (ss_has(&refs, fe->d_name)) continue;
                if (!cl_release_ok(c, s, pf, &vc, fe->d_name)) {
                    cl_note_kept(notes, s->id, rel, fe->d_name);
                    continue;
                }
                add_item(items, s->id, "object", rel, s->fd);
            }
            if (sh) closedir(sh); else close(sfd);
        }
        if (oh) closedir(oh); else close(ofd);
    }
    /* leftover tmp files (no writer can be active: we hold the exclusive state + store locks) */
    int tfd = openat(s->fd, "tmp", O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (tfd >= 0) {
        DIR *th = fdopendir(tfd);
        struct dirent *de;
        while (th && (de = readdir(th))) {
            if (!strcmp(de->d_name, ".") || !strcmp(de->d_name, "..")) continue;
            snprintf(rel, sizeof rel, "tmp/%s", de->d_name);
            struct stat est;
            if (fstatat(s->fd, rel, &est, AT_SYMLINK_NOFOLLOW) != 0 || !S_ISREG(est.st_mode)) {
                if (notes) {
                    jw_obj(notes, NULL);
                    jw_str(notes, "store", s->id);
                    jw_str(notes, "path", rel);
                    jw_str(notes, "note", "non-regular entry in tmp: left in place");
                    jw_end_obj(notes);
                }
                continue;
            }
            add_item(items, s->id, "tmp", rel, s->fd);
        }
        if (th) closedir(th); else close(tfd);
    }
    /* prepare records of decided transactions, leftover freezes of finished transitions */
    for (size_t k = 0; k < dir_ids->n; k++) {
        okd_dir d;
        int lr = dir_load(c, dir_ids->v[k], &d);
        if (lr < 0) { ss_free(&vc.ok); ss_free(&vc.bad); ss_free(&refs); return -1; }
        if (lr != 1) continue;
        snprintf(rel, sizeof rel, "dirs/%s/prepare", d.id);
        int pfd = openat(s->fd, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
        if (pfd >= 0) {
            DIR *ph = fdopendir(pfd);
            struct dirent *de;
            while (ph && (de = readdir(ph))) {
                size_t nl = strlen(de->d_name);
                if (de->d_name[0] == '.' || nl <= 5 || strcmp(de->d_name + nl - 5, ".json")) continue;
                char prel[PATH_MAX];
                snprintf(prel, sizeof prel, "dirs/%s/prepare/%s", d.id, de->d_name);
                struct stat est;
                if (fstatat(s->fd, prel, &est, AT_SYMLINK_NOFOLLOW) != 0 || !S_ISREG(est.st_mode)) continue;
                okd_buf b;
                buf_init(&b);
                okd_err e;
                long long base = -1;
                if (read_file_at(s->fd, prel, 65536, &b, &e) == 1) {
                    jnode *j = json_parse(b.p, b.len, NULL);
                    if (jint(j, "base_generation", &base)) base = -1;
                    json_free(j);
                }
                buf_free(&b);
                if (base >= 0 && base < d.head_gen) add_item(items, s->id, "prepare", prel, s->fd);
            }
            if (ph) closedir(ph); else close(pfd);
        }
        snprintf(rel, sizeof rel, "dirs/%s/freeze.json", d.id);
        {
            struct stat est;
            if (fstatat(s->fd, rel, &est, AT_SYMLINK_NOFOLLOW) == 0 && S_ISREG(est.st_mode))
                add_item(items, s->id, "freeze", rel, s->fd);
        }
    }
    /* trash of previously applied plans is purged by the next plan (never a live object's only
     * local copy) */
    int trfd = openat(s->fd, "trash", O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (trfd >= 0) {
        DIR *th = fdopendir(trfd);
        struct dirent *de;
        while (th && (de = readdir(th))) {
            if (!strcmp(de->d_name, ".") || !strcmp(de->d_name, "..")) continue;
            snprintf(rel, sizeof rel, "trash/%s", de->d_name);
            if (trash_purgeable(c, s, de->d_name, &refs, notes, keep_all, pf, &vc))
                add_item(items, s->id, "purge", rel, s->fd);
        }
        if (th) closedir(th); else close(trfd);
    }
    ss_free(&vc.ok);
    ss_free(&vc.bad);
    ss_free(&refs);
    return 0;
}

typedef struct {
    const char *kind;
    const char *path;
    long long ino;
    long long size;
} cl_item_ref;

static int cmp_cl_item(const void *a, const void *b) {
    const cl_item_ref *x = (const cl_item_ref *)a, *y = (const cl_item_ref *)b;
    int c = strcmp(x->path, y->path);
    if (c) return c;
    c = strcmp(x->kind, y->kind);
    if (c) return c;
    if (x->ino != y->ino) return x->ino < y->ino ? -1 : 1;
    if (x->size != y->size) return x->size < y->size ? -1 : 1;
    return 0;
}

static cl_item_ref *build_item_index(const jnode *arr, size_t *out_n) {
    *out_n = 0;
    size_t count = 0;
    for (const jnode *n = arr ? arr->kids : NULL; n; n = n->next) count++;
    if (!count) return NULL;
    cl_item_ref *v = malloc(count * sizeof *v);
    if (!v) return NULL;
    size_t used = 0;
    for (const jnode *n = arr->kids; n; n = n->next) {
        const char *p = jstr(n, "path"), *k = jstr(n, "kind");
        long long ino = 0, size = 0;
        if (p && k && !jint(n, "ino", &ino) && !jint(n, "size", &size)) {
            v[used].kind = k;
            v[used].path = p;
            v[used].ino = ino;
            v[used].size = size;
            used++;
        }
    }
    if (used > 1) qsort(v, used, sizeof *v, cmp_cl_item);
    *out_n = used;
    return v;
}

int op_cleanup_plan(okd_ctx *c) {
    cl_proof pf;
    if (cleanup_gate(c, &pf, "Verifying catalog & stores", 5, 45)) return -1;
    okd_jw items, notes;
    jw_init(&items);
    jw_init(&notes);
    jw_arr(&items, NULL);
    jw_arr(&notes, NULL);
    int rc = 0;
    for (int i = 0; i < c->nstores && !rc; i++) {
        okd_store *s = &c->stores[i];
        int pct = c->nstores > 0 ? 45 + ((i * 45) / c->nstores) : 45;
        okd_progress("Scanning stores", pct, i + 1, c->nstores,
                     "Scanning store %.8s (%d/%d)", s->id, i + 1, c->nstores);
        if (store_lock(s, 1, &c->err) || scan_store(c, s, &pf.proved_ids, &items, &notes, &pf)) rc = -1;
    }
    jw_end_arr(&items);
    jw_end_arr(&notes);
    cl_free(&pf);
    if (!rc) {
        okd_progress("Saving cleanup plan", 94, 0, 0, "Saving cleanup plan to catalog");
        char id[OKD_ID_HEX + 1], fp[OKD_SHA_HEX + 1];
        rc = fingerprint(c, fp);
        if (!rc) rc = okd_random_id(id, &c->err);
        if (!rc && db_begin(c)) rc = -1;
        if (!rc) {
            long long now = okd_now();
            sqlite3_stmt *pr = db_prep(c, "DELETE FROM cleanup_plans WHERE (state='planned' AND created_at<?1)"
                                          " OR (state='applied' AND id NOT IN (SELECT id FROM cleanup_plans"
                                          " WHERE state='applied' ORDER BY created_at DESC LIMIT 20))");
            if (pr) {
                sqlite3_bind_int64(pr, 1, now - OKD_PLAN_TTL_SECONDS);
                int prc = sqlite3_step(pr);
                sqlite3_finalize(pr);
                if (prc != SQLITE_DONE) rc = db_step_failed(c, prc, "prune old cleanup plans");
            } else {
                db_rollback(c);
                rc = -1;
            }
            if (!rc) {
                sqlite3_stmt *q = db_prep(c, "INSERT INTO cleanup_plans(id,created_at,fingerprint,items,state) VALUES(?,?,?,?,'planned')");
                if (q) {
                    sqlite3_bind_text(q, 1, id, -1, SQLITE_TRANSIENT);
                    sqlite3_bind_int64(q, 2, now);
                    sqlite3_bind_text(q, 3, fp, -1, SQLITE_TRANSIENT);
                    sqlite3_bind_text(q, 4, buf_cstr(&items.b), -1, SQLITE_TRANSIENT);
                    int src = sqlite3_step(q);
                    sqlite3_finalize(q);
                    if (src != SQLITE_DONE) rc = db_step_failed(c, src, "store plan");
                    else if (db_commit(c)) rc = -1;
                } else {
                    db_rollback(c);
                    rc = -1;
                }
            }
        }
        if (!rc) {
            jw_str(&c->out, "plan_id", id);
            jw_int(&c->out, "expires_in_seconds", OKD_PLAN_TTL_SECONDS);
            jw_raw(&c->out, "items", buf_cstr(&items.b));
            jw_raw(&c->out, "notes", buf_cstr(&notes.b));
            jw_bool(&c->out, "dry_run", 1);
            okd_progress("Finalizing", 100, 0, 0, "Cleanup plan ready");
        }
    }
    jw_free(&items);
    jw_free(&notes);
    return rc;
}

static void skip_item(okd_ctx *c, long long *skipped, const char *store, const char *path, const char *reason) {
    (*skipped)++;
    jw_obj(&c->out, NULL);
    jw_str(&c->out, "store", store);
    jw_str(&c->out, "path", path);
    jw_str(&c->out, "reason", reason);
    jw_end_obj(&c->out);
}

int op_cleanup_apply(okd_ctx *c, const char *plan_id) {
    if (!is_hex_id(plan_id, OKD_ID_HEX)) return okd_fail(&c->err, "invalid_argument", "invalid plan id");
    okd_progress("Loading cleanup plan", 2, 0, 0, "Loading plan %.8s", plan_id);
    sqlite3_stmt *q = db_prep(c, "SELECT created_at, fingerprint, items, state FROM cleanup_plans WHERE id=?");
    if (!q) return -1;
    sqlite3_bind_text(q, 1, plan_id, -1, SQLITE_TRANSIENT);
    int prow = db_row(c, q, "cleanup_plans"); /* unreadable is never "unknown plan" */
    if (prow != 1) {
        sqlite3_finalize(q);
        return prow < 0 ? -1 : okd_fail(&c->err, "plan_invalid", "unknown plan");
    }
    long long created = sqlite3_column_int64(q, 0);
    char fp[OKD_SHA_HEX + 1], state[24];
    snprintf(fp, sizeof fp, "%s", (const char *)sqlite3_column_text(q, 1));
    const unsigned char *it_text = sqlite3_column_text(q, 2);
    char *items = strdup(it_text ? (const char *)it_text : "");
    snprintf(state, sizeof state, "%s", (const char *)sqlite3_column_text(q, 3));
    sqlite3_finalize(q);
    int rc = -1;
    jnode *arr = NULL;
    cl_proof pf = {0};
    size_t nst = (size_t)(c->nstores ? c->nstores : 1);
    jnode **cur = calloc(nst, sizeof *cur);
    cl_item_ref **cur_idx = calloc(nst, sizeof *cur_idx);
    size_t *cur_n = calloc(nst, sizeof *cur_n);
    if (strcmp(state, "planned")) { okd_fail(&c->err, "plan_invalid", "plan already %s", state); goto out; }
    if (okd_now() - created > OKD_PLAN_TTL_SECONDS) { okd_fail(&c->err, "plan_stale", "plan expired; create a new plan"); goto out; }
    /* the full gate again, under the locks: integrity, complete verified histories, agreement */
    if (cleanup_gate(c, &pf, "Re-verifying catalog & stores", 5, 30)) goto out;
    char now_fp[OKD_SHA_HEX + 1];
    if (fingerprint(c, now_fp)) goto out;
    if (strcmp(now_fp, fp)) { okd_fail(&c->err, "plan_stale", "catalog changed since the plan; create a new plan"); goto out; }
    arr = json_parse(items, strlen(items), &c->err);
    if (!arr || arr->t != JN_ARR) { okd_fail(&c->err, "plan_invalid", "plan items unreadable"); goto out; }
    /* recompute what is deletable now on every store before the first move: a scan failure on any
     * store refuses the whole apply with nothing touched */
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        int pct = c->nstores > 0 ? 30 + ((i * 28) / c->nstores) : 30;
        okd_progress("Re-scanning stores", pct, i + 1, c->nstores,
                     "Revalidating store %.8s (%d/%d)", s->id, i + 1, c->nstores);
        if (store_lock(s, 1, &c->err)) goto out;
        okd_jw now;
        jw_init(&now);
        jw_arr(&now, NULL);
        if (scan_store(c, s, &pf.proved_ids, &now, NULL, &pf)) { jw_free(&now); goto out; }
        jw_end_arr(&now);
        cur[i] = json_parse(now.b.p, now.b.len, &c->err);
        jw_free(&now);
        if (!cur[i]) goto out;
        cur_idx[i] = build_item_index(cur[i], &cur_n[i]);
    }
    long long total_items = 0, processed_items = 0;
    for (const jnode *it = arr->kids; it; it = it->next) total_items++;
    okd_progress("Applying cleanup", 60, 0, total_items, "Applying %lld planned item(s)", total_items);
    long long moved = 0, purged = 0, skipped = 0;
    jw_arr(&c->out, "skipped_items");
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        char trash[128];
        snprintf(trash, sizeof trash, "trash/%s", plan_id);
        int trash_ready = 0;
        strset touched_parents = {0};
        for (const jnode *it = arr->kids; it; it = it->next) {
            const char *st = jstr(it, "store"), *kind = jstr(it, "kind"), *path = jstr(it, "path");
            long long ino = 0, size = 0;
            if (!st || strcmp(st, s->id) || !kind || !path || jint(it, "ino", &ino) || jint(it, "size", &size)) continue;
            processed_items++;
            if (total_items > 0) {
                int pct = 60 + (int)((35 * processed_items) / total_items);
                okd_progress("Applying cleanup", pct, processed_items, total_items,
                             "Processed %lld/%lld item(s)", processed_items, total_items);
            }
            cl_item_ref key = {kind, path, ino, size};
            int still = cur_n[i] > 0 && cur_idx[i] &&
                        bsearch(&key, cur_idx[i], cur_n[i], sizeof *cur_idx[i], cmp_cl_item) != NULL;
            if (!still) {
                skip_item(c, &skipped, s->id, path, "changed or no longer deletable");
                continue;
            }
            if (!strcmp(kind, "purge")) {
                if (rm_rf_at(s->fd, path) == 0) purged++;
                else skip_item(c, &skipped, s->id, path, "purge failed");
                okd_err fe = {{0}, {0}};
                if (fsync_dirfd_path(s->fd, "trash", &fe))
                    ctx_warn(c, "cleanup_fsync_failed", "store %s: fsync trash failed: %s", s->id, fe.msg);
                continue;
            }
            if (!trash_ready) {
                if (mkdirs_at(s->fd, trash, &c->err)) { ss_free(&touched_parents); goto out_arr; }
                trash_ready = 1;
            }
            char dst[PATH_MAX], flat[PATH_MAX];
            snprintf(flat, sizeof flat, "%s", path);
            for (char *p = flat; *p; p++)
                if (*p == '/') *p = '_';
            int dl = snprintf(dst, sizeof dst, "%s/%s", trash, flat);
            if (dl < 0 || (size_t)dl >= sizeof dst) {
                skip_item(c, &skipped, s->id, path, "move failed: trash path too long");
                continue;
            }
            if (renameat(s->fd, path, s->fd, dst) == 0) {
                moved++;
                const char *slash = strrchr(path, '/');
                if (slash && slash > path) {
                    char pdir[PATH_MAX];
                    size_t plen = (size_t)(slash - path);
                    if (plen < sizeof pdir) {
                        memcpy(pdir, path, plen);
                        pdir[plen] = 0;
                        if (!ss_has(&touched_parents, pdir)) ss_add(&touched_parents, pdir);
                    }
                }
                okd_crashpoint("cleanup_after_move");
            } else skip_item(c, &skipped, s->id, path, "move failed");
        }
        if (trash_ready) {
            okd_err e = {{0}, {0}};
            if (fsync_dirfd_path(s->fd, trash, &e))
                ctx_warn(c, "cleanup_fsync_failed", "store %s: fsync %s failed: %s", s->id, trash, e.msg);
            if (fsync_dirfd_path(s->fd, "trash", &e))
                ctx_warn(c, "cleanup_fsync_failed", "store %s: fsync trash failed: %s", s->id, e.msg);
            for (size_t pi = 0; pi < touched_parents.n; pi++) {
                if (fsync_dirfd_path(s->fd, touched_parents.v[pi], &e))
                    ctx_warn(c, "cleanup_fsync_failed", "store %s: fsync %s failed: %s",
                             s->id, touched_parents.v[pi], e.msg);
            }
        }
        ss_free(&touched_parents);
    }
    jw_end_arr(&c->out);
    okd_progress("Recording applied plan", 97, 0, 0, "Updating catalog plan state");
    /* The moves are done (trash first, revalidated): report them. If the plan cannot be marked
     * applied, say so: a re-apply is revalidated item by item and only skips what already moved. */
    q = db_prep(c, "UPDATE cleanup_plans SET state='applied' WHERE id=?");
    {
        int urc = SQLITE_ERROR;
        okd_err ue = {{0}, {0}};
        if (q) {
            sqlite3_bind_text(q, 1, plan_id, -1, SQLITE_TRANSIENT);
            urc = sqlite3_step(q);
            if (urc != SQLITE_DONE) db_fail(&ue, c->db, urc, "database", NULL);
            sqlite3_finalize(q);
        } else {
            ue = c->err;
            c->err.code[0] = 0;
        }
        jw_bool(&c->out, "plan_recorded", urc == SQLITE_DONE);
        if (urc != SQLITE_DONE)
            ctx_warn(c, "plan_state_not_recorded", "items were applied but the plan could not be marked applied: %s",
                     ue.msg);
    }
    jw_str(&c->out, "plan_id", plan_id);
    jw_int(&c->out, "moved_to_trash", moved);
    jw_int(&c->out, "purged", purged);
    jw_int(&c->out, "skipped", skipped); /* count; the items are in skipped_items (F7) */
    okd_progress("Finalizing", 100, 0, 0, "Cleanup applied");
    rc = 0;
    goto out;
out_arr:
    jw_end_arr(&c->out);
out:
    for (int i = 0; i < c->nstores; i++) {
        json_free(cur[i]);
        free(cur_idx[i]);
    }
    free(cur);
    free(cur_idx);
    free(cur_n);
    cl_free(&pf);
    json_free(arr);
    free(items);
    return rc;
}
