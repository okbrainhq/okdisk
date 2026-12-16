/* pool_status.c - what the admin site's status and insights pages show of shared directories
 * (groupStatus, groupInsights, statusView, journalView and checkPlainDirName of
 * linux/server/pools.go, pool_ops.go). Entry points in pool_api.h; admin.c calls them.
 *
 * Member directories leave the core's lists and are shown under their pool; every served pool
 * appears once among the directories. Output objects are re-encoded with sorted keys, as Go
 * re-encodes the decoded `status` / `insights` maps. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_api.h"
#include "pool_int.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* ---------------- the view of the live directories (dirView) ---------------- */

typedef struct sview {
    int have_reg;
    pool_reg reg;
    const pj_val **plain, **members;
    size_t nplain, nmembers;
    /* served pools: registry index and the name they are served with */
    size_t *served;
    char **served_name;
    size_t nserved;
    const pj_val *dirs;
} sview;

static int is_member(const sview *v, const pj_val *d)
{
    if (pool_reserved_name(pj_gets(d, "name", ""))) return 1;
    return v->have_reg && reg_by_member(&v->reg, pj_gets(d, "id", ""), NULL) != NULL;
}

static const pj_val *by_id(const sview *v, const char *id)
{
    for (size_t i = 0; v->dirs && v->dirs->t == PJ_ARR && i < v->dirs->n; i++)
        if (!strcmp(pj_gets(v->dirs->items[i], "id", ""), id)) return v->dirs->items[i];
    return NULL;
}

static void sview_free(sview *v)
{
    for (size_t i = 0; i < v->nserved; i++) free(v->served_name[i]);
    free(v->served);
    free(v->served_name);
    free(v->plain);
    free(v->members);
    if (v->have_reg) reg_free(&v->reg);
    memset(v, 0, sizeof *v);
}

static int sview_open(sview *v, const pj_val *dirs)
{
    perr e = { 0 };
    memset(v, 0, sizeof *v);
    v->dirs = dirs;
    if (sys_ok(&e) == 0 && sys_reg_snapshot(&v->reg) == 0) v->have_reg = 1;
    perr_clear(&e);
    size_t n = dirs && dirs->t == PJ_ARR ? dirs->n : 0;
    v->plain = calloc(n + 1, sizeof *v->plain);
    v->members = calloc(n + 1, sizeof *v->members);
    char **names = calloc(n + 1, sizeof *names);
    if (!v->plain || !v->members || !names) {
        free(names);
        return -1;
    }
    size_t nn = 0;
    for (size_t i = 0; i < n; i++) {
        const pj_val *d = dirs->items[i];
        if (is_member(v, d)) {
            v->members[v->nmembers++] = d;
            continue;
        }
        v->plain[v->nplain++] = d;
        const char *nm = pj_gets(d, "name", "");
        if (*nm) names[nn++] = (char *)nm;
    }
    if (v->have_reg && v->reg.n) {
        v->served = calloc(v->reg.n, sizeof *v->served);
        v->served_name = calloc(v->reg.n, sizeof *v->served_name);
        if (!v->served || !v->served_name) {
            free(names);
            return -1;
        }
        /* registry order, as ServedNames */
        for (size_t i = 0; i < v->reg.n; i++) {
            char nm[POOL_MAX_NAME + 16];
            if (v->reg.p[i].state != PS_LIVE || !reg_served_name(&v->reg, &v->reg.p[i], names, nn, nm, sizeof nm, NULL)) continue;
            v->served[v->nserved] = i;
            if (!(v->served_name[v->nserved] = strdup(nm))) {
                free(names);
                return -1;
            }
            v->nserved++;
        }
    }
    free(names);
    return 0;
}

static int healthy(const pj_val *d)
{
    return d && !strcmp(pj_gets(d, "state", ""), "ok") && pj_geti(d, "stores_online", 0) >= 1 && !pj_getb(d, "latest_unknown");
}

static const char *pool_state_of(const sview *v, const pool_def *p)
{
    if (pool_binned_count(p) > 0) return "degraded";
    for (size_t i = 0; i < p->nm; i++)
        if (!p->m[i].trash_id[0] && !healthy(by_id(v, p->m[i].dir_id))) return "degraded";
    return "ok";
}

