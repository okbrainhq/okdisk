/* pool_reg.c - see pool_reg.h. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_reg.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "pool_json.h"

static const char *const state_names[] = { "live", "deleted", "purging", "needs_review" };

const char *pool_state_name(pool_state_t s) { return (unsigned)s < 4 ? state_names[s] : "invalid"; }

static int parse_state(const char *s, pool_state_t *out)
{
    for (int i = 0; i < 4; i++)
        if (!strcmp(s, state_names[i])) {
            *out = (pool_state_t)i;
            return 0;
        }
    return -1;
}

void pool_def_free(pool_def *p)
{
    if (!p) return;
    free(p->name);
    free(p->m);
    p->name = NULL;
    p->m = NULL;
    p->nm = 0;
}

void reg_free(pool_reg *r)
{
    if (!r) return;
    for (size_t i = 0; i < r->n; i++) pool_def_free(&r->p[i]);
    free(r->p);
    r->p = NULL;
    r->n = 0;
}

int pool_def_clone(const pool_def *src, pool_def *dst)
{
    *dst = *src;
    dst->name = strdup(src->name ? src->name : "");
    dst->m = src->nm ? malloc(src->nm * sizeof *dst->m) : NULL;
    if (!dst->name || (src->nm && !dst->m)) {
        free(dst->name);
        free(dst->m);
        dst->name = NULL;
        dst->m = NULL;
        dst->nm = 0;
        return -1;
    }
    if (src->nm) memcpy(dst->m, src->m, src->nm * sizeof *dst->m);
    return 0;
}

int reg_clone(const pool_reg *src, pool_reg *dst)
{
    dst->n = 0;
    dst->p = src->n ? calloc(src->n, sizeof *dst->p) : NULL;
    if (src->n && !dst->p) return -1;
    for (size_t i = 0; i < src->n; i++) {
        if (pool_def_clone(&src->p[i], &dst->p[i]) != 0) {
            reg_free(dst);
            return -1;
        }
        dst->n = i + 1;
    }
    return 0;
}

/* ---------------- validation ---------------- */

static int fail(char *why, size_t cap, const char *fmt, const char *a, const char *b)
{
    snprintf(why, cap, fmt, a ? a : "", b ? b : "");
    return -1;
}

static int validate_pool(const pool_def *p, char *why, size_t cap)
{
    char buf[160];
    const char *np;
    if (!pool_valid_id(p->id)) return fail(why, cap, "pool id %.40s is not 32 lowercase hex characters", p->id, NULL);
    if ((np = pool_name_problem(p->name))) return fail(why, cap, "pool %s: %s", p->id, np);
    if (p->created < 0) return fail(why, cap, "pool %s: created is negative", p->id, NULL);
    if ((unsigned)p->state > PS_NEEDS_REVIEW) return fail(why, cap, "pool %s: unknown state", p->id, NULL);
    if (p->state == PS_LIVE && p->has_deleted_at)
        return fail(why, cap, "pool %s: a live pool must have deleted_at null", p->id, NULL);
    if (p->state == PS_DELETED && !p->has_deleted_at) return fail(why, cap, "pool %s: a deleted pool needs deleted_at", p->id, NULL);
    if (p->has_deleted_at && p->deleted_at < 0) return fail(why, cap, "pool %s: deleted_at is negative", p->id, NULL);
    if (p->group_depth < 0 || p->group_depth > POOL_MAX_GROUP_DEPTH)
        return fail(why, cap, "pool %s: settings: group_depth is out of range (0..512)", p->id, NULL);
    if (p->reserve_bytes < 0) return fail(why, cap, "pool %s: settings: reserve_bytes is negative", p->id, NULL);
    if (p->next_seq < 1 || p->next_seq > POOL_MAX_SEQ + 1) return fail(why, cap, "pool %s: next_seq is out of range", p->id, NULL);
    for (size_t j = 0; j < p->nm; j++) {
        const pool_member *m = &p->m[j];
        snprintf(buf, sizeof buf, "%zu", j);
        if (m->seq < 1) return fail(why, cap, "pool %s: members[%s]: seq is out of range", p->id, buf);
        if (m->seq >= p->next_seq) return fail(why, cap, "pool %s: members[%s]: seq is not below next_seq", p->id, buf);
        if (!pool_valid_id(m->dir_id)) return fail(why, cap, "pool %s: members[%s]: dir_id is malformed", p->id, buf);
        if (m->trash_id[0] && !pool_valid_id(m->trash_id))
            return fail(why, cap, "pool %s: members[%s]: trash_id is malformed", p->id, buf);
        for (size_t k = 0; k < j; k++) {
            if (p->m[k].seq == m->seq) return fail(why, cap, "pool %s: members[%s]: duplicate seq", p->id, buf);
            if (!strcmp(p->m[k].dir_id, m->dir_id)) return fail(why, cap, "pool %s: members[%s]: duplicate dir_id", p->id, buf);
        }
    }
    return 0;
}

