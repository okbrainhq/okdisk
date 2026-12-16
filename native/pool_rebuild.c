/* pool_rebuild.c - rebuilding a lost pools.json from the catalog (linux/pool/rebuild.go and
 * tryRebuild of linux/server/pool_lifecycle.go, plan §3.8 "Service directory lost").
 *
 * When pools.json is missing at start, the registry is empty and a rebuild is pending. It runs as
 * soon as the catalog can be read and is usable (initialised and authoritative): at start, on the
 * reconciler's timer, when the admin lists the shared directories and before one is created. The
 * member directories carry the pool id, their seq and the pool name in their reserved name
 * (".okdisk-pool/<pool id>/<seq>/<pool name>"); live and binned ones count, permanently deleted
 * ones are left out. Without member directories nothing is written. The pool settings and the
 * creation time cannot be read back (the defaults and the rebuild time are used).
 *
 * Unlike okdiskd, while the rebuild is still pending (the catalog cannot be read or is not
 * usable) nothing is decided: pool creation is refused (503 unavailable) and
 * pool_registered_member answers "unknown" (-1), so no new registry can hide what was lost. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_int.h"

#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

typedef struct rb_found {
    const char *id, *name, *trash;
    long long gen, deleted_at;
    int bin;
    char pool[POOL_ID_LEN + 1];
    long long seq;
    const char *pname;
} rb_found;

static int cmp_found(const void *x, const void *y)
{
    const rb_found *a = *(rb_found *const *)x, *b = *(rb_found *const *)y;
    int c = strcmp(a->pool, b->pool);
    if (c) return c;
    if (a->seq != b->seq) return a->seq < b->seq ? -1 : 1;
    if (a->gen != b->gen) return a->gen > b->gen ? -1 : 1;
    return strcmp(a->id, b->id);
}

static void note(rb_notes *n, const char *pool, const char *dir, const char *fmt, ...) __attribute__((format(printf, 4, 5)));
static void note(rb_notes *n, const char *pool, const char *dir, const char *fmt, ...)
{
    if (n->n >= sizeof n->v / sizeof n->v[0]) return;
    rb_note *x = &n->v[n->n++];
    pool_cpy(x->pool, sizeof x->pool, pool ? pool : "");
    pool_cpy(x->dir, sizeof x->dir, dir ? dir : "");
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(x->detail, sizeof x->detail, fmt, ap);
    va_end(ap);
}

/* Go's %q of a plain string, close enough for a note. */
static void quoted(char *out, size_t cap, const char *s)
{
    pj_buf b;
    pb_init(&b);
    pb_str(&b, s);
    char *t = pb_take(&b, NULL);
    pool_cpy(out, cap, t ? t : "\"\"");
    free(t);
}