/* Active members (not in the bin) in seq order. */
static size_t active_members(const pool_def *p, size_t *idx, size_t cap) { return pool_active(p, idx, cap); }

/* ---------------- rows sorted by name ---------------- */

typedef struct nrow {
    const char *name;
    long long size;
    char *json;
} nrow;

static int cmp_name(const void *a, const void *b) { return strcmp(((const nrow *)a)->name, ((const nrow *)b)->name); }

static int cmp_size_name(const void *a, const void *b)
{
    const nrow *x = a, *y = b;
    if (x->size != y->size) return x->size > y->size ? -1 : 1;
    return strcmp(x->name, y->name);
}

/* qsort is not stable: ties keep their input order through an index. */
typedef struct srow {
    nrow r;
    size_t i;
} srow;

static int (*srow_cmp)(const void *, const void *);
static int cmp_srow(const void *a, const void *b)
{
    int c = srow_cmp(&((const srow *)a)->r, &((const srow *)b)->r);
    if (c) return c;
    return ((const srow *)a)->i < ((const srow *)b)->i ? -1 : 1;
}

static pthread_mutex_t sort_mu = PTHREAD_MUTEX_INITIALIZER;

static void stable_sort(nrow *rows, size_t n, int (*cmp)(const void *, const void *))
{
    srow *s = calloc(n + 1, sizeof *s);
    if (!s) return;
    for (size_t i = 0; i < n; i++) s[i].r = rows[i], s[i].i = i;
    pthread_mutex_lock(&sort_mu);
    srow_cmp = cmp;
    qsort(s, n, sizeof *s, cmp_srow);
    pthread_mutex_unlock(&sort_mu);
    for (size_t i = 0; i < n; i++) rows[i] = s[i].r;
    free(s);
}

static char *val_json(const pj_val *v)
{
    pj_buf b;
    pb_init(&b);
    pb_val(&b, v);
    return pb_take(&b, NULL);
}

static void emit_rows(pj_buf *b, nrow *rows, size_t n)
{
    pb_c(b, '[');
    for (size_t i = 0; i < n; i++) {
        pb_sep(b);
        pb_s(b, rows[i].json ? rows[i].json : "null");
        free(rows[i].json);
    }
    pb_c(b, ']');
}

/* ---------------- groupStatus ---------------- */

static char *member_info(const sview *v, const pj_val *d, const char *where)
{
    char *keys_v[6] = { 0 };
    const char *keys[6];
    size_t n = 0;
    const pool_member *m = NULL;
    const pool_def *p = v->have_reg ? reg_by_member(&v->reg, pj_gets(d, "id", ""), &m) : NULL;
    pj_buf b;
    pb_init(&b);
    char seq[24], wh[64];
    snprintf(wh, sizeof wh, "\"%s\"", where);
    if (p) {
        pj_buf t;
        keys[n] = "pool", pb_init(&t), pb_str(&t, p->id), keys_v[n++] = pb_take(&t, NULL);
        keys[n] = "pool_name", pb_init(&t), pb_str(&t, p->name), keys_v[n++] = pb_take(&t, NULL);
        snprintf(seq, sizeof seq, "%d", m->seq);
        keys[n] = "seq", keys_v[n++] = strdup(seq);
        keys[n] = "pool_state", pb_init(&t), pb_str(&t, pool_state_name(p->state)), keys_v[n++] = pb_take(&t, NULL);
    } else {
        char pid[POOL_ID_LEN + 1];
        long long s;
        const char *pname;
        if (pool_parse_member_dir_name(pj_gets(d, "name", ""), pid, &s, &pname) == 0) {
            pj_buf t;
            keys[n] = "pool", pb_init(&t), pb_str(&t, pid), keys_v[n++] = pb_take(&t, NULL);
            keys[n] = "pool_name", pb_init(&t), pb_str(&t, pname), keys_v[n++] = pb_take(&t, NULL);
            snprintf(seq, sizeof seq, "%lld", s);
            keys[n] = "seq", keys_v[n++] = strdup(seq);
        }
        keys[n] = "unregistered", keys_v[n++] = strdup("true");
    }
    keys[n] = "where", keys_v[n++] = strdup(wh);
    pb_obj_with(&b, d, keys, (const char *const *)keys_v, n);
    for (size_t i = 0; i < n; i++)
        if (!keys_v[i]) b.oom = 1;
    for (size_t i = 0; i < n; i++) free(keys_v[i]);
    return pb_take(&b, NULL);
}