int reg_validate(const pool_reg *r, char *why, size_t cap)
{
    for (size_t i = 0; i < r->n; i++) {
        const pool_def *p = &r->p[i];
        if (validate_pool(p, why, cap) != 0) return -1;
        for (size_t k = 0; k < i; k++) {
            if (!strcmp(r->p[k].id, p->id)) return fail(why, cap, "duplicate pool id %s", p->id, NULL);
            if (p->state == PS_LIVE && r->p[k].state == PS_LIVE && !strcmp(r->p[k].name, p->name))
                return fail(why, cap, "live pools %s and %s share a name", r->p[k].id, p->id);
        }
    }
    for (size_t i = 0; i < r->n; i++) {
        for (size_t j = 0; j < r->p[i].nm; j++) {
            const char *d = r->p[i].m[j].dir_id;
            for (size_t k = 0; k < r->n; k++) {
                if (!strcmp(r->p[k].id, d)) return fail(why, cap, "member dir_id %s is also a pool id", d, NULL);
                for (size_t l = 0; l < r->p[k].nm; l++) {
                    if ((k < i || (k == i && l < j)) && !strcmp(r->p[k].m[l].dir_id, d))
                        return fail(why, cap, "member dir_id %s is in two pools (%s)", d, r->p[k].id);
                }
            }
        }
    }
    return 0;
}

/* ---------------- decoding ---------------- */

static const char *const top_keys[] = { "version", "pools", NULL };
static const char *const pool_keys[] = { "id", "name", "created", "state", "deleted_at", "settings", "next_seq", "members", NULL };
static const char *const settings_keys[] = { "group_depth", "reserve_bytes", NULL };
static const char *const member_keys[] = { "seq", "dir_id", "state", "trash_id", NULL };

static int copy_id(char dst[POOL_ID_LEN + 1], const char *s)
{
    if (strlen(s) > POOL_ID_LEN) {
        memcpy(dst, s, POOL_ID_LEN); /* kept short; validation reports it */
        dst[POOL_ID_LEN] = '\0';
        dst[0] = dst[0] == 'X' ? 'Y' : 'X'; /* never a valid id */
        return 0;
    }
    strcpy(dst, s);
    return 0;
}

static int decode_member(const pj_val *v, pool_member *m, char *why, size_t cap)
{
    long long seq;
    const char *dir, *state, *trash;
    if (pj_only_keys(v, member_keys, why, cap) != 0) return -1;
    if (pj_dec_int(pj_get(v, "seq"), &seq) != 0 || pj_dec_str(pj_get(v, "dir_id"), &dir) != 0 ||
        pj_dec_str(pj_get(v, "state"), &state) != 0 || pj_dec_str(pj_get(v, "trash_id"), &trash) != 0)
        return fail(why, cap, "a member field has the wrong type", NULL, NULL);
    if (seq < 1 || seq > POOL_MAX_SEQ) return fail(why, cap, "member seq is out of range", NULL, NULL);
    if (strcmp(state, "active") != 0) return fail(why, cap, "member state \"%.32s\" is unknown", state, NULL);
    m->seq = (int)seq;
    copy_id(m->dir_id, dir);
    copy_id(m->trash_id, trash);
    return 0;
}