int rebuild_registry(const pj_val *status, long long now, pool_reg *out, rb_notes *notes)
{
    memset(out, 0, sizeof *out);
    const pj_val *live = pj_get(status, "dirs"), *bin = pj_get(status, "trashed_dirs");
    size_t cap = (live && live->t == PJ_ARR ? live->n : 0) + (bin && bin->t == PJ_ARR ? bin->n : 0), nf = 0;
    rb_found *found = calloc(cap + 1, sizeof *found);
    rb_found **ord = calloc(cap + 1, sizeof *ord);
    if (!found || !ord) {
        free(found);
        free(ord);
        return -1;
    }
    /* cat.Dirs order: live, then binned; purged ones are never members of a rebuilt pool. */
    for (int k = 0; k < 2; k++) {
        const pj_val *arr = k ? bin : live;
        for (size_t i = 0; arr && arr->t == PJ_ARR && i < arr->n; i++) {
            const pj_val *d = arr->items[i];
            const char *name = pj_gets(d, "name", ""), *id = pj_gets(d, "id", "");
            if (!pool_reserved_name(name)) continue;
            rb_found *f = &found[nf];
            if (pool_parse_member_dir_name(name, f->pool, &f->seq, &f->pname) != 0 || !pool_valid_id(id)) {
                char q[600];
                quoted(q, sizeof q, name);
                note(notes, NULL, id, "directory %s has the reserved prefix but is not a member name; it was left out", q);
                continue;
            }
            f->id = id;
            f->name = name;
            f->bin = k;
            f->gen = pj_geti(d, k ? "deleted_generation" : "generation", 0);
            f->deleted_at = k ? pj_geti(d, "deleted_at", 0) : 0;
            f->trash = k ? pj_gets(d, "trash_id", "") : "";
            ord[nf] = f;
            nf++;
        }
    }
    qsort(ord, nf, sizeof *ord, cmp_found);
    int rc = 0;
    /* live names taken so far: pool id by name */
    for (size_t i = 0; i < nf && rc == 0;) {
        size_t j = i;
        while (j < nf && !strcmp(ord[j]->pool, ord[i]->pool)) j++;
        const char *pid = ord[i]->pool;
        pool_def p;
        memset(&p, 0, sizeof p);
        pool_cpy(p.id, sizeof p.id, pid);
        p.created = now;
        p.group_depth = 0;
        p.reserve_bytes = POOL_DEFAULT_RESERVE;
        p.next_seq = 1;
        p.m = calloc(j - i, sizeof *p.m);
        if (!p.m) {
            rc = -1;
            break;
        }
        char review[400] = "";
        const rb_found *best = NULL;
        int nlive = 0, nbin = 0;
        long long deleted_at = 0;
        for (size_t k = i; k < j; k++) {
            const rb_found *f = ord[k];
            if (!best || f->gen > best->gen) best = f;
            int dup = 0;
            for (size_t m = 0; m < p.nm; m++)
                if (p.m[m].seq == f->seq) dup = 1;
            if (dup) {
                note(notes, pid, f->id, "two directories claim member %lld; the older one was left out", f->seq);
                snprintf(review, sizeof review, "two directories claim one member seq");
                continue;
            }
            int used = 0;
            for (size_t r = 0; r < out->n && !used; r++)
                if (pool_member_by_dir(&out->p[r], f->id)) used = 1;
            for (size_t m = 0; m < p.nm && !used; m++)
                if (!strcmp(p.m[m].dir_id, f->id)) used = 1;
            for (size_t r = 0; r < nf && !used; r++)
                if (!strcmp(ord[r]->pool, f->id)) used = 1;
            if (used) {
                note(notes, pid, f->id, "the directory id is used twice; it was left out");
                continue;
            }
            pool_member *m = &p.m[p.nm++];
            m->seq = (int)f->seq;
            pool_cpy(m->dir_id, sizeof m->dir_id, f->id);
            if (f->bin) {
                nbin++;
                if (pool_valid_id(f->trash)) pool_cpy(m->trash_id, sizeof m->trash_id, f->trash);
                if (f->deleted_at > deleted_at) deleted_at = f->deleted_at;
            } else {
                nlive++;
            }
            if (f->seq >= p.next_seq) p.next_seq = f->seq + 1;
        }
        i = j;
        if (!p.nm) {
            pool_def_free(&p);
            continue;
        }
        p.name = strdup(best->pname);
        if (!p.name) {
            pool_def_free(&p);
            rc = -1;
            break;
        }
        if (nlive > 0 && nbin > 0) {
            snprintf(review, sizeof review, "%d members are live and %d are in the bin", nlive, nbin);
        } else if (nbin > 0) {
            p.state = PS_DELETED;
            p.has_deleted_at = 1;
            p.deleted_at = deleted_at > 0 ? deleted_at : now;
        } else {
            p.state = PS_LIVE;
            if (nlive < POOL_MIN_STORES) {
                snprintf(review, sizeof review, "only %d member was found; a shared directory is created with at least %d", nlive,
                         POOL_MIN_STORES);
            } else {
                const pool_def *other = reg_live_by_name(out, p.name);
                if (other) {
                    char q[POOL_MAX_NAME * 6 + 4];
                    quoted(q, sizeof q, p.name);
                    snprintf(review, sizeof review, "the name %.200s is also the name of shared directory %s", q, other->id);
                }
            }
        }
        if (review[0]) {
            p.state = PS_NEEDS_REVIEW;
            p.has_deleted_at = 0;
            p.deleted_at = 0;
            note(notes, pid, NULL, "needs review: %s", review);
        }
        char q[POOL_MAX_NAME * 6 + 4], why[300];
        quoted(q, sizeof q, p.name);
        const char *state = pool_state_name(p.state);
        size_t nm = p.nm;
        if (reg_add(out, &p) != 0) {
            pool_def_free(&p);
            rc = -1;
            break;
        }
        if (reg_validate(out, why, sizeof why) != 0) {
            out->n--;
            pool_def_free(&out->p[out->n]);
            note(notes, pid, NULL, "could not be rebuilt: invalid pool registry: %s", why);
            continue;
        }
        note(notes, pid, NULL, "rebuilt %.200s as %s with %zu members; settings are the defaults", q, state, nm);
    }
    free(found);
    free(ord);
    if (rc != 0) reg_free(out);
    return rc;
}

/* ---------------- tryRebuild ---------------- */

/* rb_mu serialises rebuild attempts and is held while a->data_mu is taken; rb_state_mu guards
 * the pending flag and the view and is a leaf (nothing is taken under it), so callers that hold
 * a->data_mu (the bin entry points, pool_registered_member from admin.c) can read the flag. */
static pthread_mutex_t rb_mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_mutex_t rb_state_mu = PTHREAD_MUTEX_INITIALIZER;
static int rb_pending;
static char *rb_view; /* {"at":..,"needs_review":..,"notes":[..],"pools":..} of the last rebuild */