typedef struct mrow {
    char *json;
    const char *pool_name;
    long long seq;
    size_t i;
    char pname_buf[POOL_MAX_NAME + 1];
} mrow;

static int cmp_mrow(const void *a, const void *b)
{
    const mrow *x = a, *y = b;
    int c = strcmp(x->pool_name, y->pool_name);
    if (c) return c;
    if (x->seq != y->seq) return x->seq < y->seq ? -1 : 1;
    return x->i < y->i ? -1 : 1;
}

static void mrow_keys(const sview *v, const pj_val *d, mrow *r)
{
    const pool_member *m = NULL;
    const pool_def *p = v->have_reg ? reg_by_member(&v->reg, pj_gets(d, "id", ""), &m) : NULL;
    r->pool_name = "";
    r->seq = 0;
    if (p) {
        pool_cpy(r->pname_buf, sizeof r->pname_buf, p->name);
        r->pool_name = r->pname_buf;
        r->seq = m->seq;
        return;
    }
    char pid[POOL_ID_LEN + 1];
    const char *pname;
    if (pool_parse_member_dir_name(pj_gets(d, "name", ""), pid, &r->seq, &pname) == 0) {
        pool_cpy(r->pname_buf, sizeof r->pname_buf, pname);
        r->pool_name = r->pname_buf;
    }
}

