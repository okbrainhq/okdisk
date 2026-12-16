/* pool_view.c - what the members of a pool hold, read with okdiskctl, and the decisions made on it:
 * the facts of one path (linux/pool/facts.go), the hide filters (hide.go), resolution of a path
 * (resolve.go), placement (place.go) and the merged listing of a folder (listing.go).
 *
 * linux/server reads these facts with an in-process probe of the catalog (core_bridge.c). Here
 * they come from the CLI: `list DIR` per member gives every live file with the member's proof
 * state (index verified and head proven, or served from an unproven index), and `browse DIR
 * FOLDER` gives explicit folders. Facts of an unproven member are its index rows: they only
 * refuse writes and list entries as unavailable; bytes are never served from it. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_int.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define STABLE_TRIES 8
#define GROUP_CAP 1000
#define SPREAD_SLACK_PERCENT 10

static int cmp_row(const void *a, const void *b) { return strcmp(((const prow *)a)->path, ((const prow *)b)->path); }

static void free_browse(pbrowse *b)
{
    free(b->folder);
    for (size_t i = 0; i < b->n; i++) {
        free(b->c[i].name);
        free(b->c[i].attrs);
    }
    free(b->c);
}

static void free_member(pmem *m)
{
    for (size_t i = 0; i < m->nfiles; i++) free(m->files[i].path);
    free(m->files);
    for (size_t i = 0; i < m->nbc; i++) free_browse(&m->bc[i]);
    free(m->bc);
    m->files = NULL;
    m->bc = NULL;
    m->nfiles = m->nbc = 0;
}

void view_close(pview *v)
{
    if (!v) return;
    for (size_t i = 0; i < v->n; i++) free_member(&v->m[i]);
    free(v->m);
    hides_free(&v->hides);
    pool_def_free(&v->pool);
    memset(v, 0, sizeof *v);
}

pmem *view_member(pview *v, const char *dir_id)
{
    for (size_t i = 0; i < v->n; i++)
        if (!strcmp(v->m[i].dir, dir_id)) return &v->m[i];
    return NULL;
}

void view_exclude(pview *v, const char *dir_id)
{
    pmem *m = view_member(v, dir_id);
    if (m) m->excluded = 1;
}

/* Proof of a member from the flags of a list/browse answer. */
static int proof_of(const pj_val *doc)
{
    return pj_getb(doc, "index_verified") && pj_getb(doc, "head_proven") ? PF_PROVEN : PF_UNAVAIL;
}

/* One member's look: `list DIR` or `browse DIR`. -1 only for an error that fails the whole view. */
static int load_member(pview *v, pmem *m, int mode, perr *e)
{
    pcli_res r;
    const char *args_list[] = { "list", m->dir, NULL }, *args_root[] = { "browse", m->dir, NULL };
    free_member(m);
    m->proof = PF_ERROR;
    m->err[0] = m->errmsg[0] = '\0';
    m->listed = 0;
    if (core_run(&r, mode == VIEW_LIST ? args_list : args_root) != 0) {
        int rc = 0;
        if (!strcmp(r.code, "not_found") && !v->raw && hides_marked(&v->hides, m->dir, HIDE_LEAVING)) {
            m->proof = PF_UNAVAIL; /* the member is leaving the pool: away and empty */
        } else if (!strcmp(r.code, "replica_unavailable")) {
            m->proof = PF_UNAVAIL;
        } else if (!strcmp(r.code, "timeout") || !strcmp(r.code, "locked") || !strcmp(r.code, "cli_unavailable") ||
                   !strcmp(r.code, "cli_output_too_large") || !strcmp(r.code, "not_initialized")) {
            rc = perr_cli(e, &r, "reading a member of the shared directory");
        } else {
            snprintf(m->err, sizeof m->err, "%s", r.code);
            snprintf(m->errmsg, sizeof m->errmsg, "%.399s", r.msg);
        }
        pcli_free(&r);
        return rc;
    }
    m->proof = proof_of(r.doc);
    if (mode == VIEW_LIST) {
        const pj_val *files = pj_get(r.doc, "files");
        size_t n = files && files->t == PJ_ARR ? files->n : 0;
        m->files = n ? calloc(n, sizeof *m->files) : NULL;
        if (n && !m->files) {
            pcli_free(&r);
            return perr_set(e, PK_INTERNAL, "out of memory");
        }
        for (size_t i = 0; i < n; i++) {
            const pj_val *f = files->items[i];
            const char *path = pj_gets(f, "path", NULL), *sha = pj_gets(f, "sha256", "");
            if (!path || !pool_valid_path(path)) {
                snprintf(m->err, sizeof m->err, "corrupt");
                snprintf(m->errmsg, sizeof m->errmsg, "the member listing holds an invalid path");
                m->proof = PF_ERROR;
                break;
            }
            if (!v->raw && hides_covers(&v->hides, m->dir, path)) continue;
            prow *row = &m->files[m->nfiles];
            if (!(row->path = strdup(path))) {
                pcli_free(&r);
                return perr_set(e, PK_INTERNAL, "out of memory");
            }
            row->size = pj_geti(f, "size", 0);
            row->gen = pj_geti(f, "generation", 0);
            snprintf(row->sha, sizeof row->sha, "%s", sha);
            m->nfiles++;
        }
        if (m->nfiles) qsort(m->files, m->nfiles, sizeof *m->files, cmp_row);
        m->listed = 1;
    }
    pcli_free(&r);
    return 0;
}

