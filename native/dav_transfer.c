/* dav_transfer.c - see dav_transfer.h (port of linux/pool/promote.go for two plain directories). */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "dav_transfer.h"
#include "dav_engine.h"
#include "dav_meta.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

enum { K_NONE, K_HTTP, K_NOTFOUND, K_PARENT_MISSING, K_EXISTS, K_ISFOLDER, K_NOTDIR, K_CONFLICT, K_TOOLARGE,
       K_UNAVAIL, K_VERIFY, K_NOTEMPTY };

typedef struct {
    int kind, http;
} terr;

static terr ok_err(void) { return (terr){K_NONE, 0}; }
static terr http_err(int st) { return (terr){K_HTTP, st}; }
static terr kind_err(int k) { return (terr){k, 0}; }

/* transferStatus */
static int t_status(terr e, int overwrite_false) {
    switch (e.kind) {
    case K_NONE: return 0;
    case K_HTTP: return e.http;
    case K_PARENT_MISSING: return 409;
    case K_EXISTS: return 412;
    case K_ISFOLDER: case K_NOTDIR: return overwrite_false ? 412 : 409;
    case K_UNAVAIL: return 503;
    case K_CONFLICT: case K_NOTEMPTY: return 409;
    case K_TOOLARGE: return 413;
    case K_NOTFOUND: return 404;
    case K_VERIFY: return 500;
    }
    return 500;
}

static int skippable(terr e) {
    return e.kind == K_EXISTS || e.kind == K_ISFOLDER || e.kind == K_NOTDIR || e.kind == K_CONFLICT ||
           e.kind == K_TOOLARGE;
}

enum { L_NONE, L_FILE, L_FOLDER };

typedef struct {
    int kind;
    int ancestor_file; /* L_NONE: a parent of the path is a file */
    uint64_t size;
    char sha[65];
    long long gen;
    int has_mtime;
    int64_t mtime;
} loc;

static int ancestor_file(app *a, const char *dir, const char *path, terr *e) {
    char p[DU_MAX_PATH + 1];
    snprintf(p, sizeof p, "%s", path);
    for (char *s = strchr(p, '/'); s; s = strchr(s + 1, '/')) {
        *s = 0;
        de_item it;
        de_err de;
        if (de_stat(a, dir, p, &it, &de)) {
            *e = http_err(de_http_read(de.code));
            return -1;
        }
        *s = '/';
        if (!it.parent_ok) return 0;
        if (!it.exists) return 0;
        if (!it.folder) return 1;
    }
    return 0;
}

static terr locate(app *a, const char *dir, const char *path, loc *l) {
    memset(l, 0, sizeof *l);
    l->mtime = -1;
    de_item it;
    de_err de;
    if (de_stat(a, dir, path, &it, &de)) return http_err(de_http_read(de.code));
    if (it.exists) {
        l->kind = it.folder ? L_FOLDER : L_FILE;
        l->size = it.size;
        memcpy(l->sha, it.sha, 65);
        l->gen = it.gen;
        l->has_mtime = it.has_mtime;
        l->mtime = it.mtime;
        return ok_err();
    }
    terr e = ok_err();
    if (!it.parent_ok) {
        int af = ancestor_file(a, dir, path, &e);
        if (af < 0) return e;
        l->ancestor_file = af;
    }
    return e;
}

/* plainReady: the directory must be provable now */
static terr plain_ready(app *a, const char *dir) {
    de_item it;
    de_err de;
    if (de_stat(a, dir, "", &it, &de)) {
        int st = de_http_read(de.code);
        return st == 503 ? kind_err(K_UNAVAIL) : http_err(st);
    }
    return ok_err();
}

static void parent_of(const char *rel, char *out, size_t cap) {
    const char *name;
    du_split(rel, out, cap, &name);
}

static terr dest_parent(app *a, const char *dir, const char *to) {
    char parent[DU_MAX_PATH + 1];
    parent_of(to, parent, sizeof parent);
    if (!*parent) return ok_err();
    loc l;
    terr e = locate(a, dir, parent, &l);
    if (e.kind) return e;
    if (l.kind == L_FOLDER) return ok_err();
    if (l.kind == L_FILE || l.ancestor_file) return kind_err(K_CONFLICT);
    return kind_err(K_PARENT_MISSING);
}

