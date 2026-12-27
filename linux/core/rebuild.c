/* rebuild.c - DB-less candidate rebuild from explicitly supplied stores, and deliberate promotion. */
#include "okd.h"
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <unistd.h>

typedef struct {
    okd_store st;
    char catalog[OKD_ID_HEX + 1];
} rb_store;

typedef struct {
    okd_record *recs;  /* verified prefix, index gen-1 */
    long long n;       /* verified length */
    int damaged;       /* records beyond n exist but failed verification */
    int io_err;        /* I/O error listing or reading commits on this store */
    long long maxg;    /* highest commit slot present on the store */
    long long *gens;   /* sorted commit generations present on the store */
    size_t ng;         /* number of commit files present */
    int present;       /* store has the directory */
} rb_chain;

static int cmp_ll(const void *a, const void *b) {
    long long x = *(const long long *)a, y = *(const long long *)b;
    return x < y ? -1 : x > y;
}

/* The first SQL failure while building a candidate. Any failed prepare/step/exec means the
 * candidate may lack rows or carry a wrong state (e.g. "ok" instead of "partial"): it is then
 * never published, and the error is reported as what it was (io_error / no_space / ...). */
typedef struct {
    sqlite3 *db;
    char code[48];
    char msg[600];
} rb_sql;

static void rb_note(rb_sql *x, int rc, const char *what) {
    if (x->code[0]) return;
    if (rc == SQLITE_OK || rc == SQLITE_ROW || rc == SQLITE_DONE) rc = SQLITE_ERROR;
    snprintf(x->code, sizeof x->code, "%s", db_err_code(x->db, rc));
    snprintf(x->msg, sizeof x->msg, "%s: %s", what,
             (sqlite3_errcode(x->db) & 0xff) == (rc & 0xff) ? sqlite3_errmsg(x->db) : sqlite3_errstr(rc));
}

static sqlite3_stmt *rb_prep(rb_sql *x, const char *sql) {
    sqlite3_stmt *q = NULL;
    int rc = sqlite3_prepare_v2(x->db, sql, -1, &q, NULL);
    if (rc != SQLITE_OK) {
        rb_note(x, rc, "prepare");
        sqlite3_finalize(q);
        return NULL;
    }
    return q;
}

/* SQLITE_ROW / SQLITE_DONE, or the failure (recorded; a NULL statement already was) */
static int rb_step(rb_sql *x, sqlite3_stmt *q, const char *what) {
    if (!q) return SQLITE_ERROR;
    int rc = sqlite3_step(q);
    if (rc != SQLITE_ROW && rc != SQLITE_DONE) rb_note(x, rc, what);
    return rc;
}

static void rb_exec(rb_sql *x, const char *sql) {
    int rc = sqlite3_exec(x->db, sql, NULL, NULL, NULL);
    if (rc != SQLITE_OK) rb_note(x, rc, sql);
}

static void rb_meta(rb_sql *x, const char *key, const char *val) {
    if (db_meta_set(x->db, key, val)) rb_note(x, sqlite3_extended_errcode(x->db), "meta");
}

/* A failed read of a candidate database: a damaged file makes the candidate invalid; anything
 * else (EIO, a lock, NOMEM) is reported as itself, never as a verdict about the candidate. */
static int cand_fail(okd_err *e, sqlite3 *db, int rc, const char *what) {
    if (!strcmp(db_err_code(db, rc), "corrupt"))
        return okd_fail(e, "candidate_invalid", "%s: candidate database is damaged: %s", what,
                        (sqlite3_errcode(db) & 0xff) == (rc & 0xff) ? sqlite3_errmsg(db) : sqlite3_errstr(rc));
    return db_fail(e, db, rc, what, NULL);
}

/* read a store's chain for dir: contiguous, hash-linked from generation 1 */
static void read_store_chain(rb_store *s, const char *catalog, const char *dir_id, rb_chain *ch) {
    memset(ch, 0, sizeof *ch);
    char rel[256];
    snprintf(rel, sizeof rel, "dirs/%s/commits", dir_id);
    int fd = openat(s->st.fd, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) {
        if (errno != ENOENT) {
            ch->present = 1;
            ch->io_err = 1;
            return;
        }
        snprintf(rel, sizeof rel, "dirs/%s", dir_id);
        int pr = proof_probe(&s->st, rel);
        ch->present = pr != 0;
        if (pr < 0) ch->io_err = 1;
        return;
    }
    ch->present = 1;
    DIR *dh = fdopendir(fd);
    if (!dh) { close(fd); ch->io_err = 1; return; }
    long long *gens = NULL;
    size_t ng = 0, cap = 0;
    for (;;) {
        errno = 0;
        struct dirent *de = readdir(dh);
        if (!de) {
            if (errno) ch->io_err = 1;
            break;
        }
        const char *nm = de->d_name;
        if (strlen(nm) != 25 || strcmp(nm + 20, ".json")) continue;
        long long g = 0;
        int ok = 1;
        for (int i = 0; i < 20; i++) {
            if (nm[i] < '0' || nm[i] > '9') { ok = 0; break; }
            int dg = nm[i] - '0';
            if (g > (LLONG_MAX - dg) / 10) { g = LLONG_MAX; break; }
            g = g * 10 + dg;
        }
        if (!ok || g < 1) continue;
        if (ng == cap) {
            size_t ncap = cap ? cap * 2 : 64;
            long long *np = realloc(gens, ncap * sizeof *gens);
            if (!np) { ch->io_err = 1; break; }
            gens = np;
            cap = ncap;
        }
        gens[ng++] = g;
    }
    closedir(dh);
    if (!ng) { free(gens); return; }
    qsort(gens, ng, sizeof *gens, cmp_ll);
    /* Deduplicate sorted generation numbers and compute the contiguous prefix 1..contig.
     * Because contig <= ng, we never allocate based on an arbitrary untrusted filename number. */
    size_t uniq = 0;
    for (size_t i = 0; i < ng; i++)
        if (uniq == 0 || gens[i] != gens[uniq - 1]) gens[uniq++] = gens[i];
    ng = uniq;
    ch->gens = gens;
    ch->ng = ng;
    long long maxg = gens[ng - 1];
    ch->maxg = maxg;
    long long contig = 0;
    for (size_t i = 0; i < ng; i++) {
        if (gens[i] == contig + 1) contig++;
        else break;
    }
    if (contig > 0) {
        ch->recs = calloc((size_t)contig, sizeof *ch->recs);
        if (!ch->recs) {
            ch->io_err = 1;
            return;
        }
        for (long long g = 1; g <= contig; g++) {
            okd_err e = {{0}, {0}};
            okd_record *r = &ch->recs[g - 1];
            int rrc = store_read_commit(&s->st, dir_id, g, r, &e);
            if (rrc != 1) {
                if (rrc < 0 && !strcmp(e.code, "io_error")) ch->io_err = 1;
                break;
            }
            if (strcmp(r->catalog_id, catalog) || (g > 1 && strcmp(r->parent, ch->recs[g - 2].hash))) {
                record_free(r);
                break;
            }
            ch->n = g;
        }
    }
    if (ch->n < maxg) ch->damaged = 1;
}

/* Do commit slots from..to on store s agree with the verified chain L? Returns 1 when every
 * present slot reads and is byte-identical to L's record (so nothing lies beyond L either); 0 when
 * a slot differs, lies beyond L, or is damaged (corrupt); -1 when a slot cannot be read (I/O error,
 * so nothing can be concluded) and nothing else disagreed. require_all: a missing slot also fails
 * with 0 (a gap is not proof). */
static int suffix_agrees(rb_store *s, const char *dir_id, long long from, const rb_chain *ch, const rb_chain *L,
                         int require_all) {
    int unreadable = 0;
    if (require_all) {
        long long to = ch->maxg;
        if (to > L->n) return 0;
        for (long long g = from; g <= to; g++) {
            okd_record r;
            okd_err e = {{0}, {0}};
            int rc = store_read_commit(&s->st, dir_id, g, &r, &e);
            if (rc == 0) return 0;
            if (rc < 0) {
                if (strcmp(e.code, "io_error")) return 0;
                unreadable = 1;
                continue;
            }
            int same = !strcmp(r.hash, L->recs[g - 1].hash);
            record_free(&r);
            if (!same) return 0;
        }
        return unreadable ? -1 : 1;
    }
    /* Sparse check over actually present commit files (O(ng) even with absurd generation filenames). */
    for (size_t i = 0; i < ch->ng; i++) {
        long long g = ch->gens[i];
        if (g < from) continue;
        if (g > L->n) {
            /* A slot beyond L's verified chain: if readable as valid/corrupt it disagrees; if EIO, uncertain. */
            okd_record r;
            okd_err e = {{0}, {0}};
            int rc = store_read_commit(&s->st, dir_id, g, &r, &e);
            if (rc == 1) { record_free(&r); return 0; }
            if (rc < 0 && !strcmp(e.code, "io_error")) { unreadable = 1; continue; }
            return 0;
        }
        okd_record r;
        okd_err e = {{0}, {0}};
        int rc = store_read_commit(&s->st, dir_id, g, &r, &e);
        if (rc == 0) continue;
        if (rc < 0) {
            if (strcmp(e.code, "io_error")) return 0;
            unreadable = 1;
            continue;
        }
        int same = !strcmp(r.hash, L->recs[g - 1].hash);
        record_free(&r);
        if (!same) return 0;
    }
    return unreadable ? -1 : 1;
}