static int load_stores(pview *v, int which, perr *e)
{
    pcli_res r;
    const char *args[] = { which == STORES_INSIGHTS ? "insights" : "status", NULL };
    if (core_do(&r, e, args) != 0) {
        pcli_free(&r);
        return -1;
    }
    const pj_val *dirs = pj_get(r.doc, "dirs"), *stores = pj_get(r.doc, "stores");
    for (size_t i = 0; i < v->n; i++) {
        pmem *m = &v->m[i];
        m->have_store = 1;
        m->online = m->writable = 0;
        m->avail = 0;
        m->store[0] = '\0';
        for (size_t k = 0; dirs && dirs->t == PJ_ARR && k < dirs->n; k++) {
            const pj_val *d = dirs->items[k];
            if (strcmp(pj_gets(d, "id", ""), m->dir) != 0) continue;
            const pj_val *ss = pj_get(d, "stores");
            if (ss && ss->t == PJ_ARR && ss->n >= 1 && pj_str(ss->items[0]))
                pool_cpy(m->store, sizeof m->store, pj_str(ss->items[0]));
        }
        for (size_t k = 0; m->store[0] && stores && stores->t == PJ_ARR && k < stores->n; k++) {
            const pj_val *s = stores->items[k];
            if (strcmp(pj_gets(s, "id", ""), m->store) != 0) continue;
            m->online = pj_getb(s, "online");
            m->writable = which == STORES_INSIGHTS ? pj_getb(s, "writable") : m->online;
            m->avail = which == STORES_INSIGHTS ? pj_geti(s, "available_bytes", 0) : 0;
        }
    }
    pcli_free(&r);
    return 0;
}

int view_open(pview *v, const pool_def *p, const char *const *dirs, size_t ndirs, int mode, int stores, int raw, perr *e)
{
    memset(v, 0, sizeof *v);
    if (pool_def_clone(p, &v->pool) != 0) return perr_set(e, PK_INTERNAL, "out of memory");
    v->raw = raw;
    size_t idx[256];
    size_t n = dirs ? ndirs : pool_active(p, idx, sizeof idx / sizeof idx[0]);
    v->m = n ? calloc(n, sizeof *v->m) : NULL;
    if (n && !v->m) {
        view_close(v);
        return perr_set(e, PK_INTERNAL, "out of memory");
    }
    v->n = n;
    for (size_t i = 0; i < n; i++) {
        const pool_member *pm = dirs ? pool_member_by_dir(p, dirs[i]) : &p->m[idx[i]];
        pool_cpy(v->m[i].dir, sizeof v->m[i].dir, dirs ? dirs[i] : pm->dir_id);
        v->m[i].seq = pm ? pm->seq : 0;
    }
    for (int tries = 1;; tries++) {
        unsigned long long before = 0, after = 0;
        hides_free(&v->hides);
        if (!raw && sys_hides(&v->hides, &before) != 0) {
            view_close(v);
            return perr_set(e, PK_INTERNAL, "out of memory");
        }
        for (size_t i = 0; i < n; i++) {
            if (load_member(v, &v->m[i], mode, e) != 0) {
                view_close(v);
                return -1;
            }
            v->m[i].nonew = !raw && hides_marked(&v->hides, v->m[i].dir, HIDE_NONEW);
        }
        if (raw) break;
        after = sys_jr_seq();
        if (after == before || tries >= STABLE_TRIES) break;
    }
    if (stores != STORES_NONE && n && load_stores(v, stores, e) != 0) {
        view_close(v);
        return -1;
    }
    return 0;
}