static void transferred(const dt_request *rq, const char *from, const char *to, int folder) {
    char s[2 * DU_MAX_PATH + DU_MAX_SEGMENT + 8], d[2 * DU_MAX_PATH + DU_MAX_SEGMENT + 8];
    snprintf(s, sizeof s, "/%s/%s", rq->src_top, from);
    snprintf(d, sizeof d, "/%s/%s", rq->dst_top, to);
    dm_transfer_meta(s, d, rq->move, folder);
}

/* ReadVerified into a private staged fd: the bytes the catalog row names. de_get already verifies
 * every byte against sha via Merkle / hardware SHA-NI before returning the fd. */
static terr read_verified(app *a, const char *dir, const char *rel, uint64_t expected_size, int *fd, uint64_t *size,
                          char sha[65], long long *reserved) {
    de_err de;
    if (de_get(a, dir, rel, expected_size, (uint64_t)app_share_max_bytes(a), fd, size, sha, reserved, &de)) {
        if (!strcmp(de.code, "too_large")) return kind_err(K_TOOLARGE);
        return http_err(de_http_read(de.code));
    }
    return ok_err();
}

/* Verify destination bytes in full directly from open replica fds (zero disk staging). */
static terr verify_dest_file(app *a, const char *dir, const char *rel, uint64_t want_size, const char *want_sha) {
    de_open_res of;
    de_err de;
    if (de_open_file(a, dir, rel, 1, &of, &de)) return http_err(de_http_read(de.code));
    if (!of.exists || of.folder) {
        de_open_res_close(&of);
        return kind_err(K_VERIFY);
    }
    if (of.size != want_size || strcmp(of.sha, want_sha) != 0) {
        de_open_res_close(&of);
        return kind_err(K_VERIFY);
    }
    if (of.nfds == 0) {
        int sc = of.saw_corrupt;
        de_open_res_close(&of);
        return http_err(de_http_read(sc ? "corrupt" : "replica_unavailable"));
    }
    int rc = dav_verify_hash_only(a->state, of.catalog_id, of.sha, of.size, of.fds, of.nfds);
    of.nfds = 0;
    return rc == 0 ? ok_err() : kind_err(K_VERIFY);
}

typedef struct {
    const char *from, *to;
    uint64_t size;
    char sha[65];
    long long gen;
    int has_mtime;
    int64_t mtime;
} job;

static int same(uint64_t s1, const char *h1, uint64_t s2, const char *h2) { return *h1 && !strcmp(h1, h2) && s1 == s2; }