char *pool_group_status(const char *core_json, size_t len)
{
    char err[160];
    pj_val *core = pj_parse(core_json, len, err, sizeof err);
    if (!core || core->t != PJ_OBJ) {
        pj_free(core);
        return NULL;
    }
    sview v;
    pj_buf b, dirs_b, mem_b, trash_b, purged_b;
    pb_init(&b), pb_init(&dirs_b), pb_init(&mem_b), pb_init(&trash_b), pb_init(&purged_b);
    char *out = NULL;
    mrow *mrows = NULL;
    size_t nm = 0;
    if (sview_open(&v, pj_get(core, "dirs")) != 0) goto done;
    /* dirs: plain directories as the core reports them, served pools once */
    {
        size_t n = 0;
        nrow *rows = calloc(v.nplain + v.nserved + 1, sizeof *rows);
        if (!rows) goto done;
        for (size_t i = 0; i < v.nplain; i++) {
            rows[n].name = pj_gets(v.plain[i], "name", "");
            rows[n++].json = val_json(v.plain[i]);
        }
        for (size_t s = 0; s < v.nserved; s++) {
            const pool_def *p = &v.reg.p[v.served[s]];
            const char *state = pool_state_of(&v, p);
            size_t idx[512], na = active_members(p, idx, 512);
            pj_buf e;
            pb_init(&e);
            pb_c(&e, '{'); /* keys in sorted order, as Go encodes a map */
            pb_kstr(&e, "id", p->id);
            pb_kbool(&e, "latest_unknown", strcmp(state, "ok") != 0);
            pb_kint(&e, "members", (long long)p->nm);
            pb_kstr(&e, "mode", "shared");
            pb_kstr(&e, "name", v.served_name[s]);
            pb_kint(&e, "replicas", 1);
            pb_kstr(&e, "state", state);
            long long online = 0, nids = 0;
            int writable = 1;
            pb_key(&e, "stores");
            pb_c(&e, '[');
            for (size_t k = 0; k < na; k++) {
                const pj_val *d = by_id(&v, p->m[idx[k]].dir_id);
                if (!d) {
                    writable = 0;
                    continue;
                }
                const pj_val *st = pj_get(d, "stores");
                for (size_t j = 0; st && st->t == PJ_ARR && j < st->n; j++) {
                    const char *sid = pj_str(st->items[j]);
                    if (!sid) continue;
                    pb_sep(&e);
                    pb_str(&e, sid);
                    nids++;
                }
                online += pj_geti(d, "stores_online", 0);
                if (!pj_getb(d, "writable")) writable = 0;
            }
            pb_c(&e, ']');
            pb_kint(&e, "stores_online", online);
            pb_kbool(&e, "writable", writable && nids > 0);
            pb_c(&e, '}');
            rows[n].name = v.served_name[s];
            rows[n++].json = pb_take(&e, NULL);
        }
        stable_sort(rows, n, cmp_name);
        emit_rows(&dirs_b, rows, n);
        free(rows);
    }
    /* pool_members: live members, then those in the bin and the purged ones */
    {
        const pj_val *tr = pj_get(core, "trashed_dirs"), *pu = pj_get(core, "purged_dirs");
        size_t cap = v.nmembers + (tr && tr->t == PJ_ARR ? tr->n : 0) + (pu && pu->t == PJ_ARR ? pu->n : 0) + 1;
        mrows = calloc(cap, sizeof *mrows);
        if (!mrows) goto done;
        for (size_t i = 0; i < v.nmembers; i++) {
            mrow_keys(&v, v.members[i], &mrows[nm]);
            mrows[nm].i = nm;
            mrows[nm++].json = member_info(&v, v.members[i], "live");
        }
        const pj_val *lists[2] = { tr, pu };
        pj_buf *kept[2] = { &trash_b, &purged_b };
        const char *where[2] = { "bin", "purged" };
        for (int k = 0; k < 2; k++) {
            if (!lists[k]) continue;
            pb_c(kept[k], '[');
            for (size_t i = 0; lists[k]->t == PJ_ARR && i < lists[k]->n; i++) {
                const pj_val *d = lists[k]->items[i];
                if (d->t != PJ_OBJ) continue;
                if (is_member(&v, d)) {
                    mrow_keys(&v, d, &mrows[nm]);
                    mrows[nm].i = nm;
                    mrows[nm++].json = member_info(&v, d, where[k]);
                } else {
                    pb_sep(kept[k]);
                    pb_val(kept[k], d);
                }
            }
            pb_c(kept[k], ']');
        }
        qsort(mrows, nm, sizeof *mrows, cmp_mrow);
        pb_c(&mem_b, '[');
        for (size_t i = 0; i < nm; i++) {
            pb_sep(&mem_b);
            pb_s(&mem_b, mrows[i].json ? mrows[i].json : "null");
            if (!mrows[i].json) mem_b.oom = 1;
        }
        pb_c(&mem_b, ']');
    }
    {
        char *dj = pb_take(&dirs_b, NULL), *mj = pb_take(&mem_b, NULL);
        char *tj = pj_get(core, "trashed_dirs") ? pb_take(&trash_b, NULL) : NULL;
        char *pj = pj_get(core, "purged_dirs") ? pb_take(&purged_b, NULL) : NULL;
        const char *keys[4] = { "dirs", "pool_members" };
        const char *vals[4] = { dj, mj };
        size_t nk = 2;
        if (tj) keys[nk] = "trashed_dirs", vals[nk++] = tj;
        if (pj) keys[nk] = "purged_dirs", vals[nk++] = pj;
        if (dj && mj && (tj || !pj_get(core, "trashed_dirs")) && (pj || !pj_get(core, "purged_dirs"))) {
            pb_obj_with(&b, core, keys, vals, nk);
            out = pb_take(&b, NULL);
        }
        free(dj), free(mj), free(tj), free(pj);
    }
done:
    for (size_t i = 0; mrows && i < nm; i++) free(mrows[i].json);
    free(mrows);
    pb_free(&b), pb_free(&dirs_b), pb_free(&mem_b), pb_free(&trash_b), pb_free(&purged_b);
    sview_free(&v);
    pj_free(core);
    return out;
}

/* ---------------- groupInsights ---------------- */

/* mergeSized: entries with the same identity are summed; ordered by size_bytes (then the first
 * identity key); cut to limit. */
typedef struct sized {
    const pj_val *base;
    char key[1200];
    long long sum[2];
    const char *first;
} sized;

static int cmp_sized(const void *a, const void *b)
{
    const sized *x = a, *y = b;
    if (x->sum[0] != y->sum[0]) return x->sum[0] > y->sum[0] ? -1 : 1;
    return strcmp(x->first, y->first);
}