int view_open_dirs(pview *v, const char *const *dirs, size_t n, int mode, int stores, int raw, perr *e)
{
    static const pool_def none;
    return view_open(v, &none, dirs, n, mode, stores, raw, e);
}

/* ---------------- browse cache ---------------- */

pbrowse *view_browse(pview *v, pmem *m, const char *folder, perr *e)
{
    for (size_t i = 0; i < m->nbc; i++)
        if (!strcmp(m->bc[i].folder, folder)) return &m->bc[i];
    pbrowse *nb = realloc(m->bc, (m->nbc + 1) * sizeof *nb);
    if (!nb) {
        perr_set(e, PK_INTERNAL, "out of memory");
        return NULL;
    }
    m->bc = nb;
    pbrowse *b = &m->bc[m->nbc];
    memset(b, 0, sizeof *b);
    if (!(b->folder = strdup(folder))) {
        perr_set(e, PK_INTERNAL, "out of memory");
        return NULL;
    }
    m->nbc++;
    if (!v->raw && folder[0] && hides_covers(&v->hides, m->dir, folder)) {
        b->status = 1;
        return b;
    }
    pcli_res r;
    const char *args[] = { "browse", m->dir, folder[0] ? folder : NULL, NULL };
    if (core_run(&r, args) != 0) {
        if (!strcmp(r.code, "not_found")) b->status = 1;
        else if (!strcmp(r.code, "replica_unavailable")) b->status = 2;
        else if (!strcmp(r.code, "invalid_argument")) b->status = 3;
        else {
            perr_cli(e, &r, "browsing a member of the shared directory");
            e->kind = PK_MEMBER_FAILED;
            e->status = 500;
            snprintf(e->code, sizeof e->code, "member_error");
            pcli_free(&r);
            m->nbc--;
            free(b->folder);
            return NULL;
        }
        if (b->status == 1 && !strcmp(r.code, "not_found") && !folder[0] && !v->raw &&
            hides_marked(&v->hides, m->dir, HIDE_LEAVING))
            b->status = 2;
        pcli_free(&r);
        return b;
    }
    b->proven = proof_of(r.doc) == PF_PROVEN;
    const pj_val *ents = pj_get(r.doc, "entries");
    size_t n = ents && ents->t == PJ_ARR ? ents->n : 0;
    b->c = n ? calloc(n, sizeof *b->c) : NULL;
    for (size_t i = 0; b->c && i < n; i++) {
        const pj_val *en = ents->items[i];
        const char *name = pj_gets(en, "name", NULL), *kind = pj_gets(en, "kind", "");
        if (!name || !*name || strchr(name, '/')) continue;
        char path[POOL_MAX_PATH * 2 + 2];
        snprintf(path, sizeof path, "%s%s%s", folder, folder[0] ? "/" : "", name);
        if (!v->raw && hides_covers(&v->hides, m->dir, path)) continue;
        pchild *c = &b->c[b->n];
        if (!(c->name = strdup(name))) break;
        c->folder = !strcmp(kind, "folder");
        c->gen = pj_geti(en, "generation", 0);
        c->explicit_ = c->folder && c->gen > 0;
        c->size = pj_geti(en, "size", 0);
        snprintf(c->sha, sizeof c->sha, "%s", pj_gets(en, "sha256", ""));
        const pj_val *at = pj_get(en, "attrs");
        if (at && at->t == PJ_OBJ) {
            pj_buf ab;
            pb_init(&ab);
            pb_val(&ab, at);
            c->attrs = pb_take(&ab, NULL);
        }
        b->n++;
    }
    pcli_free(&r);
    return b;
}