/* transferFile: copy, verify, delete. *existed: something was at the destination. */
static terr transfer_file(const dt_request *rq, const job *j, int *existed) {
    app *a = rq->a;
    *existed = 0;
    loc d;
    terr e = locate(a, rq->dst_dir, j->to, &d);
    if (e.kind) return e;
    if (d.kind == L_NONE && d.ancestor_file) return kind_err(K_CONFLICT);
    int already = 0;
    if (d.kind == L_FOLDER) {
        *existed = 1;
        return kind_err(K_ISFOLDER);
    }
    if (d.kind == L_FILE) {
        *existed = 1;
        if (same(d.size, d.sha, j->size, j->sha)) already = 1;
        else if (!rq->overwrite) return kind_err(K_EXISTS);
    }
    if (!already) {
        if (j->size > (uint64_t)app_share_max_bytes(a)) return kind_err(K_TOOLARGE);
        int fd;
        long long reserved = -1;
        uint64_t n;
        char sha[65];
        if ((e = read_verified(a, rq->src_dir, j->from, j->size, &fd, &n, sha, &reserved)).kind) return e;
        if (!same(n, sha, j->size, j->sha)) {
            de_get_close(a, fd, reserved);
            return http_err(409); /* the source changed */
        }
        int64_t mt = j->has_mtime && j->mtime >= 0 && j->mtime < (1LL << 32) ? j->mtime * 1000000000LL : -1;
        de_put_result pr;
        de_err de;
        int rc = de_put_mtime(a, rq->dst_dir, j->to, fd, n, !*existed, mt, &pr, &de);
        de_get_close(a, fd, reserved);
        if (rc) return http_err(de_http_status(de.code));
        if (!same(pr.size, pr.sha, j->size, j->sha)) return kind_err(K_VERIFY);
    }
    if (!rq->move) {
        transferred(rq, j->from, j->to, 0);
        return ok_err();
    }
    /* verify: read the destination back in full directly from its replica fds */
    if ((e = verify_dest_file(a, rq->dst_dir, j->to, j->size, j->sha)).kind) return e;
    /* delete the source if it is still the file that was copied */
    loc s;
    if ((e = locate(a, rq->src_dir, j->from, &s)).kind) return e;
    if (s.kind != L_FILE || !same(s.size, s.sha, j->size, j->sha) || s.gen != j->gen) return kind_err(K_CONFLICT);
    de_err de;
    if (de_delete(a, rq->src_dir, j->from, 0, NULL, &de)) return http_err(de_http_status(de.code));
    transferred(rq, j->from, j->to, 0);
    return ok_err();
}

static int add_failed(dt_result *res, const char *path, int st) {
    dt_failure *f = realloc(res->failed, (size_t)(res->nfailed + 1) * sizeof *f);
    if (!f) return -1;
    res->failed = f;
    f[res->nfailed].path = strdup(path);
    f[res->nfailed].status = st;
    res->nfailed++;
    res->nlisted++;
    return 0;
}

static int add_remaining(dt_result *res, const char *path) {
    char **v = realloc(res->remaining, (size_t)(res->nremaining + 1) * sizeof *v);
    if (!v) return -1;
    res->remaining = v;
    v[res->nremaining++] = strdup(path);
    res->nlisted++;
    return 0;
}

typedef struct {
    char *rel; /* relative to the transferred folder ("" itself) */
    int folder, depth;
    uint64_t size;
    char sha[65];
    long long gen;
    int has_mtime;
    int64_t mtime;
} node;

static void nodes_free(node *v, size_t n) {
    for (size_t i = 0; i < n; i++) free(v[i].rel);
    free(v);
}

static void join_rel(char *out, size_t cap, const char *base, const char *rel) {
    if (!*rel) snprintf(out, cap, "%s", base);
    else if (!*base) snprintf(out, cap, "%s", rel);
    else snprintf(out, cap, "%s/%s", base, rel);
}

static terr walk(const dt_request *rq, node **out, size_t *nout) {
    size_t cap = 64, n = 1;
    node *v = calloc(cap, sizeof *v);
    if (!v || !(v[0].rel = strdup(""))) {
        free(v);
        return http_err(500);
    }
    v[0].folder = 1;
    terr e = ok_err();
    for (size_t i = 0; !rq->shallow && i < n && !e.kind; i++) {
        if (!v[i].folder) continue;
        if (v[i].depth >= DT_MAX_DEPTH) { e = kind_err(K_TOOLARGE); break; }
        char folder[DU_MAX_PATH * 2 + 2];
        join_rel(folder, sizeof folder, rq->from, v[i].rel);
        de_entry *ents;
        size_t ne;
        de_err de;
        if (de_list(rq->a, rq->src_dir, folder, &ents, &ne, &de)) {
            int st = de_http_read(de.code);
            e = st == 404 ? kind_err(K_CONFLICT) : st == 503 ? kind_err(K_UNAVAIL) : http_err(st);
            break;
        }
        for (size_t k = 0; k < ne; k++) {
            if (n >= DT_MAX_NODES) { e = kind_err(K_TOOLARGE); break; }
            if (n == cap) {
                node *nv = realloc(v, 2 * cap * sizeof *v);
                if (!nv) { e = http_err(500); break; }
                v = nv;
                cap *= 2;
            }
            node *t = &v[n];
            memset(t, 0, sizeof *t);
            char rel[DU_MAX_PATH * 2 + 2];
            join_rel(rel, sizeof rel, v[i].rel, ents[k].name);
            if (!(t->rel = strdup(rel))) { e = http_err(500); break; }
            t->folder = ents[k].folder;
            t->depth = v[i].depth + 1;
            t->size = ents[k].size;
            memcpy(t->sha, ents[k].sha, 65);
            t->gen = ents[k].gen;
            t->has_mtime = ents[k].has_mtime;
            t->mtime = ents[k].mtime;
            n++;
        }
        de_entries_free(ents, ne);
    }
    if (e.kind) {
        nodes_free(v, n);
        return e;
    }
    *out = v;
    *nout = n;
    return ok_err();
}