typedef struct ssort {
    sized s;
    size_t i;
} ssort;

static int cmp_ssort(const void *a, const void *b)
{
    int c = cmp_sized(&((const ssort *)a)->s, &((const ssort *)b)->s);
    if (c) return c;
    return ((const ssort *)a)->i < ((const ssort *)b)->i ? -1 : 1;
}

static long long sat_add(long long a, long long b)
{
    if (b > 0 && a > 0x7fffffffffffffffLL - b) return 0x7fffffffffffffffLL;
    return a + b;
}

/* sum keys: size_bytes first (the sort key) */
static void merge_sized(pj_buf *out, const pj_val *const *lists, size_t nlists, const char *const *identity, size_t nid,
                        const char *const *sum, size_t nsum, size_t limit)
{
    size_t cap = 0;
    for (size_t l = 0; l < nlists; l++) cap += lists[l] && lists[l]->t == PJ_ARR ? lists[l]->n : 0;
    ssort *s = calloc(cap + 1, sizeof *s);
    size_t n = 0;
    if (!s) {
        out->oom = 1;
        return;
    }
    for (size_t l = 0; l < nlists; l++) {
        for (size_t i = 0; lists[l] && lists[l]->t == PJ_ARR && i < lists[l]->n; i++) {
            const pj_val *it = lists[l]->items[i];
            if (it->t != PJ_OBJ) continue;
            char key[1200] = "";
            size_t kl = 0;
            for (size_t k = 0; k < nid; k++) {
                const char *v = pj_str(pj_get(it, identity[k]));
                kl += (size_t)snprintf(key + kl, kl < sizeof key ? sizeof key - kl : 0, "%s%c", v ? v : "", 1);
                if (kl >= sizeof key) kl = sizeof key - 1;
            }
            size_t j;
            for (j = 0; j < n && strcmp(s[j].s.key, key); j++) {
            }
            if (j == n) {
                s[n].s.base = it;
                pool_cpy(s[n].s.key, sizeof s[n].s.key, key);
                const char *f = pj_str(pj_get(it, identity[0]));
                s[n].s.first = f ? f : "";
                for (size_t k = 0; k < nsum; k++) s[n].s.sum[k] = pj_geti(it, sum[k], 0);
                s[n].i = n;
                n++;
                continue;
            }
            for (size_t k = 0; k < nsum; k++) s[j].s.sum[k] = sat_add(s[j].s.sum[k], pj_geti(it, sum[k], 0));
        }
    }
    qsort(s, n, sizeof *s, cmp_ssort);
    if (n > limit) n = limit;
    pb_c(out, '[');
    for (size_t i = 0; i < n; i++) {
        char v[2][24];
        const char *vals[2];
        for (size_t k = 0; k < nsum; k++) snprintf(v[k], sizeof v[k], "%lld", s[i].s.sum[k]), vals[k] = v[k];
        pb_sep(out);
        pb_obj_with(out, s[i].s.base, sum, vals, nsum);
    }
    pb_c(out, ']');
    free(s);
}

/* The pool a member directory is shown as (index into v->served), or -1. */
static long shown_as(const sview *v, const char *dir_id)
{
    for (size_t s = 0; s < v->nserved; s++) {
        const pool_def *p = &v->reg.p[v->served[s]];
        for (size_t i = 0; i < p->nm; i++)
            if (!p->m[i].trash_id[0] && !strcmp(p->m[i].dir_id, dir_id)) return (long)s;
    }
    return -1;
}