/* ---------------- facts ---------------- */

static const prow *find_row(const pmem *m, const char *path)
{
    size_t lo = 0, hi = m->nfiles;
    while (lo < hi) {
        size_t mid = (lo + hi) / 2;
        int c = strcmp(m->files[mid].path, path);
        if (!c) return &m->files[mid];
        if (c < 0) lo = mid + 1;
        else hi = mid;
    }
    return NULL;
}

/* First index whose path is >= key. */
static size_t lower_bound(const pmem *m, const char *key)
{
    size_t lo = 0, hi = m->nfiles;
    while (lo < hi) {
        size_t mid = (lo + hi) / 2;
        if (strcmp(m->files[mid].path, key) < 0) lo = mid + 1;
        else hi = mid;
    }
    return lo;
}

static long long count_prefix(const pmem *m, const char *prefix, long long cap)
{
    size_t pl = strlen(prefix);
    long long n = 0;
    for (size_t i = lower_bound(m, prefix); i < m->nfiles && n < cap; i++) {
        if (strncmp(m->files[i].path, prefix, pl) != 0) break;
        n++;
    }
    return n;
}

/* The member holds a folder (explicit or implied) at path, looked up in the listing of its parent. */
static int browse_folder(pview *v, pmem *m, const char *path, int *explicit_, long long *gen, perr *e)
{
    char parent[POOL_MAX_PATH + 1];
    const char *name = pool_split(path, parent, sizeof parent);
    pbrowse *b = view_browse(v, m, parent, e);
    if (!b) return -1;
    if (b->status != 0) return 0;
    for (size_t i = 0; i < b->n; i++) {
        if (strcmp(b->c[i].name, name) != 0 || !b->c[i].folder) continue;
        if (explicit_) *explicit_ = b->c[i].explicit_;
        if (gen) *gen = b->c[i].gen;
        return 1;
    }
    return 0;
}

int view_facts(pview *v, pmem *m, const char *path, int stem, const char *group, pfacts *f, perr *e)
{
    char buf[POOL_MAX_PATH + 2];
    memset(f, 0, sizeof *f);
    if (m->proof == PF_ERROR) return 0;
    f->held = !v->raw && path[0] && hides_covers(&v->hides, m->dir, path);
    if (!path[0]) {
        f->kind = K_FOLDER;
    } else if (!f->held) {
        if ((f->file = find_row(m, path))) {
            f->kind = K_FILE;
        } else {
            snprintf(buf, sizeof buf, "%s/", path);
            if (count_prefix(m, buf, 1) > 0) {
                f->kind = K_FOLDER;
            } else if (m->proof == PF_PROVEN || m->listed) {
                int r = browse_folder(v, m, path, &f->explicit_, &f->folder_gen, e);
                if (r < 0) return -1;
                if (r) f->kind = K_FOLDER;
            }
        }
        for (size_t i = 0; path[i]; i++) {
            if (path[i] != '/') continue;
            memcpy(buf, path, i);
            buf[i] = '\0';
            if (find_row(m, buf)) {
                f->file_at_ancestor = 1;
                break;
            }
        }
    }
    if (stem && path[0]) {
        char folder[POOL_MAX_PATH + 1], point[2 * POOL_MAX_PATH + 4], lo[2 * POOL_MAX_PATH + 6], hi[2 * POOL_MAX_PATH + 6];
        const char *name = pool_split(path, folder, sizeof folder);
        size_t sl = pool_stem_len(name);
        if (!(folder[0] && hides_covers(&v->hides, m->dir, folder) && !v->raw)) {
            snprintf(point, sizeof point, "%s%s%.*s", folder, folder[0] ? "/" : "", (int)sl, name);
            if (strcmp(point, path) != 0 && find_row(m, point)) f->stem_files++;
            if (name[0] != '.') {
                snprintf(lo, sizeof lo, "%s.", point);
                snprintf(hi, sizeof hi, "%s/", point);
                size_t fl = folder[0] ? strlen(folder) + 1 : 0;
                for (size_t i = lower_bound(m, lo); i < m->nfiles && strcmp(m->files[i].path, hi) < 0; i++) {
                    if (!strcmp(m->files[i].path, path) || strchr(m->files[i].path + fl, '/')) continue;
                    f->stem_files++;
                }
            }
        }
    }
    if (group) {
        if (!group[0]) {
            f->group_files = (long long)(m->nfiles < GROUP_CAP ? m->nfiles : GROUP_CAP);
        } else {
            snprintf(buf, sizeof buf, "%s/", group);
            f->group_files = count_prefix(m, buf, GROUP_CAP);
            if (m->proof == PF_PROVEN) {
                int ex = 0;
                int r = browse_folder(v, m, group, &ex, NULL, e);
                if (r < 0) return -1;
                f->explicit_group = r && ex;
            }
        }
        if (group[0] && !v->raw && hides_covers(&v->hides, m->dir, group)) f->group_files = 0, f->explicit_group = 0;
    }
    return 0;
}