static terr ensure_folder(const dt_request *rq, const char *path) {
    loc l;
    terr e = locate(rq->a, rq->dst_dir, path, &l);
    if (e.kind) return e;
    if (l.kind == L_FOLDER) return ok_err();
    if (l.kind == L_FILE) return kind_err(K_NOTDIR);
    if (l.ancestor_file) return kind_err(K_CONFLICT);
    de_err de;
    if (de_folder_create(rq->a, rq->dst_dir, path, -1, &de)) return http_err(de_http_status(de.code));
    return ok_err();
}

static void remove_source_folder(const dt_request *rq, const node *v, size_t n, dt_result *res) {
    res->source_removed = 1;
    for (size_t i = n; i-- > 0;) {
        if (!v[i].folder) continue;
        char path[DU_MAX_PATH * 2 + 2];
        join_rel(path, sizeof path, rq->from, v[i].rel);
        const char *argv[] = {"rmdir", rq->src_dir, path};
        de_err de;
        if (!de_cmd(rq->a, &de, 3, argv)) continue;
        loc l;
        terr e = locate(rq->a, rq->src_dir, path, &l);
        if (e.kind || l.kind != L_NONE) {
            res->source_removed = 0;
            if (!res->source_left) {
                res->source_left = 1;
                res->source_left_status = 409;
            }
        }
    }
}