static int decode_pool(const pj_val *v, pool_def *p, char *why, size_t cap)
{
    const char *id, *name, *state;
    const pj_val *settings, *members, *del;
    memset(p, 0, sizeof *p);
    p->group_depth = 0;
    p->reserve_bytes = POOL_DEFAULT_RESERVE;
    if (pj_only_keys(v, pool_keys, why, cap) != 0) return -1;
    if (pj_dec_str(pj_get(v, "id"), &id) != 0 || pj_dec_str(pj_get(v, "name"), &name) != 0 ||
        pj_dec_str(pj_get(v, "state"), &state) != 0 || pj_dec_int(pj_get(v, "created"), &p->created) != 0 ||
        pj_dec_int(pj_get(v, "next_seq"), &p->next_seq) != 0)
        return fail(why, cap, "a pool field has the wrong type", NULL, NULL);
    copy_id(p->id, id);
    if (!(p->name = strdup(name))) return fail(why, cap, "out of memory", NULL, NULL);
    if (parse_state(state, &p->state) != 0) return fail(why, cap, "pool %s: unknown state \"%.32s\"", p->id, state);
    del = pj_get(v, "deleted_at");
    if (del && del->t != PJ_NULL) {
        if (!pj_int(del, &p->deleted_at)) return fail(why, cap, "pool %s: deleted_at has the wrong type", p->id, NULL);
        p->has_deleted_at = 1;
    }
    settings = pj_get(v, "settings");
    if (settings && settings->t != PJ_NULL) {
        const pj_val *gd = pj_get(settings, "group_depth"), *rb = pj_get(settings, "reserve_bytes");
        if (pj_only_keys(settings, settings_keys, why, cap) != 0) return -1;
        if (gd && pj_dec_int(gd, &p->group_depth) != 0) return fail(why, cap, "pool %s: group_depth has the wrong type", p->id, NULL);
        if (rb && rb->t != PJ_NULL && pj_dec_int(rb, &p->reserve_bytes) != 0)
            return fail(why, cap, "pool %s: reserve_bytes has the wrong type", p->id, NULL);
    }
    members = pj_get(v, "members");
    if (members && members->t != PJ_NULL) {
        if (members->t != PJ_ARR) return fail(why, cap, "pool %s: members is not a list", p->id, NULL);
        if (members->n && !(p->m = calloc(members->n, sizeof *p->m))) return fail(why, cap, "out of memory", NULL, NULL);
        for (size_t i = 0; i < members->n; i++) {
            if (decode_member(members->items[i], &p->m[i], why, cap) != 0) return -1;
            p->nm = i + 1;
        }
    }
    return 0;
}

int reg_decode(const char *data, size_t len, pool_reg *out, char *why, size_t cap)
{
    char perr[128];
    long long version;
    const pj_val *pools;
    size_t i = 0;
    memset(out, 0, sizeof *out);
    while (i < len && (data[i] == ' ' || data[i] == '\t' || data[i] == '\n' || data[i] == '\r')) i++;
    if (i == len || data[i] != '{') return fail(why, cap, "not a JSON object", NULL, NULL);
    pj_val *doc = pj_parse(data, len, perr, sizeof perr);
    if (!doc) return fail(why, cap, "%s", perr, NULL);
    if (pj_only_keys(doc, top_keys, why, cap) != 0) goto bad;
    if (pj_dec_int(pj_get(doc, "version"), &version) != 0) {
        fail(why, cap, "version has the wrong type", NULL, NULL);
        goto bad;
    }
    if (version != 1) {
        snprintf(why, cap, "unsupported version %lld (this build reads version 1)", version);
        goto bad;
    }
    pools = pj_get(doc, "pools");
    if (pools && pools->t != PJ_NULL) {
        if (pools->t != PJ_ARR) {
            fail(why, cap, "pools is not a list", NULL, NULL);
            goto bad;
        }
        if (pools->n && !(out->p = calloc(pools->n, sizeof *out->p))) {
            fail(why, cap, "out of memory", NULL, NULL);
            goto bad;
        }
        for (size_t k = 0; k < pools->n; k++) {
            out->n = k + 1;
            if (pools->items[k]->t == PJ_NULL) {
                snprintf(why, cap, "pools[%zu] is null", k);
                goto bad;
            }
            if (decode_pool(pools->items[k], &out->p[k], why, cap) != 0) goto bad;
        }
    }
    pj_free(doc);
    if (reg_validate(out, why, cap) != 0) {
        reg_free(out);
        return -1;
    }
    return 0;
bad:
    pj_free(doc);
    reg_free(out);
    return -1;
}