int mem_usable(const pmem *m, const pfacts *f)
{
    return m->proof == PF_PROVEN && m->have_store && m->online && m->writable && !(f && f->held);
}

int mem_has_room(const pmem *m, long long size, long long reserve)
{
    long long avail = m->avail < 0 ? 0 : m->avail;
    if (reserve < 0) reserve = 0;
    return size >= 0 && avail - reserve >= size;
}

static int member_failed(perr *e, const pmem *m, const char *path)
{
    perr_set(e, PK_MEMBER_FAILED, "pool member failed its proof: %s%s%s (member %d)", m->err[0] ? m->err : "error",
             m->errmsg[0] ? ": " : "", m->errmsg, m->seq);
    e->seq = m->seq;
    pool_cpy(e->dir, sizeof e->dir, m->dir);
    (void)path;
    return -1;
}

/* ---------------- resolution (resolve.go) ---------------- */

int view_locate(pview *v, const char *path, plocated *loc, perr *e)
{
    memset(loc, 0, sizeof *loc);
    if (path[0] && !pool_valid_path(path)) return perr_set(e, PK_INVALID, "invalid argument: invalid path");
    size_t used = 0;
    for (size_t i = 0; i < v->n; i++) {
        pmem *m = &v->m[i];
        if (m->proof == PF_ERROR) return member_failed(e, m, path);
        if (m->proof == PF_UNAVAIL && loc->nunavail < 64) loc->unavail[loc->nunavail++] = m;
        used++;
    }
    if (!used) return perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the pool has no active member");
    loc->kind = K_NONE;
    if (!path[0]) {
        loc->kind = K_FOLDER;
        loc->member = &v->m[0];
        for (size_t i = 0; i < v->n; i++) {
            if (loc->nholders < 64) loc->holders[loc->nholders++] = &v->m[i];
            if (v->m[i].proof == PF_PROVEN) loc->available = 1;
        }
        return 0;
    }
    for (size_t i = 0; i < v->n; i++) {
        pmem *m = &v->m[i];
        pfacts f;
        if (view_facts(v, m, path, 0, NULL, &f, e) != 0) return -1;
        if (f.kind != K_FILE && f.kind != K_FOLDER) continue;
        if (loc->kind == K_NONE) {
            loc->kind = f.kind;
            loc->member = m;
            if (f.kind == K_FILE) {
                loc->available = m->proof == PF_PROVEN;
                loc->file = f.file;
            }
        }
        if (f.kind != loc->kind) continue;
        if (loc->nholders < 64) loc->holders[loc->nholders++] = m;
        if (f.kind == K_FOLDER) {
            loc->available = loc->available || m->proof == PF_PROVEN;
            loc->explicit_ = loc->explicit_ || f.explicit_;
        }
    }
    return 0;
}

/* ---------------- placement (place.go) ---------------- */

typedef struct cand {
    pmem *m;
    pfacts f;
} cand;

static int clash(perr *e, perr_kind kind, const char *cl, const pmem *m, const char *fmt, const char *path)
{
    perr_set(e, kind, fmt, path);
    pool_cpy(e->clash, sizeof e->clash, cl);
    e->seq = m->seq;
    pool_cpy(e->dir, sizeof e->dir, m->dir);
    /* the message of place.go: kind text, detail, (member N) */
    size_t l = strlen(e->msg);
    snprintf(e->msg + l, sizeof e->msg - l, " (member %d)", m->seq);
    return -1;
}