void rebuild_set_pending(int on)
{
    pthread_mutex_lock(&rb_state_mu);
    rb_pending = on;
    pthread_mutex_unlock(&rb_state_mu);
}

int rebuild_pending(void)
{
    pthread_mutex_lock(&rb_state_mu);
    int p = rb_pending;
    pthread_mutex_unlock(&rb_state_mu);
    return p;
}

typedef struct rb_arg {
    pool_reg *rebuilt;
} rb_arg;

static int install_fn(pool_reg *r, void *arg, perr *e)
{
    rb_arg *a = arg;
    if (r->n > 0) return perr_set(e, PK_REGISTRY, "the registry is not empty");
    reg_free(r);
    *r = *a->rebuilt;
    memset(a->rebuilt, 0, sizeof *a->rebuilt);
    return 0;
}

int pool_try_rebuild(const char *why)
{
    pthread_mutex_lock(&rb_mu);
    if (!rebuild_pending()) {
        pthread_mutex_unlock(&rb_mu);
        return 0;
    }
    perr e = { 0 };
    if (sys_writable(&e) != 0) {
        perr_clear(&e);
        pthread_mutex_unlock(&rb_mu);
        return 0;
    }
    pcatalog c;
    if (catalog_load(&c, &e) != 0) {
        if (!strcmp(why, "start"))
            pool_log("WARNING", "no pool registry and the catalog cannot be read (%s); it is looked at again later", e.msg);
        perr_clear(&e);
        pthread_mutex_unlock(&rb_mu);
        return 0;
    }
    if (!c.usable) { /* nothing can be said yet: not initialised or not authoritative */
        catalog_free(&c);
        pthread_mutex_unlock(&rb_mu);
        return 0;
    }
    rebuild_set_pending(0);
    pool_reg rebuilt;
    rb_notes *notes = calloc(1, sizeof *notes);
    long long now = pool_now();
    if (!notes || rebuild_registry(c.doc, now, &rebuilt, notes) != 0) {
        catalog_free(&c);
        free(notes);
        rebuild_set_pending(1); /* nothing was decided: try again later */
        pthread_mutex_unlock(&rb_mu);
        pool_log("ERROR", "the pool registry could not be rebuilt from the catalog: out of memory");
        return 0;
    }
    catalog_free(&c);
    if (rebuilt.n == 0) {
        free(notes);
        pthread_mutex_unlock(&rb_mu);
        return 0;
    }
    size_t npools = rebuilt.n, review = 0;
    for (size_t i = 0; i < rebuilt.n; i++)
        if (rebuilt.p[i].state == PS_NEEDS_REVIEW) review++;
    rb_arg a = { &rebuilt };
    pthread_mutex_lock(&S.a->data_mu);
    int rc = sys_reg_update(install_fn, &a, &e);
    pthread_mutex_unlock(&S.a->data_mu);
    reg_free(&rebuilt);
    if (rc != 0) {
        pool_log("ERROR", "the pool registry could not be rebuilt from the catalog: %s", e.msg);
        perr_clear(&e);
        free(notes);
        pthread_mutex_unlock(&rb_mu);
        return 0;
    }
    pool_log("WARNING", "%s was missing; rebuilt %zu shared directories from the catalog (%zu need review). Their settings are the defaults",
             S.reg_path, npools, review);
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kint(&b, "at", pool_now());
    pb_kint(&b, "needs_review", (long long)review);
    pb_key(&b, "notes");
    pb_c(&b, '[');
    for (size_t i = 0; i < notes->n; i++) {
        const rb_note *n = &notes->v[i];
        pool_log("INFO", "registry rebuild: %s %s %s", n->pool, n->dir, n->detail);
        char t[sizeof n->pool + sizeof n->detail + 2];
        snprintf(t, sizeof t, "%s%s%s", n->pool, n->pool[0] ? " " : "", n->detail);
        pb_sep(&b);
        pb_str(&b, t);
    }
    pb_c(&b, ']');
    pb_kint(&b, "pools", (long long)npools);
    pb_c(&b, '}');
    char *view = pb_take(&b, NULL);
    pthread_mutex_lock(&rb_state_mu);
    free(rb_view);
    rb_view = view;
    pthread_mutex_unlock(&rb_state_mu);
    free(notes);
    pthread_mutex_unlock(&rb_mu);
    return 1;
}

void rebuild_view(pj_buf *b)
{
    pthread_mutex_lock(&rb_state_mu);
    if (rb_pending) pb_kbool(b, "rebuild_pending", 1);
    if (rb_view) {
        pb_key(b, "rebuilt");
        pb_s(b, rb_view);
    }
    pthread_mutex_unlock(&rb_state_mu);
}