char *reg_encode(const pool_reg *r, size_t *len, char *why, size_t cap)
{
    pj_buf b;
    if (reg_validate(r, why, cap) != 0) return NULL;
    pb_init(&b);
    pb_s(&b, "{\"version\":1,\"pools\":[");
    for (size_t i = 0; i < r->n; i++) {
        const pool_def *p = &r->p[i];
        pb_sep(&b);
        pb_c(&b, '{');
        pb_kstr(&b, "id", p->id);
        pb_kstr(&b, "name", p->name);
        pb_kint(&b, "created", p->created);
        pb_kstr(&b, "state", pool_state_name(p->state));
        if (p->has_deleted_at) pb_kint(&b, "deleted_at", p->deleted_at);
        else pb_knull(&b, "deleted_at");
        pb_key(&b, "settings");
        pb_c(&b, '{');
        pb_kint(&b, "group_depth", p->group_depth);
        pb_kint(&b, "reserve_bytes", p->reserve_bytes);
        pb_c(&b, '}');
        pb_kint(&b, "next_seq", p->next_seq);
        pb_key(&b, "members");
        pb_c(&b, '[');
        for (size_t j = 0; j < p->nm; j++) {
            pb_sep(&b);
            pb_c(&b, '{');
            pb_kint(&b, "seq", p->m[j].seq);
            pb_kstr(&b, "dir_id", p->m[j].dir_id);
            pb_kstr(&b, "state", "active");
            pb_kstr(&b, "trash_id", p->m[j].trash_id);
            pb_c(&b, '}');
        }
        pb_s(&b, "]}");
    }
    pb_s(&b, "]}");
    size_t n;
    char *compact = pb_take(&b, &n);
    if (!compact) {
        snprintf(why, cap, "out of memory");
        return NULL;
    }
    char *pretty = pj_indent(compact, n, len);
    free(compact);
    if (!pretty) {
        snprintf(why, cap, "out of memory");
        return NULL;
    }
    char *withnl = realloc(pretty, *len + 2);
    if (!withnl) {
        free(pretty);
        snprintf(why, cap, "out of memory");
        return NULL;
    }
    withnl[(*len)++] = '\n';
    withnl[*len] = '\0';
    return withnl;
}

/* ---------------- lookups ---------------- */

pool_def *reg_find(const pool_reg *r, const char *id)
{
    for (size_t i = 0; r && i < r->n; i++)
        if (!strcmp(r->p[i].id, id)) return &r->p[i];
    return NULL;
}

pool_def *reg_by_member(const pool_reg *r, const char *dir_id, const pool_member **m)
{
    for (size_t i = 0; r && i < r->n; i++) {
        const pool_member *pm = pool_member_by_dir(&r->p[i], dir_id);
        if (pm) {
            if (m) *m = pm;
            return &r->p[i];
        }
    }
    return NULL;
}

pool_def *reg_live_by_name(const pool_reg *r, const char *name)
{
    for (size_t i = 0; r && i < r->n; i++)
        if (r->p[i].state == PS_LIVE && !strcmp(r->p[i].name, name)) return &r->p[i];
    return NULL;
}

int reg_remove(pool_reg *r, const char *id)
{
    for (size_t i = 0; i < r->n; i++) {
        if (strcmp(r->p[i].id, id) != 0) continue;
        pool_def_free(&r->p[i]);
        memmove(&r->p[i], &r->p[i + 1], (r->n - i - 1) * sizeof *r->p);
        r->n--;
        return 1;
    }
    return 0;
}

int reg_add(pool_reg *r, pool_def *p)
{
    pool_def *np = realloc(r->p, (r->n + 1) * sizeof *np);
    if (!np) return -1;
    r->p = np;
    r->p[r->n++] = *p;
    memset(p, 0, sizeof *p);
    return 0;
}

const pool_member *pool_member_by_dir(const pool_def *p, const char *dir_id)
{
    for (size_t i = 0; i < p->nm; i++)
        if (!strcmp(p->m[i].dir_id, dir_id)) return &p->m[i];
    return NULL;
}

const pool_member *pool_member_by_seq(const pool_def *p, int seq)
{
    for (size_t i = 0; i < p->nm; i++)
        if (p->m[i].seq == seq) return &p->m[i];
    return NULL;
}

