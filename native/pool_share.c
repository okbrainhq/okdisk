/* pool_share.c - what the network share (dav.c) and the listener hooks (net_wire.c) need of the
 * pool module (pool_api.h "share"): the live shared directories served at the share root next to
 * the plain directories (linux/pool ServedNames, linux/dav/pool.go poolByTop / rootDirIDs /
 * poolRootItems) and read-only lookups inside one (resolve.go Locate, the merged folder listing
 * of pool.go). Writes through the share are pool_share_write.c.
 *
 * Every function takes the module's own locks; call without a->mu or a->data_mu held. */
#include "pool_int.h"

#include "pool_api.h"

#include <stdlib.h>
#include <string.h>

/* Status of a pool error as the share answers it (0 for none). */
static int perr_status_of(perr *e)
{
    int st = e->status ? e->status : 500;
    perr_clear(e);
    return st;
}

int pool_share_served(pool_served **out, size_t *n)
{
    *out = NULL;
    *n = 0;
    perr e = { 0 };
    if (!S.inited || sys_ok(&e) != 0) {
        perr_clear(&e);
        return -1;
    }
    pool_reg reg;
    if (sys_reg_snapshot(&reg) != 0) return -1;
    if (!reg.n) {
        reg_free(&reg);
        return 0;
    }
    pcatalog c;
    if (catalog_load(&c, &e) != 0) {
        perr_clear(&e);
        reg_free(&reg);
        return -1;
    }
    char **plain = NULL;
    size_t nplain = 0;
    int rc = 0;
    pool_served *v = calloc(reg.n, sizeof *v);
    if (!v || catalog_plain_names(&c, &plain, &nplain) != 0) {
        rc = -1;
        goto out;
    }
    for (size_t i = 0; i < reg.n; i++) {
        const pool_def *p = &reg.p[i];
        if (p->state != PS_LIVE) continue;
        if (!reg_served_name(&reg, p, plain, nplain, v[*n].name, sizeof v[*n].name, NULL)) continue;
        memcpy(v[*n].id, p->id, POOL_ID_LEN + 1);
        (*n)++;
    }
out:
    free_names(plain, nplain);
    catalog_free(&c);
    reg_free(&reg);
    if (rc) {
        free(v);
        *n = 0;
        return -1;
    }
    *out = v;
    return 0;
}

int pool_share_find(const char *name, char id[33])
{
    pool_served *v;
    size_t n;
    if (pool_share_served(&v, &n) != 0) return -1;
    int found = 0;
    for (size_t i = 0; i < n && !found; i++)
        if (!strcmp(v[i].name, name)) {
            memcpy(id, v[i].id, 33);
            found = 1;
        }
    free(v);
    return found;
}

/* A snapshot of the live pool id (0), else an HTTP status. */
static int live_pool(const char *pool_id, pool_def *out)
{
    pool_reg reg;
    memset(out, 0, sizeof *out);
    if (sys_reg_snapshot(&reg) != 0) return 500;
    pool_def *p = reg_find(&reg, pool_id);
    int st = !p || p->state != PS_LIVE ? 404 : pool_def_clone(p, out) ? 500 : 0;
    reg_free(&reg);
    return st;
}

int pool_share_locate(const char *pool_id, const char *path, pool_share_item *it)
{
    memset(it, 0, sizeof *it);
    pool_def p;
    int st = live_pool(pool_id, &p);
    if (st) return st;
    perr e = { 0 };
    pview v;
    plocated loc;
    if (view_open(&v, &p, NULL, 0, VIEW_LIST, STORES_NONE, 0, &e) != 0) {
        pool_def_free(&p);
        return perr_status_of(&e);
    }
    if (view_locate(&v, path, &loc, &e) != 0) {
        view_close(&v);
        pool_def_free(&p);
        return perr_status_of(&e);
    }
    st = 0;
    if (loc.kind == K_NONE) st = 404;
    else {
        it->folder = loc.kind == K_FOLDER;
        it->available = loc.available;
        memcpy(it->member, loc.member->dir, POOL_ID_LEN + 1);
    }
    view_close(&v);
    pool_def_free(&p);
    return st;
}

static int cmp_child(const void *x, const void *y)
{
    return strcmp(((const pool_share_child *)x)->name, ((const pool_share_child *)y)->name);
}

int pool_share_list(const char *pool_id, const char *folder, pool_share_child **out, size_t *nout)
{
    *out = NULL;
    *nout = 0;
    pool_def p;
    int st = live_pool(pool_id, &p);
    if (st) return st;
    perr e = { 0 };
    pview v;
    /* Member listings and hide filters of one journal state (as pool.c route_browse). */
    for (int tries = 1;; tries++) {
        unsigned long long seq0 = sys_jr_seq();
        if (view_open(&v, &p, NULL, 0, VIEW_ROOT, STORES_NONE, 0, &e) != 0) {
            pool_def_free(&p);
            return perr_status_of(&e);
        }
        int bad = 0;
        for (size_t i = 0; i < v.n && !bad; i++)
            if (v.m[i].proof != PF_ERROR && !view_browse(&v, &v.m[i], folder, &e)) bad = 1;
        if (bad) {
            view_close(&v);
            pool_def_free(&p);
            return perr_status_of(&e);
        }
        if (sys_jr_seq() == seq0 || tries >= 8) break;
        view_close(&v);
    }
    pool_share_child *c = NULL;
    size_t n = 0, cap = 0;
    int self = folder[0] ? K_NONE : K_FOLDER, is_file = 0;
    st = 0;
    for (size_t i = 0; i < v.n && !st; i++)
        if (v.m[i].proof == PF_ERROR) st = 500; /* Go: member_error */
    for (size_t i = 0; i < v.n && !st; i++) {
        pmem *m = &v.m[i];
        pbrowse *b = view_browse(&v, m, folder, &e);
        if (!b) {
            st = perr_status_of(&e);
            break;
        }
        if (b->status == 3 && self == K_NONE) is_file = 1;
        if (b->status != 0) continue;
        if (self == K_NONE && is_file) continue; /* the lowest seq decided: a file */
        self = K_FOLDER;
        for (size_t k = 0; k < b->n; k++) {
            size_t j;
            for (j = 0; j < n; j++)
                if (!strcmp(c[j].name, b->c[k].name)) break;
            if (j < n) continue; /* the lowest seq holder wins (resolve.go) */
            if (n == cap) {
                cap = cap ? cap * 2 : 32;
                pool_share_child *nc = realloc(c, cap * sizeof *nc);
                if (!nc) {
                    st = 500;
                    break;
                }
                c = nc;
            }
            memset(&c[n], 0, sizeof c[n]);
            if (!(c[n].name = strdup(b->c[k].name))) {
                st = 500;
                break;
            }
            c[n].folder = b->c[k].folder;
            c[n].available = b->proven && m->proof == PF_PROVEN;
            memcpy(c[n].member, m->dir, POOL_ID_LEN + 1);
            n++;
        }
    }
    if (!st && self == K_NONE) st = is_file ? 409 : 404;
    view_close(&v);
    pool_def_free(&p);
    if (st) {
        pool_share_list_free(c, n);
        return st;
    }
    if (n) qsort(c, n, sizeof *c, cmp_child);
    *out = c;
    *nout = n;
    return 0;
}

void pool_share_list_free(pool_share_child *c, size_t n)
{
    for (size_t i = 0; i < n; i++) free(c[i].name);
    free(c);
}

void pool_share_before_request(const char *pool_id)
{
    if (S.inited && pool_id && pool_id[0]) engine_before_request(pool_id);
}
