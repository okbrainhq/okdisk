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
    long long maxg;    /* highest commit slot present on the store */
    int present;       /* store has the directory */
} rb_chain;

static int cmp_ll(const void *a, const void *b) {
    long long x = *(const long long *)a, y = *(const long long *)b;
    return x < y ? -1 : x > y;
}

/* read a store's chain for dir: contiguous, hash-linked from generation 1 */
static void read_store_chain(rb_store *s, const char *catalog, const char *dir_id, rb_chain *ch) {
    memset(ch, 0, sizeof *ch);
    char rel[256];
    snprintf(rel, sizeof rel, "dirs/%s/commits", dir_id);
    int fd = openat(s->st.fd, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) {
        snprintf(rel, sizeof rel, "dirs/%s", dir_id);
        ch->present = store_exists(&s->st, rel);
        return;
    }
    ch->present = 1;
    DIR *dh = fdopendir(fd);
    if (!dh) { close(fd); return; }
    long long *gens = NULL;
    size_t ng = 0, cap = 0;
    struct dirent *de;
    while ((de = readdir(dh))) {
        size_t l = strlen(de->d_name);
        if (l != 25 || strcmp(de->d_name + 20, ".json")) continue;
        char *end;
        long long g = strtoll(de->d_name, &end, 10);
        if (end != de->d_name + 20 || g < 1) continue;
        if (ng == cap) { cap = cap ? cap * 2 : 64; gens = realloc(gens, cap * sizeof *gens); }
        gens[ng++] = g;
    }
    closedir(dh);
    if (!ng) { free(gens); return; }
    qsort(gens, ng, sizeof *gens, cmp_ll);
    long long maxg = gens[ng - 1];
    free(gens);
    ch->maxg = maxg;
    ch->recs = calloc((size_t)maxg, sizeof *ch->recs);
    for (long long g = 1; g <= maxg; g++) {
        okd_err e;
        okd_record *r = &ch->recs[g - 1];
        if (store_read_commit(&s->st, dir_id, g, r, &e) != 1) break;
        if (strcmp(r->catalog_id, catalog) || (g > 1 && strcmp(r->parent, ch->recs[g - 2].hash))) {
            record_free(r);
            break;
        }
        ch->n = g;
    }
    if (ch->n < maxg) ch->damaged = 1;
}

/* Do commit slots from..to on store s agree with the verified chain L? Returns 1 when every
 * present slot reads and is byte-identical to L's record (so nothing lies beyond L either); 0 when
 * a slot differs, lies beyond L, or is damaged (corrupt); -1 when a slot cannot be read (I/O error,
 * so nothing can be concluded) and nothing else disagreed. require_all: a missing slot also fails
 * with 0 (a gap is not proof). */
static int suffix_agrees(rb_store *s, const char *dir_id, long long from, long long to, const rb_chain *L,
                         int require_all) {
    int unreadable = 0;
    for (long long g = from; g <= to; g++) {
        okd_record r;
        okd_err e = {{0}, {0}};
        int rc = store_read_commit(&s->st, dir_id, g, &r, &e);
        if (rc == 0) {
            if (require_all) return 0;
            continue;
        }
        if (rc < 0) {
            if (strcmp(e.code, "io_error")) return 0;
            unreadable = 1;
            continue;
        }
        int same = g <= L->n && !strcmp(r.hash, L->recs[g - 1].hash);
        record_free(&r);
        if (!same) return 0;
    }
    return unreadable ? -1 : 1;
}

static void chain_free(rb_chain *ch) {
    free_chain(ch->recs, ch->n);
    ch->recs = NULL;
}