static int most(cand *list, size_t n, int by_group, size_t *out)
{
    int found = 0;
    long long best = 0;
    for (size_t i = 0; i < n; i++) {
        long long c = by_group ? list[i].f.group_files : list[i].f.stem_files;
        if (c > 0 && (!found || c > best)) {
            best = c;
            *out = i;
            found = 1;
        }
    }
    return found;
}

static size_t spread(cand *list, size_t n, const char *key)
{
    long long top = 0;
    for (size_t i = 0; i < n; i++) {
        long long a = list[i].m->avail < 0 ? 0 : list[i].m->avail;
        if (a > top) top = a;
    }
    long long floor = top - top / 100 * SPREAD_SLACK_PERCENT;
    size_t best = 0;
    uint64_t best_score = 0;
    int found = 0;
    for (size_t i = 0; i < n; i++) {
        long long a = list[i].m->avail < 0 ? 0 : list[i].m->avail;
        if (a < floor) continue;
        uint64_t s = pool_spread_score(key, list[i].m->dir);
        if (!found || s > best_score) {
            best = i;
            best_score = s;
            found = 1;
        }
    }
    return best;
}

static size_t prefer(cand *list, size_t n, int use_stem, int by_group, const char *key, const char **reason)
{
    size_t i;
    if (use_stem && most(list, n, 0, &i)) {
        *reason = "stem";
        return i;
    }
    if (by_group) {
        if (most(list, n, 1, &i)) {
            *reason = "group";
            return i;
        }
        for (i = 0; i < n; i++)
            if (list[i].f.explicit_group) {
                *reason = "group_folder";
                return i;
            }
    }
    *reason = "spread";
    return spread(list, n, key);
}

static int choose(pview *v, cand *cands, size_t nc, const char *path, long long size, int use_stem, int by_group,
                  const char *key, pplace *out, perr *e)
{
    cand *usable = calloc(nc ? nc : 1, sizeof *usable), *roomy = calloc(nc ? nc : 1, sizeof *roomy);
    size_t nu = 0, nr = 0;
    int rc = -1;
    if (!usable || !roomy) {
        perr_set(e, PK_INTERNAL, "out of memory");
        goto out;
    }
    for (size_t i = 0; i < nc; i++) {
        if (!mem_usable(cands[i].m, &cands[i].f) || cands[i].m->nonew) continue;
        usable[nu++] = cands[i];
        if (mem_has_room(cands[i].m, size, v->pool.reserve_bytes)) roomy[nr++] = cands[i];
    }
    if (!nu) {
        perr_set(e, PK_UNAVAILABLE, "pool member unavailable: no member is online and writable");
        goto out;
    }
    if (!nr) {
        perr_set(e, PK_NOSPACE, "no member has room");
        goto out;
    }
    const char *reason, *ideal_reason;
    size_t got = prefer(roomy, nr, use_stem, by_group, key, &reason);
    size_t ideal = prefer(usable, nu, use_stem, by_group, key, &ideal_reason);
    memset(out, 0, sizeof *out);
    out->member = roomy[got].m;
    out->reason = reason;
    out->spilled = strcmp(ideal_reason, "spread") != 0 && usable[ideal].m != roomy[got].m;
    rc = 0;
out:
    free(usable);
    free(roomy);
    (void)path;
    return rc;
}

static int candidates(pview *v, const char *path, int stem, const char *group, cand **out, size_t *n, perr *e)
{
    if (v->pool.group_depth < 0 || v->pool.group_depth > POOL_MAX_GROUP_DEPTH || v->pool.reserve_bytes < 0)
        return perr_set(e, PK_INVALID, "invalid argument: invalid settings");
    if (!pool_valid_path(path)) return perr_set(e, PK_INVALID, "invalid argument: invalid path");
    cand *c = calloc(v->n ? v->n : 1, sizeof *c);
    size_t k = 0;
    if (!c) return perr_set(e, PK_INTERNAL, "out of memory");
    for (size_t i = 0; i < v->n; i++) {
        pmem *m = &v->m[i];
        if (m->excluded) continue;
        if (m->proof == PF_ERROR) {
            free(c);
            return member_failed(e, m, path);
        }
        c[k].m = m;
        if (view_facts(v, m, path, stem, group, &c[k].f, e) != 0) {
            free(c);
            return -1;
        }
        k++;
    }
    if (!k) {
        free(c);
        return perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the pool has no active member");
    }
    *out = c;
    *n = k;
    return 0;
}