static void chain_free(rb_chain *ch) {
    free_chain(ch->recs, ch->n);
    free(ch->gens);
    ch->recs = NULL;
    ch->gens = NULL;
    ch->ng = 0;
}

static int list_ids(int storefd, const char *sub, const char *suffix, char ***ids, size_t *n, size_t *cap) {
    int fd = openat(storefd, sub, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return errno == ENOENT ? 0 : -1;
    DIR *dh = fdopendir(fd);
    if (!dh) { close(fd); return -1; }
    int rc = 0;
    for (;;) {
        errno = 0;
        struct dirent *de = readdir(dh);
        if (!de) {
            if (errno) rc = -1;
            break;
        }
        char id[NAME_MAX + 1];
        snprintf(id, sizeof id, "%s", de->d_name);
        if (suffix) {
            size_t l = strlen(id), sl = strlen(suffix);
            if (l <= sl || strcmp(id + l - sl, suffix)) continue;
            id[l - sl] = 0;
        }
        if (!is_hex_id(id, OKD_ID_HEX)) continue;
        int dup = 0;
        for (size_t i = 0; i < *n; i++)
            if (!strcmp((*ids)[i], id)) dup = 1;
        if (dup) continue;
        if (*n == *cap) { *cap = *cap ? *cap * 2 : 32; *ids = realloc(*ids, *cap * sizeof **ids); }
        (*ids)[(*n)++] = strdup(id);
    }
    closedir(dh);
    return rc;
}

int op_rebuild(okd_ctx *c, const char *candidate, int nstores, char **paths) {
    if (nstores < 1) return okd_fail(&c->err, "usage", "rebuild needs at least one STOREPATH");
    struct stat st;
    if (lstat(candidate, &st) == 0) return okd_fail(&c->err, "exists", "candidate path already exists");
    char *cand = okd_realpath_parent(candidate);
    if (!cand) return okd_fail(&c->err, "invalid_path", "candidate directory does not exist");
    int rc = -1;
    rb_store *ss = calloc((size_t)nstores, sizeof *ss);
    char **ids = NULL;
    size_t nids = 0, capids = 0;
    sqlite3 *db = NULL;
    char building[PATH_MAX];
    snprintf(building, sizeof building, "%s.building", cand);
    int made = 0;
    for (int i = 0; i < nstores; i++) ss[i].st.fd = ss[i].st.lock_fd = -1;
    if (c->state_dir && path_is_within(cand, c->state_dir)) {
        okd_fail(&c->err, "unsafe_path", "candidate must not be inside the live state directory");
        goto out;
    }
    /* 1. identify every supplied store (read-only) */
    okd_progress("Validating stores", 3, 0, nstores, "Validating %d supplied store(s)", nstores);
    for (int i = 0; i < nstores; i++) {
        okd_progress("Validating stores", 3 + ((i + 1) * 12) / nstores, i + 1, nstores,
                     "Opening store %d/%d", i + 1, nstores);
        if (lstat(paths[i], &st) != 0 || S_ISLNK(st.st_mode) || !S_ISDIR(st.st_mode)) {
            okd_fail(&c->err, "invalid_path", "store path %s is not a directory", paths[i]);
            goto out;
        }
        ss[i].st.path = okd_realpath(paths[i]);
        if (!ss[i].st.path) { okd_fail(&c->err, "io_error", "resolve %s", paths[i]); goto out; }
        if (path_is_within(cand, ss[i].st.path)) {
            okd_fail(&c->err, "unsafe_path", "candidate must not be inside a store");
            goto out;
        }
        int fd = open(ss[i].st.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
        if (fd < 0) { okd_fail(&c->err, "io_error", "open %s: %s", paths[i], strerror(errno)); goto out; }
        okd_err e = {{0}, {0}};
        if (store_read_marker(fd, ss[i].st.id, ss[i].catalog, &e)) {
            close(fd);
            okd_fail(&c->err, "invalid_argument", "%s is not a usable store (%s)", paths[i], e.code);
            goto out;
        }
        fstat(fd, &st);
        ss[i].st.fd = fd;
        ss[i].st.ino = (long long)st.st_ino;
        ss[i].st.dev = ss[i].st.cur_dev = (long long)st.st_dev;
        ss[i].st.online = 1;
        if (store_lock(&ss[i].st, 0, &c->err)) goto out;
        for (int k = 0; k < i; k++) {
            if (!strcmp(ss[k].st.id, ss[i].st.id)) {
                okd_fail(&c->err, "conflict", "store id %s appears at two paths (%s, %s): clone refused", ss[i].st.id,
                         ss[k].st.path, ss[i].st.path);
                goto out;
            }
            if (path_is_within(ss[k].st.path, ss[i].st.path) || path_is_within(ss[i].st.path, ss[k].st.path)) {
                okd_fail(&c->err, "unsafe_path", "supplied stores are nested or identical");
                goto out;
            }
            if (strcmp(ss[k].catalog, ss[i].catalog)) {
                okd_fail(&c->err, "conflict", "supplied stores belong to different catalogs");
                goto out;
            }
        }
    }
    const char *catalog = ss[0].catalog;
    /* 2. candidate database (built aside, renamed into place when complete) */
    unlink(building);
    made = 1; /* from here on the build file is ours: removed on every failure */
    if (sqlite3_open_v2(building, &db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE | SQLITE_OPEN_NOFOLLOW, NULL) != SQLITE_OK) {
        okd_fail(&c->err, "io_error", "create candidate: %s", db ? sqlite3_errmsg(db) : "?");
        goto out;
    }
    if (db_schema_create(db, &c->err)) goto out;
    okd_ctx rc_ctx;
    memset(&rc_ctx, 0, sizeof rc_ctx);
    rc_ctx.db = db;
    rc_ctx.lock_fd = -1;
    snprintf(rc_ctx.catalog_id, sizeof rc_ctx.catalog_id, "%s", catalog);
    jw_init(&rc_ctx.out);
    rb_sql x;
    memset(&x, 0, sizeof x);
    x.db = db;
    rb_exec(&x, "BEGIN");
    rb_meta(&x, "catalog_id", catalog);
    rb_meta(&x, "kind", "candidate");
    char tbuf[32];
    snprintf(tbuf, sizeof tbuf, "%lld", okd_now());
    rb_meta(&x, "rebuilt_at", tbuf);
    okd_progress("Scanning store directories", 18, 0, nstores, "Listing directories across %d store(s)", nstores);
    for (int i = 0; i < nstores && !x.code[0]; i++) {
        sqlite3_stmt *q = rb_prep(&x, "INSERT INTO stores(store_id,path,root_ino,root_dev,registered_at) VALUES(?,?,?,?,?)");
        sqlite3_bind_text(q, 1, ss[i].st.id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(q, 2, ss[i].st.path, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(q, 3, ss[i].st.ino);
        sqlite3_bind_int64(q, 4, ss[i].st.dev);
        sqlite3_bind_int64(q, 5, okd_now() + i);
        rb_step(&x, q, "stores");
        sqlite3_finalize(q);
        if (list_ids(ss[i].st.fd, "dirs", NULL, &ids, &nids, &capids) ||
            list_ids(ss[i].st.fd, "catalog", ".json", &ids, &nids, &capids)) {
            snprintf(x.code, sizeof x.code, "io_error");
            snprintf(x.msg, sizeof x.msg, "store %s: directory or hint list could not be read", ss[i].st.id);
            break;
        }
    }
    int complete = 1;
    jw_arr(&c->out, "dirs");
    rb_chain *chains = calloc((size_t)nstores, sizeof *chains);
    for (size_t k = 0; k < nids && !x.code[0]; k++) {
        const char *did = ids[k];
        if (nids > 0) {
            int pct = 25 + (int)(((k + 1) * 67) / nids);
            okd_progress("Rebuilding directories", pct, (long long)(k + 1), (long long)nids,
                         "Rebuilding directory %.8s (%zu/%zu)", did, k + 1, nids);
        }
        int longest = -1, conflict = 0, any_damaged = 0, unreadable_slot = 0;
        for (int i = 0; i < nstores; i++) {
            read_store_chain(&ss[i], catalog, did, &chains[i]);
            if (chains[i].damaged) any_damaged = 1;
            if (chains[i].io_err) unreadable_slot = 1;
            if (chains[i].n > 0 && (longest < 0 || chains[i].n > chains[longest].n)) longest = i;
        }
        okd_jw *w = &c->out;
        jw_obj(w, NULL);
        jw_str(w, "id", did);
        char state[24] = "ok";
        okd_buf detail;
        buf_init(&detail);
        if (longest < 0) {
            /* known only from catalog hints: no verified history among the supplied stores */
            okd_buf hb;
            buf_init(&hb);
            char rel[128], hname[OKD_MAX_NAME + 1] = "";
            long long hr = 1;
            snprintf(rel, sizeof rel, "catalog/%s.json", did);
            for (int i = 0; i < nstores && !hname[0]; i++) {
                okd_err e;
                if (read_file_at(ss[i].st.fd, rel, 65536, &hb, &e) == 1) {
                    jnode *j = json_parse(hb.p, hb.len, NULL);
                    const char *nm = jstr(j, "name");
                    if (nm && valid_name(nm)) snprintf(hname, sizeof hname, "%s", nm);
                    if (jint(j, "replicas", &hr) || hr < 1 || hr > OKD_MAX_R) hr = 1;
                    json_free(j);
                }
            }
            buf_free(&hb);
            if (!hname[0]) snprintf(hname, sizeof hname, "unknown-%.8s", did);
            jw_str(w, "name", hname);
            jw_str(w, "state", "unavailable");
            jw_bool(w, "latest_unknown", 1);
            jw_null(w, "generation");
            complete = 0;
            sqlite3_stmt *q = rb_prep(&x, "INSERT OR IGNORE INTO dirs(dir_id,name,replicas,epoch,head_gen,head_hash,state,detail)"
                                          " VALUES(?,?,?,0,0,'','unavailable','no supplied store holds this directory')");
            sqlite3_bind_text(q, 1, did, -1, SQLITE_TRANSIENT);
            char nm2[OKD_MAX_NAME + 48];
            snprintf(nm2, sizeof nm2, "%s~%.8s", hname, did);
            sqlite3_bind_text(q, 2, nm2, -1, SQLITE_TRANSIENT);
            sqlite3_bind_int64(q, 3, hr);
            rb_step(&x, q, "dirs");
            sqlite3_finalize(q);
            jw_end_obj(w);
            for (int i = 0; i < nstores; i++) chain_free(&chains[i]);
            buf_free(&detail);
            continue;
        }
        rb_chain *L = &chains[longest];
        for (int i = 0; i < nstores; i++) {
            /* the selected chain itself is not compared with itself, but its damaged tail is
             * inspected like every other store's, so the result never depends on store order */
            long long t = chains[i].n;
            if (i != longest && t > 0 && strcmp(chains[i].recs[t - 1].hash, L->recs[t - 1].hash)) {
                /* Bitrot, not a fork, only when proven on store i itself: both chains share the same
                 * prefix (same parent hash), both records claim the same transaction (txids are
                 * random per sealed record), and every slot store i holds after t was read and is
                 * byte-identical to the longer chain. Its own successor then links to L's record t,
                 * and it does not continue on another branch (a successor's parent proves only which
                 * record belongs at t, not which branch follows). An unreadable or missing
                 * successor, or a damaged head, proves nothing: conflict (never select a history). */
                int proven = L->n > t && chains[i].maxg > t && chains[i].maxg <= L->n &&
                             !strcmp(chains[i].recs[t - 1].parent, L->recs[t - 1].parent) &&
                             record_same_transaction(&chains[i].recs[t - 1], &L->recs[t - 1]) &&
                             suffix_agrees(&ss[i], did, t + 1, &chains[i], L, 1) == 1;
                if (!proven) conflict = 1;
                continue; /* proven: chain i is damaged (stops at t), counted below: needs_repair */
            }
            if (!chains[i].damaged) continue; /* a clean, shorter prefix of L: lagging */
            /* The verified prefix (possibly empty) matches, then slot t+1 failed. Whatever store i
             * holds beyond it must not be another branch: slot t+1 itself, if it parses, must claim
             * L's transaction for that slot (else it is a foreign or forked record), and every later
             * slot must be readable and byte-identical to L (missing slots are only lagging). */
            okd_record nx;
            okd_err ne = {{0}, {0}};
            int rc1 = store_read_commit(&ss[i].st, did, t + 1, &nx, &ne);
            if (rc1 == 1) {
                int same = t + 1 <= L->n && record_same_transaction(&nx, &L->recs[t]);
                record_free(&nx);
                if (!same) { conflict = 1; continue; }
            } else if (rc1 < 0 && !strcmp(ne.code, "io_error")) {
                /* the slot that stopped the chain cannot be read: it may hold a different branch or a
                 * newer generation. Never select L's history as current over it: latest unknown. */
                unreadable_slot = 1;
            }
            int sa = suffix_agrees(&ss[i], did, t + 2, &chains[i], L, 0);
            if (sa == 0) conflict = 1;
            else if (sa < 0) unreadable_slot = 1;
        }
        okd_record *head = &L->recs[L->n - 1];
        /* fold the verified history into the candidate index */
        int fold_err = 0;
        for (long long g = 1; g <= L->n && !fold_err; g++) {
            okd_record *r = &L->recs[g - 1];
            /* names are not unique in the index (v2): a directory in the bin keeps its name, and the
             * folded name is part of the proof, so it is never altered here */
            if (db_apply_record(&rc_ctx, r)) {
                /* only a history that does not extend the head is a verdict; a failed read or write
                 * of the candidate is an I/O failure of this rebuild */
                if (strcmp(rc_ctx.err.code, "conflict")) {
                    snprintf(x.code, sizeof x.code, "%s", rc_ctx.err.code[0] ? rc_ctx.err.code : "io_error");
                    snprintf(x.msg, sizeof x.msg, "fold: %s", rc_ctx.err.msg);
                    break;
                }
                fold_err = 1;
            }
        }
        if (x.code[0]) {
            jw_end_obj(w);
            buf_free(&detail);
            for (int i = 0; i < nstores; i++) chain_free(&chains[i]);
            break;
        }
        if (fold_err) {
            conflict = 1;
            buf_printf(&detail, "history could not be folded: %s; ", rc_ctx.err.msg);
        }
        /* membership of the head assignment among the supplied stores */
        int missing = 0, lagging = 0;
        {
            /* the folded (current) name, which a dir-rename may have changed, and the bin state */
            sqlite3_stmt *nq = rb_prep(&x, "SELECT name, trash_id FROM dirs WHERE dir_id=?");
            if (nq) sqlite3_bind_text(nq, 1, did, -1, SQLITE_TRANSIENT);
            int has = rb_step(&x, nq, "dirs name") == SQLITE_ROW;
            jw_str(w, "name", has ? (const char *)sqlite3_column_text(nq, 0) : L->recs[0].name);
            const char *bin = has ? (const char *)sqlite3_column_text(nq, 1) : NULL;
            if (bin && !strcmp(bin, OKD_PURGED_DIR)) jw_bool(w, "purged", 1);
            else if (bin && *bin) jw_str(w, "trash_id", bin);
            sqlite3_finalize(nq);
        }
        jw_arr(w, "missing_stores");
        for (int m = 0; m < head->nstores; m++) {
            int found = -1;
            for (int i = 0; i < nstores; i++)
                if (!strcmp(ss[i].st.id, head->stores[m])) found = i;
            if (found < 0) {
                missing++;
                jw_str(w, NULL, head->stores[m]);
            } else if (chains[found].n < L->n || chains[found].damaged) lagging++;
        }
        jw_end_arr(w);
        /* verify that every live file has at least one verified copy among the supplied stores */
        long long nofile = 0, partial_copies = 0;
        sqlite3_stmt *q = rb_prep(&x, OKD_Q_RETAINED); /* live files and the bin */
        sqlite3_bind_text(q, 1, did, -1, SQLITE_TRANSIENT);
        while (rb_step(&x, q, "entries") == SQLITE_ROW) {
            const char *obj = (const char *)sqlite3_column_text(q, 0);
            long long size = sqlite3_column_int64(q, 1);
            int ok = 0, member_bad = 0;
            for (int i = 0; i < nstores; i++) {
                okd_err e;
                int is_mem = 0;
                for (int m = 0; m < head->nstores; m++)
                    if (!strcmp(head->stores[m], ss[i].st.id)) is_mem = 1;
                if (!is_mem && !chains[i].n) continue;
                int v = store_verify_object(&ss[i].st, obj, size, &e);
                if (v == 1) ok++;
                else if (is_mem) member_bad = 1;
            }
            if (!ok) nofile++;
            if (member_bad) partial_copies++;
        }
        sqlite3_finalize(q);
        /* fences are evidence too: an unfinished rebalance toward a store that was not supplied, or
         * a retirement newer than the head, means a newer generation may exist elsewhere */
        int fence_unknown = 0;
        for (int i = 0; i < nstores; i++) {
            const char *fnames[2] = {"freeze.json", "retired.json"};
            for (int f = 0; f < 2; f++) {
                char rel[256];
                snprintf(rel, sizeof rel, "dirs/%s/%s", did, fnames[f]);
                okd_buf fb;
                buf_init(&fb);
                okd_err fe;
                int fr = read_file_at(ss[i].st.fd, rel, 4096, &fb, &fe);
                if (fr < 0) fence_unknown = 1; /* unreadable fence: uncertainty, never "current" */
                if (fr == 1) {
                    jnode *j = json_parse(fb.p, fb.len, NULL);
                    long long fg = -1;
                    if (jint(j, "generation", &fg)) fg = -1;
                    const char *ns = jstr(j, "new_store");
                    int ns_supplied = 0;
                    for (int k2 = 0; ns && k2 < nstores; k2++)
                        if (!strcmp(ss[k2].st.id, ns)) ns_supplied = 1;
                    if (!j || fg < 0) fence_unknown = 1;                      /* unreadable fence */
                    else if (f == 0 && fg >= head->gen && !ns_supplied) fence_unknown = 1;
                    else if (f == 1 && fg > head->gen) fence_unknown = 1;
                    json_free(j);
                }
                buf_free(&fb);
            }
        }
        if (unreadable_slot && !conflict) {
            missing = missing ? missing : 1;
            buf_printf(&detail, "a commit record on a supplied store could not be read (I/O error); rebuild again "
                                "once it reads; ");
        }
        if (fence_unknown && !conflict) {
            missing = missing ? missing : 1;
            buf_printf(&detail, "a rebalance/retirement fence points beyond generation %lld; ", head->gen);
        }
        if (conflict) {
            strcpy(state, "conflict");
            buf_puts(&detail, "supplied stores hold diverging histories; ");
        } else if (missing) {
            strcpy(state, "partial");
            buf_printf(&detail, "verified at generation %lld; latest unknown (%d assigned store(s) not supplied); ", head->gen,
                       missing);
        } else if (lagging || nofile || partial_copies || any_damaged) {
            strcpy(state, "needs_repair");
        }
        if (lagging) buf_printf(&detail, "%d member(s) lag or are damaged; ", lagging);
        if (nofile) buf_printf(&detail, "%lld file(s) have no verified copy; ", nofile);
        if (partial_copies) buf_printf(&detail, "%lld file(s) missing or corrupt on some member; ", partial_copies);
        if (strcmp(state, "ok")) complete = 0;
        q = rb_prep(&x, "UPDATE dirs SET state=?, detail=? WHERE dir_id=?");
        sqlite3_bind_text(q, 1, state, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(q, 2, buf_cstr(&detail), -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(q, 3, did, -1, SQLITE_TRANSIENT);
        rb_step(&x, q, "dirs state");
        sqlite3_finalize(q);
        /* retired stores that already carry a valid retirement fence matching their recorded retirement */
        for (int i = 0; i < nstores && !x.code[0]; i++) {
            sqlite3_stmt *rq = rb_prep(&x, "SELECT epoch, generation FROM retired WHERE dir_id=? AND store_id=?");
            if (!rq) break;
            sqlite3_bind_text(rq, 1, did, -1, SQLITE_TRANSIENT);
            sqlite3_bind_text(rq, 2, ss[i].st.id, -1, SQLITE_TRANSIENT);
            long long eps[64];
            int neps = 0;
            while (rb_step(&x, rq, "retired") == SQLITE_ROW) {
                long long ep = sqlite3_column_int64(rq, 0);
                long long rg = sqlite3_column_int64(rq, 1);
                const char *ah = (rg >= 1 && rg <= L->n) ? L->recs[rg - 1].hash : NULL;
                if (proof_retired_fence_ok(&rc_ctx, &ss[i].st, did, ep, rg, ah) == 1 && neps < 64)
                    eps[neps++] = ep;
            }
            sqlite3_finalize(rq);
            for (int e_i = 0; e_i < neps && !x.code[0]; e_i++) {
                q = rb_prep(&x, "UPDATE retired SET fenced=1 WHERE dir_id=? AND store_id=? AND epoch=?");
                sqlite3_bind_text(q, 1, did, -1, SQLITE_TRANSIENT);
                sqlite3_bind_text(q, 2, ss[i].st.id, -1, SQLITE_TRANSIENT);
                sqlite3_bind_int64(q, 3, eps[e_i]);
                rb_step(&x, q, "retired");
                sqlite3_finalize(q);
            }
        }
        jw_str(w, "state", state);
        jw_int(w, "generation", head->gen);
        jw_str(w, "head", head->hash);
        jw_bool(w, "latest_unknown", !strcmp(state, "partial"));
        jw_str(w, "detail", buf_cstr(&detail));
        jw_end_obj(w);
        q = rb_prep(&x, "INSERT OR REPLACE INTO rebuild_report(dir_id, report) VALUES(?,?)");
        sqlite3_bind_text(q, 1, did, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(q, 2, buf_cstr(&detail), -1, SQLITE_TRANSIENT);
        rb_step(&x, q, "rebuild_report");
        sqlite3_finalize(q);
        buf_free(&detail);
        for (int i = 0; i < nstores; i++) chain_free(&chains[i]);
    }
    free(chains);
    jw_end_arr(&c->out);
    jw_free(&rc_ctx.out);
    rb_meta(&x, "rebuild_complete", complete ? "1" : "0");
    okd_progress("Committing candidate database", 95, 0, 0, "Writing and syncing candidate database");
    if (x.code[0]) {
        sqlite3_exec(db, "ROLLBACK", NULL, NULL, NULL);
        okd_fail(&c->err, x.code, "build candidate (nothing published): %s", x.msg);
        goto out;
    }
    {
        int crc = sqlite3_exec(db, "COMMIT", NULL, NULL, NULL);
        if (crc != SQLITE_OK) {
            db_fail(&c->err, db, crc, "write candidate", NULL);
            goto out;
        }
    }
    sqlite3_close(db);
    db = NULL;
    int bfd = open(building, O_RDONLY | O_CLOEXEC);
    if (bfd < 0 || fsync(bfd) != 0) {
        if (bfd >= 0) close(bfd);
        okd_fail(&c->err, "io_error", "fsync candidate");
        goto out;
    }
    close(bfd);
    if (link(building, cand) != 0) {
        okd_fail(&c->err, errno == EEXIST ? "exists" : "io_error", "publish candidate: %s", strerror(errno));
        goto out;
    }
    unlink(building);
    made = 0;
    jw_str(&c->out, "candidate", cand);
    jw_str(&c->out, "catalog_id", catalog);
    jw_bool(&c->out, "complete", complete);
    jw_arr(&c->out, "stores");
    for (int i = 0; i < nstores; i++) {
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "id", ss[i].st.id);
        jw_str(&c->out, "path", ss[i].st.path);
        jw_end_obj(&c->out);
    }
    jw_end_arr(&c->out);
    if (!complete)
        ctx_warn(c, "rebuild_incomplete",
                 "some directories are partial/unavailable/conflicting; they stay read-only after promotion until a "
                 "rebuild from all their stores is promoted");
    okd_progress("Finalizing", 100, 0, 0, complete ? "Candidate rebuild complete" : "Candidate rebuilt with warnings");
    rc = 0;
out:
    if (db) sqlite3_close(db);
    if (made) {
        char bj[PATH_MAX + 16];
        snprintf(bj, sizeof bj, "%s-journal", building);
        unlink(building);
        unlink(bj); /* our private, never-published build */
    }
    for (int i = 0; i < nstores; i++) {
        store_close(&ss[i].st);
        free(ss[i].st.path);
    }
    free(ss);
    for (size_t i = 0; i < nids; i++) free(ids[i]);
    free(ids);
    free(cand);
    return rc;
}

/* ---------------- promote ---------------- */

/* Does some recorded store of the candidate hold generation g of dir with exactly hash h?
 * 1 yes, 0 no store can tell, -1 a store holds a different record there, -2 the candidate's store
 * list could not be read (e set). */
static int ancestry_ok(sqlite3 *cdb, const char *cat, const char *did, long long g, const char *h, okd_err *e) {
    sqlite3_stmt *q = NULL;
    int result = 0, step = SQLITE_DONE;
    int prc = sqlite3_prepare_v2(cdb, "SELECT store_id, path, root_ino FROM stores WHERE path IS NOT NULL", -1, &q, NULL);
    if (prc != SQLITE_OK) {
        sqlite3_finalize(q);
        cand_fail(e, cdb, prc, "candidate stores");
        return -2;
    }
    while (result >= 0 && (step = sqlite3_step(q)) == SQLITE_ROW) {
        okd_store s;
        memset(&s, 0, sizeof s);
        s.fd = s.lock_fd = -1;
        snprintf(s.id, sizeof s.id, "%s", (const char *)sqlite3_column_text(q, 0));
        s.path = (char *)sqlite3_column_text(q, 1);
        s.ino = sqlite3_column_int64(q, 2);
        if (store_open(&s, cat, 1) != 0) continue;
        okd_record r;
        okd_err re;
        if (store_read_commit(&s, did, g, &r, &re) == 1) {
            result = !strcmp(r.hash, h) ? (result ? result : 1) : -1;
            record_free(&r);
        }
        close(s.fd);
    }
    if (result >= 0 && step != SQLITE_DONE) {
        /* a store not yet asked might hold a different record: no answer */
        cand_fail(e, cdb, step, "candidate stores");
        result = -2;
    }
    sqlite3_finalize(q);
    return result;
}

/* 0, or the failing SQLite result (a partial digest is never compared) */
static int rows_digest(sqlite3 *db, const char *sql, const char *did, okd_buf *out) {
    sqlite3_stmt *q = NULL;
    buf_reset(out);
    int rc = sqlite3_prepare_v2(db, sql, -1, &q, NULL);
    if (rc != SQLITE_OK) { sqlite3_finalize(q); return rc; }
    sqlite3_bind_text(q, 1, did, -1, SQLITE_TRANSIENT);
    while ((rc = sqlite3_step(q)) == SQLITE_ROW) {
        for (int i = 0; i < sqlite3_column_count(q); i++) {
            const unsigned char *v = sqlite3_column_text(q, i);
            buf_puts(out, v ? (const char *)v : "<null>");
            buf_puts(out, "\x1f");
        }
        buf_puts(out, "\x1e");
    }
    sqlite3_finalize(q);
    return rc == SQLITE_DONE ? 0 : rc;
}

/* The stores must still agree with the candidate's claim right now: no recorded store holds a
 * generation beyond the head, members of a directory claimed current hold exactly the head, and no
 * fence points beyond it. */
static int current_heads_ok(sqlite3 *db, const char *cat, const char *did, long long hg, const char *hh,
                            const char *dstate, okd_err *e) {
    int claims_current = !strcmp(dstate, "ok") || !strcmp(dstate, "needs_repair");
    sqlite3_stmt *sq = NULL;
    int rc = 0, step = SQLITE_DONE;
    int prc = sqlite3_prepare_v2(db, "SELECT s.store_id, s.path, s.root_ino, EXISTS(SELECT 1 FROM members m WHERE"
                                     " m.dir_id=?1 AND m.store_id=s.store_id) FROM stores s", -1, &sq, NULL);
    if (prc != SQLITE_OK) { sqlite3_finalize(sq); return cand_fail(e, db, prc, "candidate stores"); }
    sqlite3_bind_text(sq, 1, did, -1, SQLITE_TRANSIENT);
    while (rc == 0 && (step = sqlite3_step(sq)) == SQLITE_ROW) {
        int member = sqlite3_column_int(sq, 3);
        const unsigned char *path = sqlite3_column_text(sq, 1);
        okd_store s;
        memset(&s, 0, sizeof s);
        s.fd = s.lock_fd = -1;
        snprintf(s.id, sizeof s.id, "%s", (const char *)sqlite3_column_text(sq, 0));
        s.path = (char *)path;
        s.ino = sqlite3_column_int64(sq, 2);
        if (!path || store_open(&s, cat, 1) != 0) {
            if (member && claims_current)
                rc = okd_fail(e, "candidate_invalid", "member %s of %s is no longer reachable; rebuild again", s.id, did);
            continue;
        }
        char rel[256];
        long long maxg = proof_store_max_gen(&s, did);
        if (maxg < 0)
            rc = okd_fail(e, "io_error", "cannot list history of %s on store %s", did, s.id);
        else if (maxg > hg)
            rc = okd_fail(e, "candidate_invalid", "store %s now holds generation %lld of %s; rebuild again", s.id, maxg, did);
        if (!rc && member && !strcmp(dstate, "ok")) {
            okd_record r;
            okd_err re;
            int got = store_read_commit(&s, did, hg, &r, &re);
            if (got != 1 || strcmp(r.hash, hh))
                rc = okd_fail(e, "candidate_invalid", "member %s no longer holds the head of %s; rebuild again", s.id, did);
            if (got == 1) record_free(&r);
        }
        const char *fn[2] = {"freeze.json", "retired.json"};
        for (int f = 0; f < 2 && !rc; f++) {
            snprintf(rel, sizeof rel, "dirs/%s/%s", did, fn[f]);
            if (!store_exists(&s, rel)) continue;
            okd_buf b;
            buf_init(&b);
            okd_err fe;
            long long fg = -1;
            int ns_recorded = 0;
            if (read_file_at(s.fd, rel, 4096, &b, &fe) == 1) {
                jnode *j = json_parse(b.p, b.len, NULL);
                if (jint(j, "generation", &fg)) fg = -1;
                const char *ns = jstr(j, "new_store");
                if (ns) {
                    sqlite3_stmt *nq = NULL;
                    int nrc = sqlite3_prepare_v2(db, "SELECT 1 FROM stores WHERE store_id=? AND path IS NOT NULL", -1, &nq,
                                                 NULL);
                    if (nrc == SQLITE_OK) {
                        sqlite3_bind_text(nq, 1, ns, -1, SQLITE_TRANSIENT);
                        nrc = sqlite3_step(nq);
                        ns_recorded = nrc == SQLITE_ROW;
                    }
                    if (nrc != SQLITE_OK && nrc != SQLITE_ROW && nrc != SQLITE_DONE)
                        rc = cand_fail(e, db, nrc, "candidate stores");
                    sqlite3_finalize(nq);
                }
                json_free(j);
            }
            buf_free(&b);
            if (rc) break;
            /* same rule as rebuild: an active freeze toward an unrecorded store, a retirement
             * beyond the head, or an unreadable fence means the head may not be current */
            if (claims_current && (fg < 0 || (f == 0 && fg >= hg && !ns_recorded) || (f == 1 && fg > hg)))
                rc = okd_fail(e, "candidate_invalid", "store %s has a fence for %s beyond the candidate head", s.id, did);
        }
        close(s.fd);
    }
    if (rc == 0 && step != SQLITE_DONE) rc = cand_fail(e, db, step, "candidate stores"); /* never "all stores agree" */
    sqlite3_finalize(sq);
    return rc;
}

/* Re-derive every directory of the index from a verified on-store chain and compare the result
 * (entries incl. tombstones, members, head) with what the index claims. */
static int validate_index(sqlite3 *db, const char *cat, okd_err *e) {
    static const char *ENTRIES = "SELECT path, generation, object, size, deleted, attrs FROM entries WHERE dir_id=? ORDER BY path";
    static const char *MEMBERS = "SELECT pos, store_id FROM members WHERE dir_id=? ORDER BY pos";
    static const char *HEAD = "SELECT head_gen, head_hash, epoch, replicas FROM dirs WHERE dir_id=?";
    static const char *IDEM = "SELECT key, generation, txid, op, path, object, size FROM idem WHERE dir_id=? ORDER BY key";
    static const char *FOLDERS = "SELECT path, generation, attrs FROM folders WHERE dir_id=? ORDER BY path";
    static const char *TRASH = "SELECT trash_id, kind, path, generation, object, size, attrs FROM trash WHERE dir_id=?"
                               " ORDER BY trash_id, kind, path";
    static const char *TRASH_ITEMS = "SELECT trash_id, kind, path, generation, time FROM trash_items WHERE dir_id=?"
                                     " ORDER BY trash_id";
    static const char *DIRMETA = "SELECT name, trash_id, trashed_gen, trashed_at FROM dirs WHERE dir_id=?";
    sqlite3_stmt *dq = NULL;
    long long ndirs_total = 0, ndirs_done = 0;
    if (sqlite3_prepare_v2(db, "SELECT COUNT(*) FROM dirs WHERE head_gen > 0", -1, &dq, NULL) == SQLITE_OK) {
        if (sqlite3_step(dq) == SQLITE_ROW) ndirs_total = sqlite3_column_int64(dq, 0);
    }
    sqlite3_finalize(dq);
    dq = NULL;
    int rc = 0, dstep = SQLITE_DONE;
    int prc = sqlite3_prepare_v2(db, "SELECT dir_id, head_gen, head_hash, state FROM dirs WHERE head_gen > 0", -1, &dq, NULL);
    if (prc != SQLITE_OK) { sqlite3_finalize(dq); return cand_fail(e, db, prc, "candidate dirs"); }
    while (rc == 0 && (dstep = sqlite3_step(dq)) == SQLITE_ROW) {
        char did[OKD_ID_HEX + 1], hh[OKD_SHA_HEX + 1], dstate[24];
        snprintf(did, sizeof did, "%s", (const char *)sqlite3_column_text(dq, 0));
        long long hg = sqlite3_column_int64(dq, 1);
        snprintf(hh, sizeof hh, "%s", (const char *)sqlite3_column_text(dq, 2));
        snprintf(dstate, sizeof dstate, "%s", (const char *)sqlite3_column_text(dq, 3));
        ndirs_done++;
        if (ndirs_total > 0) {
            int pct = 65 + (int)((25 * ndirs_done) / ndirs_total);
            okd_progress("Validating index against stores", pct, ndirs_done, ndirs_total,
                         "Validating directory %.8s (%lld/%lld)", did, ndirs_done, ndirs_total);
        }
        if (current_heads_ok(db, cat, did, hg, hh, dstate, e)) { rc = -1; break; }
        okd_record *chain = NULL;
        sqlite3_stmt *sq = NULL;
        int sstep = sqlite3_prepare_v2(db, "SELECT store_id, path, root_ino FROM stores WHERE path IS NOT NULL", -1, &sq, NULL);
        while (sstep == SQLITE_OK && !chain && (sstep = sqlite3_step(sq)) == SQLITE_ROW) {
            sstep = SQLITE_OK;
            okd_store s;
            memset(&s, 0, sizeof s);
            s.fd = s.lock_fd = -1;
            snprintf(s.id, sizeof s.id, "%s", (const char *)sqlite3_column_text(sq, 0));
            s.path = (char *)sqlite3_column_text(sq, 1);
            s.ino = sqlite3_column_int64(sq, 2);
            if (store_open(&s, cat, 1) != 0) continue;
            okd_err le;
            if (load_chain(&s, did, hg, hh, &chain, &le) != 0) chain = NULL;
            close(s.fd);
        }
        sqlite3_finalize(sq);
        if (!chain && sstep != SQLITE_DONE) { rc = cand_fail(e, db, sstep, "candidate stores"); break; } /* not "no store verifies" */
        if (!chain) { rc = okd_fail(e, "candidate_invalid", "no recorded store verifies the history of %s", did); break; }
        okd_ctx m;
        memset(&m, 0, sizeof m);
        m.lock_fd = -1;
        if (sqlite3_open(":memory:", &m.db) != SQLITE_OK || db_schema_create(m.db, e)) {
            free_chain(chain, hg);
            if (m.db) sqlite3_close(m.db);
            rc = okd_fail(e, "internal", "validation database");
            break;
        }
        for (long long g = 1; g <= hg && rc == 0; g++)
            if (db_apply_record(&m, &chain[g - 1]))
                rc = !strcmp(m.err.code, "conflict")
                         ? okd_fail(e, "candidate_invalid", "history of %s does not fold", did)
                         : okd_fail(e, "internal", "validation database: %s", m.err.msg);
        free_chain(chain, hg);
        if (rc == 0) rc = proof_apply_detached(db, did, m.db, NULL, e); /* carried over by the promotion */
        okd_buf a, b;
        buf_init(&a);
        buf_init(&b);
        const char *qs[8] = {ENTRIES, MEMBERS, HEAD, IDEM, FOLDERS, TRASH, TRASH_ITEMS, DIRMETA};
        for (int i = 0; i < 8 && rc == 0; i++) {
            int ra = rows_digest(db, qs[i], did, &a), rb = ra ? 0 : rows_digest(m.db, qs[i], did, &b);
            if (ra) rc = cand_fail(e, db, ra, "candidate index");
            else if (rb) rc = okd_fail(e, "internal", "validation database: %s", sqlite3_errstr(rb));
            else if (strcmp(buf_cstr(&a), buf_cstr(&b)))
                rc = okd_fail(e, "candidate_invalid", "index of %s differs from its verified history", did);
        }
        buf_free(&a);
        buf_free(&b);
        sqlite3_close(m.db);
    }
    if (rc == 0 && dstep != SQLITE_DONE) rc = cand_fail(e, db, dstep, "candidate dirs"); /* never "all validated" */
    sqlite3_finalize(dq);
    return rc;
}

/* Directories the live catalog dropped with dir-forget stay dropped across a promotion. A rebuild
 * never sees the live catalog, so its candidate may list such a directory again: from a broadcast
 * hint alone (state unavailable, no history), or with its history when a store that was thought
 * lost was supplied. The first is expected and that row is left out of the installed copy; the
 * second is refused, because a promotion never brings a forgotten directory back. The receipts are
 * carried into the installed copy unchanged. */
typedef struct {
    char id[OKD_ID_HEX + 1];
    char *value; /* the receipt */
    int strip;   /* the candidate lists the directory from a hint only */
} pm_forgotten;

typedef struct {
    sqlite3 *cdb; /* the staged candidate */
    okd_err *e;
    pm_forgotten *v;
    size_t n;
} pm_forgotten_list;

static int pm_forgotten_cb(void *arg, const char *dir_id, const char *raw, const jnode *receipt) {
    pm_forgotten_list *l = arg;
    sqlite3_stmt *q = NULL;
    int rc = sqlite3_prepare_v2(l->cdb, "SELECT head_gen FROM dirs WHERE dir_id=?", -1, &q, NULL);
    if (rc == SQLITE_OK) {
        sqlite3_bind_text(q, 1, dir_id, -1, SQLITE_TRANSIENT);
        rc = sqlite3_step(q);
    }
    int present = rc == SQLITE_ROW;
    long long hg = present ? sqlite3_column_int64(q, 0) : 0;
    sqlite3_finalize(q);
    if (rc != SQLITE_ROW && rc != SQLITE_DONE) { /* never "the candidate does not hold it" */
        cand_fail(l->e, l->cdb, rc, "candidate dirs");
        return -1;
    }
    if (present && hg > 0) {
        okd_fail(l->e, "refused",
                 "candidate holds directory %s, which this catalog forgot (dir-forget): a store with its history was "
                 "supplied to the rebuild. A promotion never brings a forgotten directory back; rebuild without that store",
                 dir_id);
        return -1;
    }
    pm_forgotten *nv = realloc(l->v, (l->n + 1) * sizeof *nv);
    char *value = strdup(raw);
    if (!nv || !value) {
        if (nv) l->v = nv;
        free(value);
        okd_fail(l->e, "internal", "allocate forget receipts");
        return -1;
    }
    l->v = nv;
    pm_forgotten *f = &l->v[l->n++];
    snprintf(f->id, sizeof f->id, "%s", dir_id);
    f->value = value;
    f->strip = present;
    return 0;
}

/* inside the transaction that marks the staged copy authoritative; nonzero on any SQL failure */
static int pm_forgotten_apply(sqlite3 *ndb, const pm_forgotten_list *l) {
    for (size_t i = 0; i < l->n; i++) {
        const pm_forgotten *f = &l->v[i];
        if (f->strip) {
            sqlite3_stmt *q = NULL;
            int rc = sqlite3_prepare_v2(ndb, "DELETE FROM dirs WHERE dir_id=? AND head_gen=0", -1, &q, NULL);
            if (rc == SQLITE_OK) {
                sqlite3_bind_text(q, 1, f->id, -1, SQLITE_TRANSIENT);
                rc = sqlite3_step(q);
            }
            sqlite3_finalize(q);
            if (rc != SQLITE_DONE) return -1;
        }
        char key[sizeof OKD_FORGET_PREFIX + OKD_ID_HEX];
        snprintf(key, sizeof key, OKD_FORGET_PREFIX "%s", f->id);
        if (db_meta_set(ndb, key, f->value)) return -1;
    }
    return 0;
}

/* Bin items and binned directories that the live catalog purged while their stores were away
 * (detached_purge receipts) stay purged across a promotion: the candidate's history still lists them.
 * An item receipt is carried only while the candidate holds that item in the bin of a live directory;
 * a newer history that no longer does has settled it. A directory receipt is carried only while the
 * candidate holds the directory in the bin and, once purged, matches the receipt exactly. */
typedef struct {
    char *key, *value;
} pm_purged;

typedef struct {
    pm_purged *v;
    size_t n;
} pm_purged_list;

static void pm_purged_free(pm_purged_list *l) {
    for (size_t i = 0; i < l->n; i++) { free(l->v[i].key); free(l->v[i].value); }
    free(l->v);
    l->v = NULL;
    l->n = 0;
}

static int pm_purged_load(sqlite3 *cur, pm_purged_list *l, okd_err *e) {
    sqlite3_stmt *q = NULL;
    int rc = sqlite3_prepare_v2(cur, "SELECT key, value FROM meta WHERE key GLOB '" OKD_DETACHED_PREFIX "*' ORDER BY key", -1, &q, NULL);
    while (rc == SQLITE_OK && (rc = sqlite3_step(q)) == SQLITE_ROW) {
        rc = SQLITE_OK;
        pm_purged *nv = realloc(l->v, (l->n + 1) * sizeof *nv);
        if (nv) l->v = nv;
        pm_purged p = {strdup((const char *)sqlite3_column_text(q, 0)), strdup((const char *)sqlite3_column_text(q, 1))};
        if (!nv || !p.key || !p.value) {
            free(p.key);
            free(p.value);
            sqlite3_finalize(q);
            return okd_fail(e, "internal", "allocate purge receipts");
        }
        l->v[l->n++] = p;
    }
    sqlite3_finalize(q);
    return rc == SQLITE_DONE ? 0 : db_fail(e, cur, rc, "read live database", "purge receipts"); /* never "none" */
}

/* One directory receipt: 0 done (carried or not applicable), nonzero on any SQL failure. */
static int pm_purged_dir(okd_ctx *c, sqlite3 *ndb, const pm_purged *p) {
    const char *did = p->key + strlen(OKD_DETACHED_PREFIX);
    if (!is_hex_id(did, OKD_ID_HEX)) return 0;
    char trash[OKD_ID_HEX + 1] = "";
    okd_ctx m = {0};
    m.lock_fd = -1;
    m.db = ndb;
    sqlite3_stmt *q = NULL;
    int rc = sqlite3_prepare_v2(ndb, "SELECT trash_id FROM dirs WHERE dir_id=? AND trash_id NOT IN ('','" OKD_PURGED_DIR "')",
                                -1, &q, NULL);
    if (rc == SQLITE_OK) {
        sqlite3_bind_text(q, 1, did, -1, SQLITE_TRANSIENT);
        if ((rc = sqlite3_step(q)) == SQLITE_ROW)
            snprintf(trash, sizeof trash, "%s", (const char *)sqlite3_column_text(q, 0));
    }
    sqlite3_finalize(q);
    if (rc != SQLITE_ROW) return rc != SQLITE_DONE;
    okd_dirsum sum;
    if (sqlite3_exec(ndb, "SAVEPOINT purged_dir", NULL, NULL, NULL) != SQLITE_OK || db_meta_set(ndb, p->key, p->value) ||
        db_purge_dir_rows(&m, did, trash, 0) || proof_db_sum(ndb, did, &sum, &m.err))
        return -1;
    int match = proof_check_detached_receipt(&m, did, &sum);
    if (match < 0 && strcmp(m.err.code, "corrupt")) return -1;
    if (match != 1) {
        /* another head or a damaged receipt proves nothing about this history */
        if (sqlite3_exec(ndb, "ROLLBACK TO purged_dir", NULL, NULL, NULL) != SQLITE_OK) return -1;
        ctx_warn(c, "purge_not_carried", "the purge receipt of directory %s does not match the candidate; the directory "
                 "is in the bin again", did);
    }
    return sqlite3_exec(ndb, "RELEASE purged_dir", NULL, NULL, NULL) != SQLITE_OK;
}

/* One live-directory bin-item receipt: 0 done (carried or not applicable), nonzero on any SQL failure. */
static int pm_purged_item(okd_ctx *c, sqlite3 *ndb, const pm_purged *p) {
    const char *rest = p->key + strlen(OKD_DETACHED_PREFIX);
    if (strlen(rest) != OKD_ID_HEX + 1 + OKD_ID_HEX || rest[OKD_ID_HEX] != '/') return 0;
    char did[OKD_ID_HEX + 1], tid[OKD_ID_HEX + 1];
    memcpy(did, rest, OKD_ID_HEX);
    did[OKD_ID_HEX] = 0;
    memcpy(tid, rest + OKD_ID_HEX + 1, OKD_ID_HEX);
    tid[OKD_ID_HEX] = 0;
    if (!is_hex_id(did, OKD_ID_HEX) || !is_hex_id(tid, OKD_ID_HEX)) return 0;
    sqlite3_stmt *q = NULL;
    int rc = sqlite3_prepare_v2(ndb, "SELECT CAST(i.generation AS TEXT) FROM trash_items i JOIN dirs d USING(dir_id)"
                                     " WHERE d.trash_id='' AND i.dir_id=?1 AND i.trash_id=?2",
                                -1, &q, NULL);
    char gen[32] = "";
    if (rc == SQLITE_OK) {
        sqlite3_bind_text(q, 1, did, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(q, 2, tid, -1, SQLITE_TRANSIENT);
        if ((rc = sqlite3_step(q)) == SQLITE_ROW)
            snprintf(gen, sizeof gen, "%s", (const char *)sqlite3_column_text(q, 0));
    }
    sqlite3_finalize(q);
    if (rc != SQLITE_ROW) return rc != SQLITE_DONE;
    if (strcmp(gen, p->value)) {
        ctx_warn(c, "purge_not_carried", "the purge receipt of bin item %s in directory %s does not match the candidate; "
                 "the item is in the bin again", tid, did);
        return 0;
    }
    return db_meta_set(ndb, p->key, p->value);
}

/* inside the transaction that marks the staged copy authoritative; nonzero on any SQL failure */
static int pm_purged_apply(okd_ctx *c, sqlite3 *ndb, const pm_purged_list *l) {
    for (size_t i = 0; i < l->n; i++) {
        if (!strchr(l->v[i].key + strlen(OKD_DETACHED_PREFIX), '/')) {
            if (pm_purged_dir(c, ndb, &l->v[i])) return -1;
        } else {
            if (pm_purged_item(c, ndb, &l->v[i])) return -1;
        }
    }
    if (!l->n) return 0;
    return sqlite3_exec(ndb,
                        "DELETE FROM trash WHERE '" OKD_DETACHED_PREFIX "'||dir_id||'/'||trash_id IN (SELECT key FROM meta);"
                        "DELETE FROM trash_items WHERE '" OKD_DETACHED_PREFIX "'||dir_id||'/'||trash_id IN (SELECT key FROM meta);",
                        NULL, NULL, NULL) != SQLITE_OK;
}

static void pm_forgotten_free(pm_forgotten_list *l) {
    for (size_t i = 0; i < l->n; i++) free(l->v[i].value);
    free(l->v);
    l->v = NULL;
    l->n = 0;
}

static int copy_file_durable(const char *src, const char *dst, okd_err *e) {
    int in = open(src, O_RDONLY | O_CLOEXEC);
    if (in < 0) return okd_fail(e, "io_error", "open %s: %s", src, strerror(errno));
    int out = open(dst, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0600);
    if (out < 0) { close(in); return okd_fail(e, "io_error", "create %s: %s", dst, strerror(errno)); }
    char buf[65536];
    ssize_t n;
    int rc = 0;
    while ((n = read(in, buf, sizeof buf)) > 0)
        if (write_all(out, buf, (size_t)n)) { rc = -1; break; }
    if (n < 0 || rc || fsync(out) != 0) rc = okd_fail(e, "io_error", "copy %s: %s", src, strerror(errno));
    close(in);
    if (close(out) != 0 && !rc) rc = okd_fail(e, "io_error", "close %s", dst);
    if (rc) unlink(dst);
    return rc;
}

static int fsync_path(const char *dir) {
    int fd = open(dir, O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    if (fd < 0) return -1;
    int rc = fsync(fd);
    close(fd);
    return rc;
}

int op_promote(okd_ctx *c, const char *candidate) {
    struct stat st;
    sqlite3 *cdb = NULL, *cur = NULL;
    int rc = -1;
    char tmp[PATH_MAX] = "", backup[PATH_MAX] = "";
    pm_forgotten_list forgot = {NULL, &c->err, NULL, 0};
    pm_purged_list purged = {NULL, 0};
    if (lstat(candidate, &st) != 0 || !S_ISREG(st.st_mode))
        return okd_fail(&c->err, "candidate_invalid", "candidate is not a regular file");
    /* stage the candidate once; every check below runs on this private snapshot, which is
     * exactly what gets installed */
    okd_progress("Staging candidate", 10, 0, 0, "Staging private copy of candidate database");
    snprintf(tmp, sizeof tmp, "%s/okdisk.db.promote", c->state_dir);
    unlink(tmp);
    if (copy_file_durable(candidate, tmp, &c->err)) { tmp[0] = 0; return -1; }
    if (sqlite3_open_v2(tmp, &cdb, SQLITE_OPEN_READWRITE | SQLITE_OPEN_NOFOLLOW, NULL) != SQLITE_OK) {
        if (cdb) cand_fail(&c->err, cdb, sqlite3_extended_errcode(cdb), "open candidate");
        else okd_fail(&c->err, "io_error", "open candidate: out of memory");
        goto out;
    }
    char ver[16] = "", kind[24] = "", cat[OKD_ID_HEX + 2] = "";
    sqlite3_stmt *q = NULL;
    {
        /* every read of the candidate must complete: an I/O error is reported as itself, never as
         * a verdict (candidate_invalid) and never as a pass */
        char integ[64] = "";
        int irc = sqlite3_prepare_v2(cdb, "PRAGMA integrity_check", -1, &q, NULL);
        if (irc == SQLITE_OK && (irc = sqlite3_step(q)) == SQLITE_ROW) {
            const unsigned char *t = sqlite3_column_text(q, 0);
            snprintf(integ, sizeof integ, "%s", t ? (const char *)t : "");
        }
        if (irc != SQLITE_ROW) {
            cand_fail(&c->err, cdb, irc, "candidate integrity_check");
            sqlite3_finalize(q);
            goto out;
        }
        sqlite3_finalize(q);
        q = NULL;
        const char *keys[3] = {"schema_version", "kind", "catalog_id"};
        char *vals[3] = {ver, kind, cat};
        size_t lens[3] = {sizeof ver, sizeof kind, sizeof cat};
        int absent = 0;
        for (int i = 0; i < 3; i++) {
            int mr = db_meta_get(cdb, keys[i], vals[i], lens[i]);
            if (mr == -2) { cand_fail(&c->err, cdb, sqlite3_extended_errcode(cdb), "candidate meta"); goto out; }
            if (mr) absent = 1;
        }
        if (strcmp(integ, "ok") && db_os_error(cdb)) { /* unreadable pages, not a damaged candidate */
            okd_fail(&c->err, "io_error", "candidate integrity_check could not read the copy: %s", strerror(db_os_error(cdb)));
            goto out;
        }
        if (strcmp(integ, "ok") || absent || atoi(ver) != OKD_SCHEMA_VERSION || strcmp(kind, "candidate") ||
            !is_hex_id(cat, OKD_ID_HEX)) {
            okd_fail(&c->err, "candidate_invalid", "candidate failed validation (integrity, schema, kind or catalog id)");
            goto out;
        }
    }
    /* every recorded store path must still carry the expected identity */
    okd_progress("Validating candidate stores", 25, 0, 0, "Verifying store identities in candidate");
    {
        int step = sqlite3_prepare_v2(cdb, "SELECT store_id, path, root_ino FROM stores WHERE path IS NOT NULL", -1, &q, NULL);
        while (step == SQLITE_OK && (step = sqlite3_step(q)) == SQLITE_ROW) {
            step = SQLITE_OK;
            okd_store s;
            memset(&s, 0, sizeof s);
            s.fd = s.lock_fd = -1;
            snprintf(s.id, sizeof s.id, "%s", (const char *)sqlite3_column_text(q, 0));
            s.path = (char *)sqlite3_column_text(q, 1);
            s.ino = sqlite3_column_int64(q, 2);
            int ok = store_open(&s, cat, 1) == 0;
            if (s.fd >= 0) close(s.fd);
            if (!ok) {
                okd_fail(&c->err, "candidate_invalid", "store %s at %s no longer matches (%s)", s.id, s.path, s.reason);
                sqlite3_finalize(q);
                goto out;
            }
        }
        if (step != SQLITE_DONE) { /* not every store was checked */
            cand_fail(&c->err, cdb, step, "candidate stores");
            sqlite3_finalize(q);
            goto out;
        }
        sqlite3_finalize(q);
        q = NULL;
    }

    /* compare with the live catalog: never regress or replace a different catalog. A live database
     * that is damaged (SQLITE_CORRUPT / NOTADB) or has no catalog id is backed up and replaced, with
     * a warning; any other failure to read it (EIO, a lock, NOMEM) refuses: the comparison that
     * protects acknowledged data has not been made. */
    if (stat(c->db_path, &st) == 0) {
        okd_progress("Checking live catalog", 42, 0, 0, "Comparing candidate against live catalog");
        char jpath[PATH_MAX];
        if (sqlite3_open_v2(c->db_path, &cur, SQLITE_OPEN_READWRITE | SQLITE_OPEN_NOFOLLOW, NULL) == SQLITE_OK) {
            char curcat[OKD_ID_HEX + 2] = "";
            long long ndirs = -1, nst = -1, npend = 0, ntr = 0;
            int damaged = 0, lrc;
            static const char *CNT[2] = {"SELECT (SELECT COUNT(*) FROM dirs),(SELECT COUNT(*) FROM stores)",
                                         "SELECT (SELECT COUNT(*) FROM pending),(SELECT COUNT(*) FROM transitions WHERE"
                                         " phase IN ('frozen','staged','cutover'))"};
            for (int k = 0; k < 2 && !damaged; k++) {
                q = NULL;
                lrc = sqlite3_prepare_v2(cur, CNT[k], -1, &q, NULL);
                if (lrc == SQLITE_OK && (lrc = sqlite3_step(q)) == SQLITE_ROW) {
                    if (k == 0) { ndirs = sqlite3_column_int64(q, 0); nst = sqlite3_column_int64(q, 1); }
                    else { npend = sqlite3_column_int64(q, 0); ntr = sqlite3_column_int64(q, 1); }
                } else if (!strcmp(db_err_code(cur, lrc), "corrupt")) {
                    damaged = 1;
                } else {
                    db_fail(&c->err, cur, lrc == SQLITE_DONE ? SQLITE_ERROR : lrc, "read live database", NULL);
                    sqlite3_finalize(q);
                    goto out;
                }
                sqlite3_finalize(q);
                q = NULL;
            }
            if (npend || ntr) {
                okd_fail(&c->err, "refused",
                         "live database has %lld in-doubt decision(s) and %lld unfinished rebalance(s); resolve them "
                         "(repair / rebalance) instead of replacing the database", npend, ntr);
                goto out;
            }
            int mr = damaged ? -1 : db_meta_get(cur, "catalog_id", curcat, sizeof curcat);
            if (mr == -2) {
                lrc = sqlite3_extended_errcode(cur);
                if (strcmp(db_err_code(cur, lrc), "corrupt")) {
                    db_fail(&c->err, cur, lrc, "read live database", "catalog id");
                    goto out;
                }
            }
            if (damaged || ndirs < 0 || mr) {
                ctx_warn(c, "live_db_unreadable", "existing database is unreadable; it is backed up and replaced");
            } else if (strcmp(curcat, cat)) {
                if (ndirs || nst) {
                    okd_fail(&c->err, "candidate_invalid", "candidate belongs to a different catalog than the live database");
                    goto out;
                }
                ctx_warn(c, "replacing_empty_catalog", "live database was empty with a different catalog id");
            } else {
                lrc = sqlite3_prepare_v2(cur, "SELECT dir_id, head_gen, head_hash FROM dirs", -1, &q, NULL);
                while (lrc == SQLITE_OK && (lrc = sqlite3_step(q)) == SQLITE_ROW) {
                    lrc = SQLITE_OK;
                    const char *did = (const char *)sqlite3_column_text(q, 0);
                    long long g = sqlite3_column_int64(q, 1);
                    const char *h = (const char *)sqlite3_column_text(q, 2);
                    sqlite3_stmt *q2 = NULL;
                    int bad = 0;
                    int crc = sqlite3_prepare_v2(cdb, "SELECT head_gen, head_hash FROM dirs WHERE dir_id=?", -1, &q2, NULL);
                    if (crc == SQLITE_OK) {
                        sqlite3_bind_text(q2, 1, did, -1, SQLITE_TRANSIENT);
                        crc = sqlite3_step(q2);
                    }
                    if (crc == SQLITE_DONE) bad = 1; /* genuinely absent from the candidate */
                    else if (crc != SQLITE_ROW) {
                        cand_fail(&c->err, cdb, crc, "candidate dirs");
                        sqlite3_finalize(q2);
                        sqlite3_finalize(q);
                        goto out;
                    } else {
                        long long cg = sqlite3_column_int64(q2, 0);
                        if (cg < g || (cg == g && strcmp((const char *)sqlite3_column_text(q2, 1), h))) bad = 1;
                        /* ahead of the live head: the live head must be an ancestor of the candidate's */
                        else if (cg > g && g > 0) {
                            int an = ancestry_ok(cdb, cat, did, g, h, &c->err);
                            if (an == -2) { sqlite3_finalize(q2); sqlite3_finalize(q); goto out; }
                            if (an != 1) bad = 1;
                        }
                    }
                    sqlite3_finalize(q2);
                    if (bad && g > 0) {
                        okd_fail(&c->err, "regression_refused",
                                 "candidate is behind or diverges from the live database for directory %s", did);
                        sqlite3_finalize(q);
                        goto out;
                    }
                }
                sqlite3_finalize(q);
                q = NULL;
                if (lrc != SQLITE_DONE) {
                    /* the live heads were not all compared: never "no regression" */
                    if (!strcmp(db_err_code(cur, lrc), "corrupt"))
                        okd_fail(&c->err, "corrupt",
                                 "live database is damaged part-way through its directory list; move it aside "
                                 "(it is not replaced while part of it is readable)");
                    else
                        db_fail(&c->err, cur, lrc, "read live database", "dirs");
                    goto out;
                }
                /* what the live catalog forgot (dir-forget) is not brought back by the candidate */
                forgot.cdb = cdb;
                if (proof_forgotten_each(cur, &c->err, pm_forgotten_cb, &forgot)) goto out;
                if (pm_purged_load(cur, &purged, &c->err)) goto out;
            }
            sqlite3_close(cur);
            cur = NULL;
        } else {
            /* only a file SQLite cannot use as a database is replaced; an OS error opening it refuses */
            int orc = cur ? sqlite3_extended_errcode(cur) : SQLITE_NOMEM;
            if (strcmp(db_err_code(cur, orc), "corrupt")) {
                db_fail(&c->err, cur, orc, "open live database", NULL);
                goto out;
            }
            ctx_warn(c, "live_db_unreadable", "existing database cannot be opened; it is backed up and replaced");
        }
        snprintf(jpath, sizeof jpath, "%s-journal", c->db_path);
        if (stat(jpath, &st) == 0) {
            okd_fail(&c->err, "refused", "live database has a hot journal; open it once (status) before promoting");
            goto out;
        }
        char bdir[PATH_MAX], rid[OKD_ID_HEX + 1];
        okd_progress("Backing up live catalog", 58, 0, 0, "Creating durable backup of live catalog");
        snprintf(bdir, sizeof bdir, "%s/backups", c->state_dir);
        if (mkdir(bdir, 0700) != 0 && errno != EEXIST) { okd_fail(&c->err, "io_error", "create backups dir"); goto out; }
        if (okd_random_id(rid, &c->err)) goto out;
        int bl = snprintf(backup, sizeof backup, "%s/okdisk-%lld-%.8s.db", bdir, okd_now(), rid);
        if (bl < 0 || (size_t)bl >= sizeof backup) { okd_fail(&c->err, "io_error", "backup path too long"); goto out; }
        if (copy_file_durable(c->db_path, backup, &c->err)) goto out;
        if (fsync_path(bdir) != 0) { okd_fail(&c->err, "io_error", "fsync backups directory: %s", strerror(errno)); goto out; }
    }
    sqlite3 *ndb = cdb;
    cdb = NULL;
    sqlite3_exec(ndb, "PRAGMA journal_mode=DELETE; PRAGMA synchronous=FULL;", NULL, NULL, NULL);
    char now[32];
    snprintf(now, sizeof now, "%lld", okd_now());
    if (sqlite3_exec(ndb, "BEGIN", NULL, NULL, NULL) != SQLITE_OK || db_meta_set(ndb, "kind", "authoritative") ||
        db_meta_set(ndb, "promoted_at", now) || pm_forgotten_apply(ndb, &forgot) ||
        pm_purged_apply(c, ndb, &purged) ||
        sqlite3_exec(ndb, "COMMIT", NULL, NULL, NULL) != SQLITE_OK) {
        db_fail(&c->err, ndb, sqlite3_extended_errcode(ndb), "mark promoted copy", NULL);
        sqlite3_exec(ndb, "ROLLBACK", NULL, NULL, NULL);
        sqlite3_close(ndb);
        goto out;
    }
    {
        char integ[16] = "";
        sqlite3_stmt *iq = NULL;
        int irc = sqlite3_prepare_v2(ndb, "PRAGMA integrity_check", -1, &iq, NULL);
        if (irc == SQLITE_OK && (irc = sqlite3_step(iq)) == SQLITE_ROW) {
            const unsigned char *t = sqlite3_column_text(iq, 0);
            snprintf(integ, sizeof integ, "%s", t ? (const char *)t : "");
        }
        sqlite3_finalize(iq);
        if (irc != SQLITE_ROW || (strcmp(integ, "ok") && db_os_error(ndb))) {
            if (irc != SQLITE_ROW) cand_fail(&c->err, ndb, irc, "promoted copy integrity_check");
            else okd_fail(&c->err, "io_error", "promoted copy integrity_check could not read it: %s", strerror(db_os_error(ndb)));
            sqlite3_close(ndb);
            goto out;
        }
        /* validate the exact bytes that will be installed */
        if (strcmp(integ, "ok") || validate_index(ndb, cat, &c->err)) {
            sqlite3_close(ndb);
            if (!c->err.code[0]) okd_fail(&c->err, "candidate_invalid", "installed copy failed validation");
            goto out;
        }
    }
    sqlite3_close(ndb);
    int fd = open(tmp, O_RDONLY | O_CLOEXEC);
    if (fd < 0 || fsync(fd) != 0) { if (fd >= 0) close(fd); okd_fail(&c->err, "io_error", "fsync promoted copy"); goto out; }
    close(fd);
    okd_crashpoint("promote_before_rename");
    okd_progress("Installing catalog", 95, 0, 0, "Replacing live catalog atomically");
    if (rename(tmp, c->db_path) != 0) { okd_fail(&c->err, "io_error", "install database: %s", strerror(errno)); goto out; }
    tmp[0] = 0;
    if (fsync_path(c->state_dir) != 0) {
        jw_str(&c->out, "backup", backup[0] ? backup : NULL);
        okd_fail(&c->err, "in_doubt", "database installed but the state directory could not be synced: %s; "
                 "verify with status (backup kept)", strerror(errno));
        goto out;
    }
    jw_str(&c->out, "catalog_id", cat);
    jw_str(&c->out, "backup", backup[0] ? backup : NULL);
    jw_str(&c->out, "database", c->db_path);
    okd_progress("Finalizing", 100, 0, 0, "Catalog promoted");
    rc = 0;
out:
    pm_forgotten_free(&forgot);
    pm_purged_free(&purged);
    if (cdb) sqlite3_close(cdb);
    if (cur) sqlite3_close(cur);
    if (tmp[0]) unlink(tmp);
    return rc;
}