static void list_ids(int storefd, const char *sub, const char *suffix, char ***ids, size_t *n, size_t *cap) {
    int fd = openat(storefd, sub, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return;
    DIR *dh = fdopendir(fd);
    if (!dh) { close(fd); return; }
    struct dirent *de;
    while ((de = readdir(dh))) {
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
    for (int i = 0; i < nstores; i++) {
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
    if (sqlite3_open_v2(building, &db, SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE | SQLITE_OPEN_NOFOLLOW, NULL) != SQLITE_OK) {
        okd_fail(&c->err, "io_error", "create candidate: %s", db ? sqlite3_errmsg(db) : "?");
        goto out;
    }
    made = 1;
    if (db_schema_create(db, &c->err)) goto out;
    okd_ctx rc_ctx;
    memset(&rc_ctx, 0, sizeof rc_ctx);
    rc_ctx.db = db;
    rc_ctx.lock_fd = -1;
    jw_init(&rc_ctx.out);
    sqlite3_exec(db, "BEGIN", NULL, NULL, NULL);
    db_meta_set(db, "catalog_id", catalog);
    db_meta_set(db, "kind", "candidate");
    char tbuf[32];
    snprintf(tbuf, sizeof tbuf, "%lld", okd_now());
    db_meta_set(db, "rebuilt_at", tbuf);
    for (int i = 0; i < nstores; i++) {
        sqlite3_stmt *q = NULL;
        sqlite3_prepare_v2(db, "INSERT INTO stores(store_id,path,root_ino,root_dev,registered_at) VALUES(?,?,?,?,?)", -1, &q, NULL);
        sqlite3_bind_text(q, 1, ss[i].st.id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(q, 2, ss[i].st.path, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(q, 3, ss[i].st.ino);
        sqlite3_bind_int64(q, 4, ss[i].st.dev);
        sqlite3_bind_int64(q, 5, okd_now() + i);
        sqlite3_step(q);
        sqlite3_finalize(q);
        list_ids(ss[i].st.fd, "dirs", NULL, &ids, &nids, &capids);
        list_ids(ss[i].st.fd, "catalog", ".json", &ids, &nids, &capids);
    }
    int complete = 1;
    jw_arr(&c->out, "dirs");
    rb_chain *chains = calloc((size_t)nstores, sizeof *chains);
    for (size_t k = 0; k < nids; k++) {
        const char *did = ids[k];
        int longest = -1, conflict = 0, any_damaged = 0, unreadable_slot = 0;
        for (int i = 0; i < nstores; i++) {
            read_store_chain(&ss[i], catalog, did, &chains[i]);
            if (chains[i].damaged) any_damaged = 1;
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
            sqlite3_stmt *q = NULL;
            sqlite3_prepare_v2(db, "INSERT OR IGNORE INTO dirs(dir_id,name,replicas,epoch,head_gen,head_hash,state,detail)"
                                   " VALUES(?,?,?,0,0,'','unavailable','no supplied store holds this directory')", -1, &q, NULL);
            sqlite3_bind_text(q, 1, did, -1, SQLITE_TRANSIENT);
            char nm2[OKD_MAX_NAME + 48];
            snprintf(nm2, sizeof nm2, "%s~%.8s", hname, did);
            sqlite3_bind_text(q, 2, nm2, -1, SQLITE_TRANSIENT);
            sqlite3_bind_int64(q, 3, hr);
            sqlite3_step(q);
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
                             suffix_agrees(&ss[i], did, t + 1, chains[i].maxg, L, 1) == 1;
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
            int sa = suffix_agrees(&ss[i], did, t + 2, chains[i].maxg, L, 0);
            if (sa == 0) conflict = 1;
            else if (sa < 0) unreadable_slot = 1;
        }
        okd_record *head = &L->recs[L->n - 1];
        /* fold the verified history into the candidate index */
        int fold_err = 0;
        for (long long g = 1; g <= L->n && !fold_err; g++) {
            okd_record *r = &L->recs[g - 1];
            if (!strcmp(r->op, "create")) {
                sqlite3_stmt *q = NULL;
                sqlite3_prepare_v2(db, "SELECT 1 FROM dirs WHERE name=?", -1, &q, NULL);
                sqlite3_bind_text(q, 1, r->name, -1, SQLITE_TRANSIENT);
                int taken = sqlite3_step(q) == SQLITE_ROW;
                sqlite3_finalize(q);
                if (taken) {
                    char *nn = malloc(strlen(r->name) + 16);
                    sprintf(nn, "%s~%.8s", r->name, did);
                    free(r->name);
                    r->name = nn;
                }
            }
            if (db_apply_record(&rc_ctx, r)) fold_err = 1;
        }
        if (fold_err) {
            conflict = 1;
            buf_printf(&detail, "history could not be folded: %s; ", rc_ctx.err.msg);
        }
        /* membership of the head assignment among the supplied stores */
        int missing = 0, lagging = 0;
        jw_str(w, "name", L->recs[0].name);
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
        sqlite3_stmt *q = NULL;
        sqlite3_prepare_v2(db, "SELECT object, size FROM entries WHERE dir_id=? AND deleted=0", -1, &q, NULL);
        sqlite3_bind_text(q, 1, did, -1, SQLITE_TRANSIENT);
        while (sqlite3_step(q) == SQLITE_ROW) {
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
        sqlite3_prepare_v2(db, "UPDATE dirs SET state=?, detail=? WHERE dir_id=?", -1, &q, NULL);
        sqlite3_bind_text(q, 1, state, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(q, 2, buf_cstr(&detail), -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(q, 3, did, -1, SQLITE_TRANSIENT);
        sqlite3_step(q);
        sqlite3_finalize(q);
        /* retired stores that already carry their fence */
        for (int i = 0; i < nstores; i++) {
            char rel[256];
            snprintf(rel, sizeof rel, "dirs/%s/retired.json", did);
            if (!store_exists(&ss[i].st, rel)) continue;
            sqlite3_prepare_v2(db, "UPDATE retired SET fenced=1 WHERE dir_id=? AND store_id=?", -1, &q, NULL);
            sqlite3_bind_text(q, 1, did, -1, SQLITE_TRANSIENT);
            sqlite3_bind_text(q, 2, ss[i].st.id, -1, SQLITE_TRANSIENT);
            sqlite3_step(q);
            sqlite3_finalize(q);
        }
        jw_str(w, "state", state);
        jw_int(w, "generation", head->gen);
        jw_str(w, "head", head->hash);
        jw_bool(w, "latest_unknown", !strcmp(state, "partial"));
        jw_str(w, "detail", buf_cstr(&detail));
        jw_end_obj(w);
        sqlite3_prepare_v2(db, "INSERT OR REPLACE INTO rebuild_report(dir_id, report) VALUES(?,?)", -1, &q, NULL);
        sqlite3_bind_text(q, 1, did, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(q, 2, buf_cstr(&detail), -1, SQLITE_TRANSIENT);
        sqlite3_step(q);
        sqlite3_finalize(q);
        buf_free(&detail);
        for (int i = 0; i < nstores; i++) chain_free(&chains[i]);
    }
    free(chains);
    jw_end_arr(&c->out);
    jw_free(&rc_ctx.out);
    db_meta_set(db, "rebuild_complete", complete ? "1" : "0");
    if (sqlite3_exec(db, "COMMIT", NULL, NULL, NULL) != SQLITE_OK) {
        okd_fail(&c->err, "io_error", "write candidate: %s", sqlite3_errmsg(db));
        goto out;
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
    rc = 0;
out:
    if (db) sqlite3_close(db);
    if (made) unlink(building);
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
 * 1 yes, 0 no store can tell, -1 a store holds a different record there. */
static int ancestry_ok(sqlite3 *cdb, const char *cat, const char *did, long long g, const char *h) {
    sqlite3_stmt *q = NULL;
    int result = 0;
    sqlite3_prepare_v2(cdb, "SELECT store_id, path, root_ino FROM stores WHERE path IS NOT NULL", -1, &q, NULL);
    while (q && sqlite3_step(q) == SQLITE_ROW && result >= 0) {
        okd_store s;
        memset(&s, 0, sizeof s);
        s.fd = s.lock_fd = -1;
        snprintf(s.id, sizeof s.id, "%s", (const char *)sqlite3_column_text(q, 0));
        s.path = (char *)sqlite3_column_text(q, 1);
        s.ino = sqlite3_column_int64(q, 2);
        if (store_open(&s, cat, 1) != 0) continue;
        okd_record r;
        okd_err e;
        if (store_read_commit(&s, did, g, &r, &e) == 1) {
            result = !strcmp(r.hash, h) ? (result ? result : 1) : -1;
            record_free(&r);
        }
        close(s.fd);
    }
    sqlite3_finalize(q);
    return result;
}

static void rows_digest(sqlite3 *db, const char *sql, const char *did, okd_buf *out) {
    sqlite3_stmt *q = NULL;
    buf_reset(out);
    if (sqlite3_prepare_v2(db, sql, -1, &q, NULL) != SQLITE_OK) { buf_puts(out, "!prepare"); return; }
    sqlite3_bind_text(q, 1, did, -1, SQLITE_TRANSIENT);
    while (sqlite3_step(q) == SQLITE_ROW) {
        for (int i = 0; i < sqlite3_column_count(q); i++) {
            const unsigned char *v = sqlite3_column_text(q, i);
            buf_puts(out, v ? (const char *)v : "<null>");
            buf_puts(out, "\x1f");
        }
        buf_puts(out, "\x1e");
    }
    sqlite3_finalize(q);
}

/* The stores must still agree with the candidate's claim right now: no recorded store holds a
 * generation beyond the head, members of a directory claimed current hold exactly the head, and no
 * fence points beyond it. */
static int current_heads_ok(sqlite3 *db, const char *cat, const char *did, long long hg, const char *hh,
                            const char *dstate, okd_err *e) {
    int claims_current = !strcmp(dstate, "ok") || !strcmp(dstate, "needs_repair");
    sqlite3_stmt *sq = NULL;
    int rc = 0;
    sqlite3_prepare_v2(db, "SELECT s.store_id, s.path, s.root_ino, EXISTS(SELECT 1 FROM members m WHERE m.dir_id=?1"
                           " AND m.store_id=s.store_id) FROM stores s", -1, &sq, NULL);
    sqlite3_bind_text(sq, 1, did, -1, SQLITE_TRANSIENT);
    while (sq && rc == 0 && sqlite3_step(sq) == SQLITE_ROW) {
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
        commit_rel(did, hg + 1, rel);
        if (store_exists(&s, rel))
            rc = okd_fail(e, "candidate_invalid", "store %s now holds a newer generation of %s; rebuild again", s.id, did);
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
                    sqlite3_prepare_v2(db, "SELECT 1 FROM stores WHERE store_id=? AND path IS NOT NULL", -1, &nq, NULL);
                    sqlite3_bind_text(nq, 1, ns, -1, SQLITE_TRANSIENT);
                    ns_recorded = sqlite3_step(nq) == SQLITE_ROW;
                    sqlite3_finalize(nq);
                }
                json_free(j);
            }
            buf_free(&b);
            /* same rule as rebuild: an active freeze toward an unrecorded store, a retirement
             * beyond the head, or an unreadable fence means the head may not be current */
            if (claims_current && (fg < 0 || (f == 0 && fg >= hg && !ns_recorded) || (f == 1 && fg > hg)))
                rc = okd_fail(e, "candidate_invalid", "store %s has a fence for %s beyond the candidate head", s.id, did);
        }
        close(s.fd);
    }
    sqlite3_finalize(sq);
    return rc;
}

/* Re-derive every directory of the index from a verified on-store chain and compare the result
 * (entries incl. tombstones, members, head) with what the index claims. */
static int validate_index(sqlite3 *db, const char *cat, okd_err *e) {
    static const char *ENTRIES = "SELECT path, generation, object, size, deleted FROM entries WHERE dir_id=? ORDER BY path";
    static const char *MEMBERS = "SELECT pos, store_id FROM members WHERE dir_id=? ORDER BY pos";
    static const char *HEAD = "SELECT head_gen, head_hash, epoch, replicas FROM dirs WHERE dir_id=?";
    static const char *IDEM = "SELECT key, generation, txid, op, path, object, size FROM idem WHERE dir_id=? ORDER BY key";
    sqlite3_stmt *dq = NULL;
    int rc = 0;
    sqlite3_prepare_v2(db, "SELECT dir_id, head_gen, head_hash, state FROM dirs WHERE head_gen > 0", -1, &dq, NULL);
    while (dq && rc == 0 && sqlite3_step(dq) == SQLITE_ROW) {
        char did[OKD_ID_HEX + 1], hh[OKD_SHA_HEX + 1], dstate[24];
        snprintf(did, sizeof did, "%s", (const char *)sqlite3_column_text(dq, 0));
        long long hg = sqlite3_column_int64(dq, 1);
        snprintf(hh, sizeof hh, "%s", (const char *)sqlite3_column_text(dq, 2));
        snprintf(dstate, sizeof dstate, "%s", (const char *)sqlite3_column_text(dq, 3));
        if (current_heads_ok(db, cat, did, hg, hh, dstate, e)) { rc = -1; break; }
        okd_record *chain = NULL;
        sqlite3_stmt *sq = NULL;
        sqlite3_prepare_v2(db, "SELECT store_id, path, root_ino FROM stores WHERE path IS NOT NULL", -1, &sq, NULL);
        while (sq && !chain && sqlite3_step(sq) == SQLITE_ROW) {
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
            if (db_apply_record(&m, &chain[g - 1])) rc = okd_fail(e, "candidate_invalid", "history of %s does not fold", did);
        free_chain(chain, hg);
        okd_buf a, b;
        buf_init(&a);
        buf_init(&b);
        const char *qs[4] = {ENTRIES, MEMBERS, HEAD, IDEM};
        for (int i = 0; i < 4 && rc == 0; i++) {
            rows_digest(db, qs[i], did, &a);
            rows_digest(m.db, qs[i], did, &b);
            if (strcmp(buf_cstr(&a), buf_cstr(&b)))
                rc = okd_fail(e, "candidate_invalid", "index of %s differs from its verified history", did);
        }
        buf_free(&a);
        buf_free(&b);
        sqlite3_close(m.db);
    }
    sqlite3_finalize(dq);
    return rc;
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
    if (lstat(candidate, &st) != 0 || !S_ISREG(st.st_mode))
        return okd_fail(&c->err, "candidate_invalid", "candidate is not a regular file");
    /* stage the candidate once; every check below runs on this private snapshot, which is
     * exactly what gets installed */
    snprintf(tmp, sizeof tmp, "%s/okdisk.db.promote", c->state_dir);
    unlink(tmp);
    if (copy_file_durable(candidate, tmp, &c->err)) { tmp[0] = 0; return -1; }
    if (sqlite3_open_v2(tmp, &cdb, SQLITE_OPEN_READWRITE | SQLITE_OPEN_NOFOLLOW, NULL) != SQLITE_OK) {
        okd_fail(&c->err, "candidate_invalid", "cannot open candidate");
        goto out;
    }
    char ver[16] = "", kind[24] = "", cat[OKD_ID_HEX + 2] = "";
    sqlite3_stmt *q = NULL;
    int integrity = 0;
    if (sqlite3_prepare_v2(cdb, "PRAGMA integrity_check", -1, &q, NULL) == SQLITE_OK && sqlite3_step(q) == SQLITE_ROW)
        integrity = !strcmp((const char *)sqlite3_column_text(q, 0), "ok");
    sqlite3_finalize(q);
    if (!integrity || db_meta_get(cdb, "schema_version", ver, sizeof ver) || atoi(ver) != OKD_SCHEMA_VERSION ||
        db_meta_get(cdb, "kind", kind, sizeof kind) || strcmp(kind, "candidate") ||
        db_meta_get(cdb, "catalog_id", cat, sizeof cat) || !is_hex_id(cat, OKD_ID_HEX)) {
        okd_fail(&c->err, "candidate_invalid", "candidate failed validation (integrity, schema, kind or catalog id)");
        goto out;
    }
    /* every recorded store path must still carry the expected identity */
    q = NULL;
    sqlite3_prepare_v2(cdb, "SELECT store_id, path, root_ino FROM stores WHERE path IS NOT NULL", -1, &q, NULL);
    while (q && sqlite3_step(q) == SQLITE_ROW) {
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
    sqlite3_finalize(q);

    /* compare with the live catalog: never regress or replace a different catalog */
    if (stat(c->db_path, &st) == 0) {
        char jpath[PATH_MAX];
        if (sqlite3_open_v2(c->db_path, &cur, SQLITE_OPEN_READWRITE | SQLITE_OPEN_NOFOLLOW, NULL) == SQLITE_OK) {
            char curcat[OKD_ID_HEX + 2] = "";
            long long ndirs = -1, nst = -1;
            q = NULL;
            if (sqlite3_prepare_v2(cur, "SELECT (SELECT COUNT(*) FROM dirs),(SELECT COUNT(*) FROM stores)", -1, &q, NULL) ==
                    SQLITE_OK &&
                sqlite3_step(q) == SQLITE_ROW) {
                ndirs = sqlite3_column_int64(q, 0);
                nst = sqlite3_column_int64(q, 1);
            }
            sqlite3_finalize(q);
            long long npend = 0, ntr = 0;
            q = NULL;
            if (sqlite3_prepare_v2(cur, "SELECT (SELECT COUNT(*) FROM pending),(SELECT COUNT(*) FROM transitions WHERE"
                                        " phase IN ('frozen','staged','cutover'))", -1, &q, NULL) == SQLITE_OK &&
                sqlite3_step(q) == SQLITE_ROW) {
                npend = sqlite3_column_int64(q, 0);
                ntr = sqlite3_column_int64(q, 1);
            }
            sqlite3_finalize(q);
            if (npend || ntr) {
                okd_fail(&c->err, "refused",
                         "live database has %lld in-doubt decision(s) and %lld unfinished rebalance(s); resolve them "
                         "(repair / rebalance) instead of replacing the database", npend, ntr);
                goto out;
            }
            if (ndirs < 0 || db_meta_get(cur, "catalog_id", curcat, sizeof curcat)) {
                ctx_warn(c, "live_db_unreadable", "existing database is unreadable; it is backed up and replaced");
            } else if (strcmp(curcat, cat)) {
                if (ndirs || nst) {
                    okd_fail(&c->err, "candidate_invalid", "candidate belongs to a different catalog than the live database");
                    goto out;
                }
                ctx_warn(c, "replacing_empty_catalog", "live database was empty with a different catalog id");
            } else {
                q = NULL;
                sqlite3_prepare_v2(cur, "SELECT dir_id, head_gen, head_hash FROM dirs", -1, &q, NULL);
                while (q && sqlite3_step(q) == SQLITE_ROW) {
                    const char *did = (const char *)sqlite3_column_text(q, 0);
                    long long g = sqlite3_column_int64(q, 1);
                    const char *h = (const char *)sqlite3_column_text(q, 2);
                    sqlite3_stmt *q2 = NULL;
                    sqlite3_prepare_v2(cdb, "SELECT head_gen, head_hash FROM dirs WHERE dir_id=?", -1, &q2, NULL);
                    sqlite3_bind_text(q2, 1, did, -1, SQLITE_TRANSIENT);
                    int bad = 0;
                    if (sqlite3_step(q2) != SQLITE_ROW) bad = 1;
                    else {
                        long long cg = sqlite3_column_int64(q2, 0);
                        if (cg < g || (cg == g && strcmp((const char *)sqlite3_column_text(q2, 1), h))) bad = 1;
                        /* ahead of the live head: the live head must be an ancestor of the candidate's */
                        else if (cg > g && g > 0 && ancestry_ok(cdb, cat, did, g, h) != 1) bad = 1;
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
            }
            sqlite3_close(cur);
            cur = NULL;
        } else {
            ctx_warn(c, "live_db_unreadable", "existing database cannot be opened; it is backed up and replaced");
        }
        snprintf(jpath, sizeof jpath, "%s-journal", c->db_path);
        if (stat(jpath, &st) == 0) {
            okd_fail(&c->err, "refused", "live database has a hot journal; open it once (status) before promoting");
            goto out;
        }
        char bdir[PATH_MAX], rid[OKD_ID_HEX + 1];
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
        db_meta_set(ndb, "promoted_at", now) || sqlite3_exec(ndb, "COMMIT", NULL, NULL, NULL) != SQLITE_OK) {
        sqlite3_close(ndb);
        okd_fail(&c->err, "io_error", "mark promoted copy");
        goto out;
    }
    {
        char integ[16] = "";
        sqlite3_stmt *iq = NULL;
        if (sqlite3_prepare_v2(ndb, "PRAGMA integrity_check", -1, &iq, NULL) == SQLITE_OK && sqlite3_step(iq) == SQLITE_ROW)
            snprintf(integ, sizeof integ, "%s", (const char *)sqlite3_column_text(iq, 0));
        sqlite3_finalize(iq);
        /* validate the exact bytes that will be installed */
        if (strcmp(integ, "ok") || validate_index(ndb, cat, &c->err)) {
            sqlite3_close(ndb);
            if (!c->err.code[0] || !strcmp(c->err.code, "internal")) okd_fail(&c->err, "candidate_invalid", "installed copy failed validation");
            goto out;
        }
    }
    sqlite3_close(ndb);
    int fd = open(tmp, O_RDONLY | O_CLOEXEC);
    if (fd < 0 || fsync(fd) != 0) { if (fd >= 0) close(fd); okd_fail(&c->err, "io_error", "fsync promoted copy"); goto out; }
    close(fd);
    okd_crashpoint("promote_before_rename");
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
    rc = 0;
out:
    if (cdb) sqlite3_close(cdb);
    if (cur) sqlite3_close(cur);
    if (tmp[0]) unlink(tmp);
    return rc;
}