char *pool_group_insights(const char *core_json, size_t len)
{
    char err[160];
    pj_val *core = pj_parse(core_json, len, err, sizeof err);
    if (!core || core->t != PJ_OBJ) {
        pj_free(core);
        return NULL;
    }
    sview v;
    char *out = NULL, *dirs_j = NULL, *stores_j = NULL, *largest_j = NULL, *summary_j = NULL;
    size_t nmerged = 0;
    if (sview_open(&v, pj_get(core, "dirs")) != 0) goto done;
    {
        nrow *rows = calloc(v.nplain + v.nserved + 1, sizeof *rows);
        const pj_val **parts = calloc(v.nmembers + 1, sizeof *parts);
        const pj_val **tops = calloc(v.nmembers + 1, sizeof *tops), **largest = calloc(v.nmembers + 1, sizeof *largest);
        size_t n = 0;
        if (!rows || !parts || !tops || !largest) {
            free(rows), free(parts), free(tops), free(largest);
            goto done;
        }
        for (size_t i = 0; i < v.nplain; i++) {
            rows[n].name = pj_gets(v.plain[i], "name", "");
            rows[n].size = pj_geti(v.plain[i], "size_bytes", 0);
            rows[n++].json = val_json(v.plain[i]);
        }
        for (size_t s = 0; s < v.nserved; s++) {
            const pool_def *p = &v.reg.p[v.served[s]];
            size_t np = 0;
            for (size_t i = 0; i < v.nmembers; i++)
                if (shown_as(&v, pj_gets(v.members[i], "id", "")) == (long)s) parts[np++] = v.members[i];
            const char *state = np < p->nm ? "degraded" : "ok";
            long long size = 0, files = 0, tb = 0, tf = 0, online = 0;
            pj_buf e;
            pb_init(&e);
            pj_buf st;
            pb_init(&st);
            pb_c(&st, '[');
            for (size_t k = 0; k < np; k++) {
                const pj_val *d = parts[k];
                size = sat_add(size, pj_geti(d, "size_bytes", 0));
                files = sat_add(files, pj_geti(d, "file_count", 0));
                tb = sat_add(tb, pj_geti(d, "trash_bytes", 0));
                tf = sat_add(tf, pj_geti(d, "trash_file_count", 0));
                const pj_val *ss = pj_get(d, "stores");
                for (size_t j = 0; ss && ss->t == PJ_ARR && j < ss->n; j++)
                    if (pj_str(ss->items[j])) pb_sep(&st), pb_str(&st, pj_str(ss->items[j]));
                long long mo = pj_geti(d, "stores_online", 0);
                online += mo;
                if (strcmp(pj_gets(d, "state", ""), "ok") != 0 || mo < 1) state = "degraded";
                tops[k] = pj_get(d, "top_entries");
                largest[k] = pj_get(d, "largest_files");
            }
            pb_c(&st, ']');
            char *stj = pb_take(&st, NULL);
            static const char *const id_tops[] = { "name", "kind" }, *const sum_tops[] = { "size_bytes", "file_count" };
            static const char *const id_large[] = { "path" }, *const sum_large[] = { "size_bytes" };
            pb_c(&e, '{');
            pb_kint(&e, "file_count", files);
            pb_kstr(&e, "id", p->id);
            pb_key(&e, "largest_files");
            merge_sized(&e, largest, np, id_large, 1, sum_large, 1, 10);
            pb_kint(&e, "members", (long long)p->nm);
            pb_kstr(&e, "mode", "shared");
            pb_kstr(&e, "name", v.served_name[s]);
            pb_kint(&e, "replicas", 1);
            pb_kint(&e, "replicated_bytes", size);
            pb_kint(&e, "size_bytes", size);
            pb_kstr(&e, "state", state);
            pb_key(&e, "stores");
            pb_s(&e, stj ? stj : "[]");
            pb_kint(&e, "stores_online", online);
            pb_key(&e, "top_entries");
            merge_sized(&e, tops, np, id_tops, 2, sum_tops, 2, 12);
            pb_kint(&e, "trash_bytes", tb);
            pb_kint(&e, "trash_file_count", tf);
            pb_c(&e, '}');
            free(stj);
            rows[n].name = v.served_name[s];
            rows[n].size = size;
            rows[n++].json = pb_take(&e, NULL);
        }
        /* Go: listEntries sorts by name, then by size (stable) */
        stable_sort(rows, n, cmp_name);
        stable_sort(rows, n, cmp_size_name);
        nmerged = n;
        pj_buf d;
        pb_init(&d);
        emit_rows(&d, rows, n);
        dirs_j = pb_take(&d, NULL);
        free(rows), free(parts), free(tops), free(largest);
    }
    /* per store: the member a store holds is shown as its pool */
    const pj_val *stores = pj_get(core, "stores");
    if (stores) {
        pj_buf sb;
        pb_init(&sb);
        if (stores->t != PJ_ARR) {
            pb_val(&sb, stores);
        } else {
            pb_c(&sb, '[');
            for (size_t i = 0; i < stores->n; i++) {
                const pj_val *s = stores->items[i];
                pb_sep(&sb);
                if (s->t != PJ_OBJ) {
                    pb_val(&sb, s);
                    continue;
                }
                const pj_val *sd = pj_get(s, "dirs");
                size_t cnt = sd && sd->t == PJ_ARR ? sd->n : 0, nk = 0;
                nrow *kept = calloc(cnt + 1, sizeof *kept);
                long *pool_of = calloc(cnt + 1, sizeof *pool_of); /* kept index -> served index (-1 plain) */
                long long *psize = calloc(cnt + 1, sizeof *psize), *pfiles = calloc(cnt + 1, sizeof *pfiles);
                const pj_val **pstate = calloc(cnt + 1, sizeof *pstate);
                long long hidden = 0;
                if (!kept || !pool_of || !psize || !pfiles || !pstate) {
                    sb.oom = 1;
                    free(kept), free(pool_of), free(psize), free(pfiles), free(pstate);
                    continue;
                }
                for (size_t k = 0; k < cnt; k++) {
                    const pj_val *d = sd->items[k];
                    long sp = shown_as(&v, pj_gets(d, "id", ""));
                    if (sp >= 0) {
                        size_t j;
                        for (j = 0; j < nk && pool_of[j] != sp; j++) {
                        }
                        if (j == nk) {
                            pool_of[nk] = sp;
                            pstate[nk] = pj_get(d, "state");
                            kept[nk].name = v.served_name[sp];
                            nk++;
                        } else {
                            hidden++;
                        }
                        psize[j] = sat_add(psize[j], pj_geti(d, "size_bytes", 0));
                        pfiles[j] = sat_add(pfiles[j], pj_geti(d, "file_count", 0));
                    } else if (is_member(&v, d)) {
                        hidden++; /* a member that is not served */
                    } else {
                        pool_of[nk] = -1;
                        kept[nk].name = pj_gets(d, "name", "");
                        kept[nk].size = pj_geti(d, "size_bytes", 0);
                        kept[nk++].json = val_json(d);
                    }
                }
                for (size_t j = 0; j < nk; j++) {
                    if (pool_of[j] < 0) continue;
                    const pool_def *p = &v.reg.p[v.served[pool_of[j]]];
                    pj_buf e;
                    pb_init(&e);
                    pb_c(&e, '{');
                    pb_kint(&e, "file_count", pfiles[j]);
                    pb_kstr(&e, "id", p->id);
                    pb_kstr(&e, "mode", "shared");
                    pb_kstr(&e, "name", v.served_name[pool_of[j]]);
                    pb_kint(&e, "replicas", 1);
                    pb_kint(&e, "size_bytes", psize[j]);
                    pb_key(&e, "state");
                    if (pstate[j]) pb_val(&e, pstate[j]);
                    else pb_s(&e, "null");
                    pb_c(&e, '}');
                    kept[j].size = psize[j];
                    kept[j].json = pb_take(&e, NULL);
                }
                stable_sort(kept, nk, cmp_size_name);
                pj_buf kb;
                pb_init(&kb);
                emit_rows(&kb, kept, nk);
                char *kj = pb_take(&kb, NULL);
                char dc[24];
                snprintf(dc, sizeof dc, "%lld", pj_geti(s, "dir_count", 0) - hidden);
                const char *keys[2];
                const char *vals[2];
                size_t nkv = 0;
                if (sd) keys[nkv] = "dirs", vals[nkv++] = kj ? kj : "[]";
                if (pj_get(s, "dir_count")) keys[nkv] = "dir_count", vals[nkv++] = dc;
                pb_obj_with(&sb, s, keys, vals, nkv);
                free(kj);
                free(kept), free(pool_of), free(psize), free(pfiles), free(pstate);
            }
            pb_c(&sb, ']');
        }
        stores_j = pb_take(&sb, NULL);
    }
    /* largest files overall: name the pool, never a member */
    const pj_val *lf = pj_get(core, "largest_files");
    if (lf) {
        pj_buf lb;
        pb_init(&lb);
        pb_c(&lb, '[');
        for (size_t i = 0; lf->t == PJ_ARR && i < lf->n; i++) {
            const pj_val *f = lf->items[i];
            const char *id = pj_gets(f, "dir_id", "");
            long sp = shown_as(&v, id);
            if (sp >= 0) {
                const pool_def *p = &v.reg.p[v.served[sp]];
                pj_buf t1, t2;
                pb_init(&t1), pb_init(&t2);
                pb_str(&t1, p->id);
                pb_str(&t2, v.served_name[sp]);
                char *a = pb_take(&t1, NULL), *b2 = pb_take(&t2, NULL);
                const char *keys[] = { "dir_id", "dir_name" };
                const char *vals[] = { a, b2 };
                pb_sep(&lb);
                pb_obj_with(&lb, f, keys, vals, 2);
                free(a), free(b2);
                continue;
            }
            if (pool_reserved_name(pj_gets(f, "dir_name", ""))) continue;
            if (v.have_reg && reg_by_member(&v.reg, id, NULL)) continue;
            pb_sep(&lb);
            pb_val(&lb, f);
        }
        pb_c(&lb, ']');
        largest_j = pb_take(&lb, NULL);
    }
    const pj_val *summary = pj_get(core, "summary");
    if (summary && summary->t == PJ_OBJ) {
        pj_buf sb;
        pb_init(&sb);
        char dc[24];
        snprintf(dc, sizeof dc, "%zu", nmerged);
        const char *keys[] = { "dir_count" };
        const char *vals[] = { dc };
        pb_obj_with(&sb, summary, keys, vals, pj_get(summary, "dir_count") ? 1 : 0);
        summary_j = pb_take(&sb, NULL);
    }
    {
        const char *keys[5];
        const char *vals[5];
        size_t n = 0;
        keys[n] = "dirs", vals[n++] = dirs_j;
        if (stores_j) keys[n] = "stores", vals[n++] = stores_j;
        if (largest_j) keys[n] = "largest_files", vals[n++] = largest_j;
        if (summary_j) keys[n] = "summary", vals[n++] = summary_j;
        if (dirs_j) {
            pj_buf b;
            pb_init(&b);
            pb_obj_with(&b, core, keys, vals, n);
            out = pb_take(&b, NULL);
        }
    }
done:
    free(dirs_j), free(stores_j), free(largest_j), free(summary_j);
    sview_free(&v);
    pj_free(core);
    return out;
}