int dt_run(const dt_request *rq, dt_result *res) {
    memset(res, 0, sizeof *res);
    int owf = !rq->overwrite;
    if (!strcmp(rq->src_dir, rq->dst_dir)) return 400;
    if (!du_valid_rel(rq->from) || !du_valid_rel(rq->to)) return 400;
    loc src;
    terr e = locate(rq->a, rq->src_dir, rq->from, &src);
    if (e.kind) return t_status(e, owf);
    if (src.kind == L_NONE) return 404;
    if (src.kind == L_FILE) {
        if ((e = plain_ready(rq->a, rq->src_dir)).kind || (e = plain_ready(rq->a, rq->dst_dir)).kind ||
            (e = dest_parent(rq->a, rq->dst_dir, rq->to)).kind)
            return t_status(e, owf);
        job j = {.from = rq->from, .to = rq->to, .size = src.size, .gen = src.gen, .has_mtime = src.has_mtime,
                 .mtime = src.mtime};
        memcpy(j.sha, src.sha, 65);
        e = transfer_file(rq, &j, &res->dest_existed);
        return t_status(e, owf);
    }
    /* a folder */
    if ((e = plain_ready(rq->a, rq->src_dir)).kind) return t_status(e, owf);
    node *v;
    size_t n;
    if ((e = walk(rq, &v, &n)).kind) return t_status(e, owf);
    loc d;
    if ((e = plain_ready(rq->a, rq->dst_dir)).kind || (e = locate(rq->a, rq->dst_dir, rq->to, &d)).kind) {
        nodes_free(v, n);
        return t_status(e, owf);
    }
    if (d.kind == L_NONE && d.ancestor_file) e = kind_err(K_CONFLICT);
    else if (d.kind == L_FILE) e = kind_err(K_NOTDIR);
    else if (d.kind == L_FOLDER) res->dest_existed = 1;
    else e = dest_parent(rq->a, rq->dst_dir, rq->to);
    if (e.kind) {
        nodes_free(v, n);
        return t_status(e, owf);
    }
    res->folder = 1;
    char **blocked = calloc(n, sizeof *blocked);
    size_t nb = 0;
    terr stop = ok_err();
    if (!blocked) stop = http_err(500);
    for (size_t i = 0; i < n; i++) {
        char from[DU_MAX_PATH * 2 + 2], to[DU_MAX_PATH * 2 + 2];
        join_rel(from, sizeof from, rq->from, v[i].rel);
        join_rel(to, sizeof to, rq->to, v[i].rel);
        if (stop.kind) {
            if (!v[i].folder) add_remaining(res, from);
            continue;
        }
        int under = 0;
        for (size_t k = 0; k < nb && !under; k++) under = du_path_within(v[i].rel, blocked[k]) || !*blocked[k];
        if (under) {
            if (!v[i].folder) add_failed(res, from, t_status(kind_err(K_NOTDIR), owf));
            continue;
        }
        if (v[i].folder) {
            e = ensure_folder(rq, to);
            if (!e.kind) transferred(rq, from, to, 1);
        } else {
            job j = {.from = from, .to = to, .size = v[i].size, .gen = v[i].gen, .has_mtime = v[i].has_mtime,
                     .mtime = v[i].mtime};
            memcpy(j.sha, v[i].sha, 65);
            int ex;
            e = transfer_file(rq, &j, &ex);
        }
        if (!e.kind) continue;
        add_failed(res, from, t_status(e, owf));
        if (!skippable(e) || i == 0) stop = e;
        else if (v[i].folder) blocked[nb++] = v[i].rel;
    }
    free(blocked);
    int st = 0;
    if (stop.kind) st = t_status(stop, owf);
    else if (res->nfailed) st = res->failed[0].status;
    else if (rq->move) remove_source_folder(rq, v, n, res);
    nodes_free(v, n);
    return st;
}

int dt_multistatus(dbuf *b, const dt_request *rq, const dt_result *res, int overwrite_false) {
    (void)overwrite_false;
    db_puts(b, "<?xml version=\"1.0\" encoding=\"utf-8\"?><D:multistatus xmlns:D=\"DAV:\">");
    int n = 0, retry = 0;
    char p[DU_MAX_PATH * 2 + DU_MAX_SEGMENT + 8];
#define ADD(rel, st)                                                                                       \
    do {                                                                                                   \
        if (++n <= DT_HREF_LIMIT) {                                                                        \
            snprintf(p, sizeof p, "/%s/%s", rq->src_top, (rel));                                           \
            db_puts(b, "<D:response><D:href>");                                                            \
            db_dav_href(b, p, 0);                                                                          \
            db_printf(b, "</D:href><D:status>HTTP/1.1 %d %s</D:status></D:response>", (st), du_status_text(st)); \
        }                                                                                                  \
    } while (0)
    for (int i = 0; i < res->nfailed; i++) {
        retry |= res->failed[i].status == 503;
        ADD(res->failed[i].path ? res->failed[i].path : "", res->failed[i].status);
    }
    for (int i = 0; i < res->nremaining; i++) ADD(res->remaining[i] ? res->remaining[i] : "", 424);
    if (res->source_left) {
        char rel[DU_MAX_PATH + 2];
        snprintf(rel, sizeof rel, "%s/", rq->from);
        retry |= res->source_left_status == 503;
        ADD(rel, res->source_left_status);
    }
#undef ADD
    if (n > DT_HREF_LIMIT)
        db_printf(b, "<D:responsedescription>%d more resources were not transferred</D:responsedescription>",
                  n - DT_HREF_LIMIT);
    db_puts(b, "</D:multistatus>");
    return retry;
}

void dt_result_free(dt_result *res) {
    for (int i = 0; i < res->nfailed; i++) free(res->failed[i].path);
    free(res->failed);
    for (int i = 0; i < res->nremaining; i++) free(res->remaining[i]);
    free(res->remaining);
    memset(res, 0, sizeof *res);
}