int view_place(pview *v, const char *path, long long size, const char *group_override, pplace *out, perr *e)
{
    char folder[POOL_MAX_PATH + 1], group[POOL_MAX_PATH + 1], key[2 * POOL_MAX_PATH + 4];
    cand *c = NULL;
    size_t n = 0;
    int by_group = v->pool.group_depth > 0;
    if (size < 0) return perr_set(e, PK_INVALID, "invalid argument: negative size");
    const char *name = pool_split(path, folder, sizeof folder);
    if (group_override && *group_override) {
        pool_cpy(group, sizeof group, group_override);
        by_group = 1;
    } else {
        pool_first_segments(folder, (int)v->pool.group_depth, group, sizeof group);
    }
    if (candidates(v, path, 1, group, &c, &n, e) != 0) return -1;
    int rc = -1;
    for (size_t i = 0; i < n; i++) {
        if (c[i].f.kind != K_FILE) continue;
        if (!mem_usable(c[i].m, &c[i].f)) {
            clash(e, PK_UNAVAILABLE, "file_at_path", c[i].m,
                  "pool member unavailable: the file lives on a member that is not available for writing%s", "");
            goto out;
        }
        if (!mem_has_room(c[i].m, size, v->pool.reserve_bytes)) {
            clash(e, PK_NOSPACE, "file_at_path", c[i].m,
                  "no member has room: the member holding the file has no room for the new version%s", "");
            goto out;
        }
        memset(out, 0, sizeof *out);
        out->member = c[i].m;
        out->existing = 1;
        out->parent_on_member = 1;
        out->reason = "existing";
        rc = 0;
        goto out;
    }
    for (size_t i = 0; i < n; i++) {
        if (c[i].f.kind == K_FOLDER) {
            clash(e, PK_CONFLICT, "folder_at_path", c[i].m, "path conflict: a folder exists at the path%s", "");
            goto out;
        }
        if (c[i].f.file_at_ancestor) {
            clash(e, PK_CONFLICT, "file_at_ancestor", c[i].m, "path conflict: a parent of the path is a file%s", "");
            goto out;
        }
    }
    snprintf(key, sizeof key, "%s%s%.*s", folder, folder[0] ? "/" : "", (int)pool_stem_len(name), name);
    if (choose(v, c, n, path, size, 1, by_group, key, out, e) != 0) goto out;
    if (!folder[0]) {
        out->parent_on_member = 1;
    } else if (!strcmp(group, folder)) {
        for (size_t i = 0; i < n; i++)
            if (c[i].m == out->member && (c[i].f.group_files > 0 || c[i].f.explicit_group)) out->parent_on_member = 1;
    }
    rc = 0;
out:
    free(c);
    return rc;
}

int view_place_folder(pview *v, const char *path, pplace *out, perr *e)
{
    char group[POOL_MAX_PATH + 1];
    cand *c = NULL;
    size_t n = 0;
    pool_first_segments(path, (int)v->pool.group_depth, group, sizeof group);
    if (candidates(v, path, 0, v->pool.group_depth > 0 ? group : NULL, &c, &n, e) != 0) return -1;
    int rc = -1;
    for (size_t i = 0; i < n; i++) {
        if (c[i].f.kind == K_FILE || c[i].f.kind == K_FOLDER) {
            clash(e, PK_EXISTS, c[i].f.kind == K_FOLDER ? "folder_at_path" : "file_at_path", c[i].m,
                  c[i].f.kind == K_FOLDER ? "path exists: a folder exists at the path%s" : "path exists: a file exists at the path%s", "");
            goto out;
        }
    }
    for (size_t i = 0; i < n; i++) {
        if (c[i].f.file_at_ancestor) {
            clash(e, PK_CONFLICT, "file_at_ancestor", c[i].m, "path conflict: a parent of the path is a file%s", "");
            goto out;
        }
    }
    rc = choose(v, c, n, path, 0, 0, v->pool.group_depth > 0, path, out, e);
out:
    free(c);
    return rc;
}