/* ---------------- the registry and journal views of /api/status ---------------- */

/* Go encodes these views as maps: keys sorted (pb_val re-encodes them so). */
static char *sorted_view(void (*view)(pj_buf *))
{
    pj_buf b;
    size_t n;
    pb_init(&b);
    view(&b);
    char *raw = pb_take(&b, &n);
    pj_val *v = raw ? pj_parse(raw, n, NULL, 0) : NULL;
    if (!v) return raw;
    free(raw);
    pb_init(&b);
    pb_val(&b, v);
    pj_free(v);
    return pb_take(&b, NULL);
}

char *pool_status_registry_json(void)
{
    return sorted_view(pool_registry_view);
}

char *pool_status_journal_json(void)
{
    return sorted_view(pool_journal_view);
}

/* ---------------- checkPlainDirName ---------------- */

int pool_check_plain_dir_name(const char *name, ok_response *res)
{
    if (name && pool_reserved_name(name))
        return app_error(res, 400, "invalid_argument", "directory names starting with \".okdisk-pool/\" are reserved for shared directories") == 0 ? 1
                                                                                                                                              : -1;
    perr e = { 0 };
    pool_reg reg;
    if (sys_ok(&e) != 0) {
        perr_clear(&e);
        return 0;
    }
    if (sys_reg_snapshot(&reg) != 0) return 0;
    int taken = name && reg_live_by_name(&reg, name) != NULL;
    reg_free(&reg);
    if (!taken) return 0;
    return app_error(res, 409, "exists", "a shared directory named that already exists") == 0 ? 1 : -1;
}