size_t pool_active(const pool_def *p, size_t *idx, size_t cap)
{
    size_t n = 0;
    for (size_t i = 0; i < p->nm && n < cap; i++)
        if (!p->m[i].trash_id[0]) idx[n++] = i;
    for (size_t i = 1; i < n; i++) {
        size_t v = idx[i], k = i;
        while (k > 0 && p->m[idx[k - 1]].seq > p->m[v].seq) {
            idx[k] = idx[k - 1];
            k--;
        }
        idx[k] = v;
    }
    return n;
}

size_t pool_binned_count(const pool_def *p)
{
    size_t n = 0;
    for (size_t i = 0; i < p->nm; i++)
        if (p->m[i].trash_id[0]) n++;
    return n;
}

/* ---------------- names ---------------- */

int pool_member_dir_name(const char *pool_id, long long seq, const char *name, char *out, size_t cap)
{
    if (!pool_valid_id(pool_id) || seq < 1 || seq > POOL_MAX_SEQ || pool_name_problem(name)) return -1;
    int n = snprintf(out, cap, POOL_RESERVED_PREFIX "%s/%lld/%s", pool_id, seq, name);
    if (n < 0 || (size_t)n >= cap || n > 255) return -1;
    return 0;
}

int pool_parse_member_dir_name(const char *dir_name, char pool_id[POOL_ID_LEN + 1], long long *seq, const char **pool_name)
{
    if (!pool_reserved_name(dir_name)) return -1;
    const char *p = dir_name + sizeof POOL_RESERVED_PREFIX - 1;
    const char *s1 = strchr(p, '/');
    if (!s1 || s1 - p != POOL_ID_LEN) return -1;
    memcpy(pool_id, p, POOL_ID_LEN);
    pool_id[POOL_ID_LEN] = '\0';
    if (!pool_valid_id(pool_id)) return -1;
    const char *q = s1 + 1, *s2 = strchr(q, '/');
    if (!s2 || s2 == q || s2 - q > 10 || *q == '0') return -1;
    long long v = 0;
    for (const char *c = q; c < s2; c++) {
        if (*c < '0' || *c > '9') return -1;
        v = v * 10 + (*c - '0');
    }
    if (v < 1 || v > POOL_MAX_SEQ) return -1;
    if (pool_name_problem(s2 + 1)) return -1;
    *seq = v;
    *pool_name = s2 + 1;
    return 0;
}

void pool_fallback_name(const char *name, const char *id, char *out, size_t cap)
{
    snprintf(out, cap, "%s~%.8s", name, id);
}

static int name_taken(char *const *plain, size_t n, const char *name)
{
    for (size_t i = 0; i < n; i++)
        if (!pool_reserved_name(plain[i]) && !strcmp(plain[i], name)) return 1;
    return 0;
}

int reg_served_name(const pool_reg *r, const pool_def *p, char *const *plain, size_t nplain, char *out, size_t cap,
                    int *fallback)
{
    char fb[POOL_MAX_NAME + 16];
    if (fallback) *fallback = 0;
    if (p->state != PS_LIVE) return 0;
    /* A pool before p in the registry with the same name keeps it (Validate forbids that anyway). */
    int own_taken = name_taken(plain, nplain, p->name);
    for (size_t i = 0; !own_taken && i < r->n && strcmp(r->p[i].id, p->id) != 0; i++)
        if (r->p[i].state == PS_LIVE && !strcmp(r->p[i].name, p->name)) own_taken = 1;
    if (!own_taken) {
        snprintf(out, cap, "%s", p->name);
        return 1;
    }
    pool_fallback_name(p->name, p->id, fb, sizeof fb);
    if (name_taken(plain, nplain, fb)) return 0;
    for (size_t i = 0; i < r->n; i++) {
        const pool_def *q = &r->p[i];
        if (!strcmp(q->id, p->id) || q->state != PS_LIVE) continue;
        if (!strcmp(q->name, fb) && !name_taken(plain, nplain, q->name)) return 0; /* a clash-free pool holds it */
    }
    snprintf(out, cap, "%s", fb);
    if (fallback) *fallback = 1;
    return 1;
}
