/* pool_bin.c - the bin of shared directories (linux/pool/bingroups.go, the bin parts of
 * linux/pool/lifecycle.go and linux/server/pool_bin.go, plan §3.7 "Bin").
 *
 * Bin items stay per member directory in the core. The admin never sees a member:
 *   - an item of a member of a live shared directory is shown as an item of the shared directory
 *     (`dir` is its id, `dir_name` its served name, `mode` "shared", `member` the seq);
 *   - the items one journal entry created (a folder delete makes one per member holding part of
 *     the folder) are one row, restored or purged together. The link is kept in
 *     <service-dir>/pool-bin.json (same format as Go, version 1), because the journal keeps
 *     finished entries only for a while. The file is advisory: one that cannot be used is left
 *     untouched (never overwritten) and the items are then listed one by one;
 *   - the member directories of a deleted shared directory are one row for the shared directory;
 *     restoring it is the pool restore, purging it the permanent delete;
 *   - before a restore the conflict check runs across all members (409 conflict instead of a path
 *     that becomes live on two members).
 * Unlike okdiskd, while the registry or journal cannot be used (or a lost registry is not rebuilt
 * yet) every restore, purge and empty is refused (500 pool_registry_unavailable): which items
 * belong to a shared directory cannot be told then. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_api.h"
#include "pool_int.h"

#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* ---------------- pool-bin.json ---------------- */

typedef struct bin_item {
    char dir[POOL_ID_LEN + 1], trash[POOL_ID_LEN + 1];
} bin_item;

typedef struct bin_group {
    char id[POOL_ID_LEN + 1], pool[POOL_ID_LEN + 1];
    char *kind, *path; /* path "" when absent */
    long long created;
    size_t n;
    bin_item *it;
} bin_group;

typedef struct bin_groups {
    size_t n;
    bin_group *g;
} bin_groups;

static struct {
    pthread_mutex_t mu;
    int loaded;
    char err[700];
    char path[POOL_PATHBUF];
    bin_groups gs;
} B = { .mu = PTHREAD_MUTEX_INITIALIZER };

static void group_free(bin_group *g)
{
    free(g->kind);
    free(g->path);
    free(g->it);
    memset(g, 0, sizeof *g);
}

static void groups_free(bin_groups *gs)
{
    for (size_t i = 0; i < gs->n; i++) group_free(&gs->g[i]);
    free(gs->g);
    memset(gs, 0, sizeof *gs);
}

static int group_clone(const bin_group *s, bin_group *d)
{
    *d = *s;
    d->kind = strdup(s->kind ? s->kind : "");
    d->path = strdup(s->path ? s->path : "");
    d->it = s->n ? malloc(s->n * sizeof *d->it) : NULL;
    if (!d->kind || !d->path || (s->n && !d->it)) {
        group_free(d);
        return -1;
    }
    if (s->n) memcpy(d->it, s->it, s->n * sizeof *d->it);
    return 0;
}

static int groups_clone(const bin_groups *s, bin_groups *d)
{
    memset(d, 0, sizeof *d);
    if (!s->n) return 0;
    if (!(d->g = calloc(s->n, sizeof *d->g))) return -1;
    for (size_t i = 0; i < s->n; i++) {
        if (group_clone(&s->g[i], &d->g[i]) != 0) {
            d->n = i;
            groups_free(d);
            return -1;
        }
    }
    d->n = s->n;
    return 0;
}

static int valid_token(const char *s)
{
    size_t n = strlen(s);
    if (!n || n > 64) return 0;
    for (size_t i = 0; i < n; i++)
        if (!((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= '0' && s[i] <= '9') || s[i] == '_')) return 0;
    return 1;
}

static const char *const top_keys[] = { "version", "groups", NULL };
static const char *const group_keys[] = { "id", "pool", "kind", "path", "created", "items", NULL };
static const char *const item_keys[] = { "dir_id", "trash_id", NULL };

static int decode_group(const pj_val *v, bin_group *g, size_t idx, char *why, size_t cap)
{
    const char *id, *pool, *kind, *path;
    long long created;
    char w[200];
    memset(g, 0, sizeof *g);
    if (v->t == PJ_NULL) return snprintf(why, cap, "groups[%zu]: group is null", idx), -1;
    if (v->t != PJ_OBJ) return snprintf(why, cap, "groups[%zu] is not an object", idx), -1;
    if (pj_only_keys(v, group_keys, w, sizeof w) != 0) return snprintf(why, cap, "groups[%zu]: %s", idx, w), -1;
    if (pj_dec_str(pj_get(v, "id"), &id) != 0 || pj_dec_str(pj_get(v, "pool"), &pool) != 0 || pj_dec_str(pj_get(v, "kind"), &kind) != 0 ||
        pj_dec_str(pj_get(v, "path"), &path) != 0 || pj_dec_int(pj_get(v, "created"), &created) != 0)
        return snprintf(why, cap, "groups[%zu]: a field has the wrong type", idx), -1;
    if (!pool_valid_id(id) || !pool_valid_id(pool)) return snprintf(why, cap, "groups[%zu]: group %.40s: malformed id or pool", idx, id), -1;
    if (!valid_token(kind)) return snprintf(why, cap, "groups[%zu]: group %s: invalid kind", idx, id), -1;
    if (*path && !pool_valid_path(path)) return snprintf(why, cap, "groups[%zu]: group %s: invalid path", idx, id), -1;
    if (created < 0) return snprintf(why, cap, "groups[%zu]: group %s: negative time", idx, id), -1;
    pool_cpy(g->id, sizeof g->id, id);
    pool_cpy(g->pool, sizeof g->pool, pool);
    g->kind = strdup(kind);
    g->path = strdup(path);
    g->created = created;
    if (!g->kind || !g->path) return snprintf(why, cap, "out of memory"), -1;
    const pj_val *items = pj_get(v, "items");
    if (items && items->t != PJ_NULL) {
        if (items->t != PJ_ARR) return snprintf(why, cap, "groups[%zu]: items is not a list", idx), -1;
        if (items->n && !(g->it = calloc(items->n, sizeof *g->it))) return snprintf(why, cap, "out of memory"), -1;
        for (size_t k = 0; k < items->n; k++) {
            const pj_val *it = items->items[k];
            const char *d = "", *t = "";
            if (it->t != PJ_OBJ || pj_only_keys(it, item_keys, w, sizeof w) != 0 || pj_dec_str(pj_get(it, "dir_id"), &d) != 0 ||
                pj_dec_str(pj_get(it, "trash_id"), &t) != 0 || !pool_valid_id(d) || !pool_valid_id(t))
                return snprintf(why, cap, "groups[%zu]: group %s: malformed item", idx, id), -1;
            pool_cpy(g->it[g->n].dir, sizeof g->it[0].dir, d);
            pool_cpy(g->it[g->n].trash, sizeof g->it[0].trash, t);
            g->n++;
        }
    }
    return 0;
}

int bin_decode(const char *data, size_t len, bin_groups *out, char *why, size_t cap)
{
    char perr_s[160];
    long long version;
    size_t i = 0;
    memset(out, 0, sizeof *out);
    while (i < len && (data[i] == ' ' || data[i] == '\t' || data[i] == '\n' || data[i] == '\r')) i++;
    if (i == len || data[i] != '{') return snprintf(why, cap, "not a JSON object"), -1;
    pj_val *doc = pj_parse(data, len, perr_s, sizeof perr_s);
    if (!doc) return snprintf(why, cap, "%s", perr_s), -1;
    if (pj_only_keys(doc, top_keys, why, cap) != 0) goto bad;
    if (pj_dec_int(pj_get(doc, "version"), &version) != 0) {
        snprintf(why, cap, "version has the wrong type");
        goto bad;
    }
    if (version != 1) {
        snprintf(why, cap, "unsupported version %lld (this build reads version 1)", version);
        goto bad;
    }
    const pj_val *gs = pj_get(doc, "groups");
    if (gs && gs->t != PJ_NULL) {
        if (gs->t != PJ_ARR) {
            snprintf(why, cap, "groups is not a list");
            goto bad;
        }
        if (gs->n && !(out->g = calloc(gs->n, sizeof *out->g))) {
            snprintf(why, cap, "out of memory");
            goto bad;
        }
        for (size_t k = 0; k < gs->n; k++) {
            out->n = k + 1;
            if (decode_group(gs->items[k], &out->g[k], k, why, cap) != 0) goto bad;
            for (size_t m = 0; m < k; m++)
                if (!strcmp(out->g[m].id, out->g[k].id)) {
                    snprintf(why, cap, "groups[%zu]: duplicate id %s", k, out->g[k].id);
                    goto bad;
                }
        }
    }
    pj_free(doc);
    return 0;
bad:
    pj_free(doc);
    groups_free(out);
    return -1;
}

/* json.MarshalIndent(binGroupsFile, "", "  ") + "\n" */
char *bin_encode(const bin_groups *gs, size_t *len)
{
    pj_buf b;
    pb_init(&b);
    pb_s(&b, "{\"version\":1,\"groups\":[");
    for (size_t i = 0; i < gs->n; i++) {
        const bin_group *g = &gs->g[i];
        pb_sep(&b);
        pb_c(&b, '{');
        pb_kstr(&b, "id", g->id);
        pb_kstr(&b, "pool", g->pool);
        pb_kstr(&b, "kind", g->kind);
        if (g->path && *g->path) pb_kstr(&b, "path", g->path);
        pb_kint(&b, "created", g->created);
        pb_key(&b, "items");
        if (!g->n) {
            pb_s(&b, "null");
        } else {
            pb_c(&b, '[');
            for (size_t k = 0; k < g->n; k++) {
                pb_sep(&b);
                pb_c(&b, '{');
                pb_kstr(&b, "dir_id", g->it[k].dir);
                pb_kstr(&b, "trash_id", g->it[k].trash);
                pb_c(&b, '}');
            }
            pb_c(&b, ']');
        }
        pb_c(&b, '}');
    }
    pb_s(&b, "]}");
    size_t n;
    char *compact = pb_take(&b, &n);
    if (!compact) return NULL;
    char *pretty = pj_indent(compact, n, len);
    free(compact);
    if (!pretty) return NULL;
    char *out = realloc(pretty, *len + 2);
    if (!out) {
        free(pretty);
        return NULL;
    }
    out[(*len)++] = '\n';
    out[*len] = '\0';
    return out;
}

void bin_load(void)
{
    char *data = NULL, why[500];
    size_t len;
    pthread_mutex_lock(&B.mu);
    groups_free(&B.gs);
    B.loaded = 0;
    B.err[0] = '\0';
    if ((size_t)snprintf(B.path, sizeof B.path, "%.4000s/pool-bin.json", S.service) >= sizeof B.path) B.path[0] = '\0';
    if (pool_read_file(B.path, 64u << 20, &data, &len) != 0) {
        if (errno == ENOENT) B.loaded = 1;
        else snprintf(B.err, sizeof B.err, "read pool bin groups: %.400s: %.150s", B.path, strerror(errno));
    } else if (bin_decode(data, len, &B.gs, why, sizeof why) != 0) {
        snprintf(B.err, sizeof B.err, "pool bin groups file is corrupt: %.300s: %.300s", B.path, why);
    } else {
        B.loaded = 1;
    }
    free(data);
    int loaded = B.loaded;
    char err[sizeof B.err];
    pool_cpy(err, sizeof err, B.err);
    pthread_mutex_unlock(&B.mu);
    if (!loaded)
        pool_log("ERROR", "%s. The file was left untouched; the bin lists the items of one operation on a shared directory one by one "
                          "until it is repaired or removed by hand",
                 err);
}

int bin_usable(void)
{
    pthread_mutex_lock(&B.mu);
    int l = B.loaded;
    pthread_mutex_unlock(&B.mu);
    return l;
}

/* Saves next (B.mu held). On success (or when the file was replaced but its directory fsync
 * failed: memory follows the file) B.gs takes next. */
static int save_locked(bin_groups *next)
{
    size_t len;
    int replaced = 0;
    char *data = bin_encode(next, &len);
    if (!data) {
        groups_free(next);
        pool_log("WARNING", "the bin groups could not be written: out of memory");
        return -1;
    }
    int rc = pool_atomic_write(B.path, data, len, &replaced);
    free(data);
    if (rc != 0 && !replaced) {
        pool_log("WARNING", "the bin groups could not be written: %s", strerror(errno));
        groups_free(next);
        return -1;
    }
    groups_free(&B.gs);
    B.gs = *next;
    memset(next, 0, sizeof *next);
    if (rc != 0) pool_log("WARNING", "the bin groups file was replaced but its directory could not be synced: %s", strerror(errno));
    return rc;
}

static int groupable(const pool_op *o)
{
    int n = 0;
    for (size_t i = 0; i < o->ns; i++)
        if (!strcmp(o->s[i].action, ACT_FOLDER_DELETE) || !strcmp(o->s[i].action, ACT_RMDIR) || !strcmp(o->s[i].action, ACT_FILE_DELETE)) n++;
    return n > 1;
}

void bin_record(const pool_op *o)
{
    if (!o || !groupable(o)) return;
    size_t want = 0;
    for (size_t i = 0; i < o->ns; i++)
        if (o->s[i].done && o->s[i].trash_id[0] && !action_dir_level(o->s[i].action)) want++;
    if (!want) return;
    pthread_mutex_lock(&B.mu);
    if (!B.loaded) {
        pthread_mutex_unlock(&B.mu);
        return;
    }
    bin_groups next;
    if (groups_clone(&B.gs, &next) != 0) {
        pthread_mutex_unlock(&B.mu);
        return;
    }
    bin_group *g = NULL;
    for (size_t i = 0; i < next.n; i++)
        if (!strcmp(next.g[i].id, o->id)) g = &next.g[i];
    int changed = 0;
    if (!g) {
        bin_group *ng = realloc(next.g, (next.n + 1) * sizeof *ng);
        if (!ng) goto oom;
        next.g = ng;
        g = &next.g[next.n++];
        memset(g, 0, sizeof *g);
        pool_cpy(g->id, sizeof g->id, o->id);
        pool_cpy(g->pool, sizeof g->pool, o->pool);
        const char *path = args_get(&o->args, "path");
        g->kind = strdup(o->kind ? o->kind : "");
        g->path = strdup(path && pool_valid_path(path) ? path : "");
        g->created = o->created;
        if (!g->kind || !g->path) goto oom;
    }
    for (size_t i = 0; i < o->ns; i++) {
        const pool_step *s = &o->s[i];
        if (!s->done || !s->trash_id[0] || action_dir_level(s->action)) continue;
        int known = 0;
        for (size_t k = 0; k < g->n; k++)
            if (!strcmp(g->it[k].trash, s->trash_id)) known = 1;
        if (known) continue;
        bin_item *ni = realloc(g->it, (g->n + 1) * sizeof *ni);
        if (!ni) goto oom;
        g->it = ni;
        pool_cpy(g->it[g->n].dir, sizeof g->it[0].dir, s->dir_id);
        pool_cpy(g->it[g->n].trash, sizeof g->it[0].trash, s->trash_id);
        g->n++;
        changed = 1;
    }
    if (changed) save_locked(&next);
    groups_free(&next);
    pthread_mutex_unlock(&B.mu);
    return;
oom:
    groups_free(&next);
    pthread_mutex_unlock(&B.mu);
    pool_log("WARNING", "the bin group of journal entry %s could not be recorded: out of memory", o->id);
}

void bin_sync(void)
{
    perr e = { 0 };
    if (sys_ok(&e) != 0) {
        perr_clear(&e);
        return;
    }
    if (!bin_usable()) return;
    pool_jr all;
    if (sys_jr_all(&all) != 0) return;
    for (size_t i = 0; i < all.n; i++) bin_record(&all.ops[i]);
    jr_free(&all);
}

/* Drops the items listed in gone (trash ids), or (gone_dir) every item of that member directory;
 * drop_pool drops every group of that pool, drop_all every group. Groups left without items go.
 * Writes only when something changed. */
static void bin_rewrite_dir(const char *const *gone, size_t ngone, const char *gone_dir, const char *drop_pool, int drop_all)
{
    pthread_mutex_lock(&B.mu);
    if (!B.loaded) {
        pthread_mutex_unlock(&B.mu);
        return;
    }
    bin_groups next;
    if (groups_clone(&B.gs, &next) != 0) {
        pthread_mutex_unlock(&B.mu);
        return;
    }
    int changed = 0;
    size_t w = 0;
    for (size_t i = 0; i < next.n; i++) {
        bin_group *g = &next.g[i];
        if (drop_all || (drop_pool && !strcmp(g->pool, drop_pool))) {
            group_free(g);
            changed = 1;
            continue;
        }
        size_t k2 = 0;
        for (size_t k = 0; k < g->n; k++) {
            int drop = 0;
            for (size_t m = 0; m < ngone && !drop; m++)
                if (!strcmp(gone[m], g->it[k].trash)) drop = 1;
            if (gone_dir && !strcmp(gone_dir, g->it[k].dir)) drop = 1;
            if (drop) changed = 1;
            else g->it[k2++] = g->it[k];
        }
        g->n = k2;
        if (!g->n) {
            group_free(g);
            changed = 1;
            continue;
        }
        next.g[w++] = *g;
    }
    next.n = w;
    if (changed) save_locked(&next);
    groups_free(&next);
    pthread_mutex_unlock(&B.mu);
}

static void bin_rewrite(const char *const *gone, size_t ngone, const char *drop_pool, int drop_all)
{
    bin_rewrite_dir(gone, ngone, NULL, drop_pool, drop_all);
}

void bin_remove_dir(const char *dir_id) { bin_rewrite_dir(NULL, 0, dir_id, NULL, 0); }

void bin_remove_items(const char *const *trash_ids, size_t n)
{
    if (n) bin_rewrite(trash_ids, n, NULL, 0);
}

void bin_remove_pool(const char *pool_id) { bin_rewrite(NULL, 0, pool_id, 0); }

/* A copy of the group with this id, or (by_trash) the group that holds this bin item. */
static int bin_find(const char *id, int by_trash, bin_group *out)
{
    int rc = -1;
    pthread_mutex_lock(&B.mu);
    for (size_t i = 0; B.loaded && rc && i < B.gs.n; i++) {
        const bin_group *g = &B.gs.g[i];
        int hit = !by_trash && !strcmp(g->id, id);
        for (size_t k = 0; by_trash && !hit && k < g->n; k++)
            if (!strcmp(g->it[k].trash, id)) hit = 1;
        if (hit) rc = group_clone(g, out);
    }
    pthread_mutex_unlock(&B.mu);
    return rc;
}

/* ---------------- helpers ---------------- */

/* Object obj re-encoded with sorted keys (Go's map encoding), with members replaced or added:
 * keys[i] -> raw JSON vals[i] (NULL drops the key). */
void pb_obj_with(pj_buf *b, const pj_val *obj, const char *const *keys, const char *const *vals, size_t n)
{
    size_t total = (obj && obj->t == PJ_OBJ ? obj->n : 0) + n, m = 0;
    const char **ks = calloc(total + 1, sizeof *ks);
    const char **vs = calloc(total + 1, sizeof *vs);
    const pj_val **ov = calloc(total + 1, sizeof *ov);
    if (!ks || !vs || !ov) {
        b->oom = 1;
        free(ks), free(vs), free(ov);
        return;
    }
    for (size_t i = 0; obj && obj->t == PJ_OBJ && i < obj->n; i++) {
        int over = 0, dup = 0;
        for (size_t k = 0; k < n; k++)
            if (!strcmp(keys[k], obj->keys[i])) over = 1;
        for (size_t k = 0; k < m; k++)
            if (!strcmp(ks[k], obj->keys[i])) dup = 1, ov[k] = obj->items[i]; /* the last one wins */
        if (over || dup) continue;
        ks[m] = obj->keys[i];
        ov[m++] = obj->items[i];
    }
    for (size_t k = 0; k < n; k++) {
        if (!vals[k]) continue;
        ks[m] = keys[k];
        vs[m++] = vals[k];
    }
    /* insertion sort by key */
    for (size_t i = 1; i < m; i++) {
        for (size_t j = i; j > 0 && strcmp(ks[j - 1], ks[j]) > 0; j--) {
            const char *tk = ks[j];
            ks[j] = ks[j - 1], ks[j - 1] = tk;
            const char *tv = vs[j];
            vs[j] = vs[j - 1], vs[j - 1] = tv;
            const pj_val *to = ov[j];
            ov[j] = ov[j - 1], ov[j - 1] = to;
        }
    }
    pb_c(b, '{');
    for (size_t i = 0; i < m; i++) {
        pb_key(b, ks[i]);
        if (vs[i]) pb_s(b, vs[i]);
        else pb_val(b, ov[i]);
    }
    pb_c(b, '}');
    free(ks), free(vs), free(ov);
}

static char *json_str(const char *s)
{
    pj_buf b;
    pb_init(&b);
    pb_str(&b, s);
    return pb_take(&b, NULL);
}

static char *json_int(long long v)
{
    char *s = malloc(24);
    if (s) snprintf(s, 24, "%lld", v);
    return s;
}

/* The registry when it can be used, else -1 and *reg empty (the bin then cannot tell pool items
 * apart). */
static int usable_registry(pool_reg *reg)
{
    perr e = { 0 };
    memset(reg, 0, sizeof *reg);
    if (sys_ok(&e) != 0) {
        perr_clear(&e);
        return -1;
    }
    return sys_reg_snapshot(reg);
}

/* id -> served name of every served pool (`status` once). */
typedef struct served_map {
    size_t n;
    char (*id)[POOL_ID_LEN + 1];
    char **name;
} served_map;

static void served_free(served_map *m)
{
    for (size_t i = 0; i < m->n; i++) free(m->name[i]);
    free(m->id);
    free(m->name);
    memset(m, 0, sizeof *m);
}

static void served_load(const pool_reg *reg, served_map *m)
{
    memset(m, 0, sizeof *m);
    pcatalog c;
    perr e = { 0 };
    if (catalog_load(&c, &e) != 0) {
        perr_clear(&e);
        return;
    }
    char **plain = NULL;
    size_t nplain = 0;
    if (catalog_plain_names(&c, &plain, &nplain) == 0 && reg->n) {
        m->id = calloc(reg->n, sizeof *m->id);
        m->name = calloc(reg->n, sizeof *m->name);
        for (size_t i = 0; m->id && m->name && i < reg->n; i++) {
            char nm[POOL_MAX_NAME + 16];
            if (reg->p[i].state != PS_LIVE || !reg_served_name(reg, &reg->p[i], plain, nplain, nm, sizeof nm, NULL)) continue;
            pool_cpy(m->id[m->n], sizeof m->id[0], reg->p[i].id);
            if ((m->name[m->n] = strdup(nm))) m->n++;
        }
    }
    free_names(plain, nplain);
    catalog_free(&c);
}

static const char *served_of(const served_map *m, const pool_def *p)
{
    for (size_t i = 0; i < m->n; i++)
        if (!strcmp(m->id[i], p->id)) return m->name[i];
    return p->name;
}

/* ---------------- GET /admin/bin ---------------- */

typedef struct grow {
    char id[POOL_ID_LEN + 1];
    const pool_def *p;
    const pj_val *path;
    char kind[16];
    const char *operation;
    long long deleted_at, files, size;
    int latest_unknown, items, pending;
    pj_buf trash, members; /* JSON arrays (content only) */
    int seqs[512];
    size_t nseq;
} grow;

typedef struct psum {
    long long files, size;
    int unknown, any;
} psum;

static long long sat_add(long long a, long long b)
{
    if (b > 0 && a > 0x7fffffffffffffffLL - b) return 0x7fffffffffffffffLL;
    return a + b;
}

static int cmp_int(const void *a, const void *b) { return *(const int *)a - *(const int *)b; }

char *pool_bin_rows(const char *trash_list, size_t len)
{
    char err[160];
    pj_val *doc = pj_parse(trash_list, len, err, sizeof err);
    const pj_val *items = doc ? pj_get(doc, "items") : NULL;
    if (!items || items->t != PJ_ARR) {
        pj_free(doc);
        return NULL;
    }
    pj_buf b;
    pb_init(&b);
    pb_s(&b, "{\"items\":[");
    pool_reg reg;
    static const char *const flag_k[] = { "pool_member_unregistered" };
    static const char *const flag_v[] = { "true" };
    if (usable_registry(&reg) != 0) {
        /* what member items belong to is unknown: they are not shown, plain items are */
        for (size_t i = 0; i < items->n; i++) {
            if (pool_reserved_name(pj_gets(items->items[i], "dir_name", ""))) continue;
            pb_sep(&b);
            pb_val(&b, items->items[i]);
        }
        goto done;
    }
    if (!reg.n) {
        for (size_t i = 0; i < items->n; i++) {
            pb_sep(&b);
            if (pool_reserved_name(pj_gets(items->items[i], "dir_name", ""))) pb_obj_with(&b, items->items[i], flag_k, flag_v, 1);
            else pb_val(&b, items->items[i]);
        }
        reg_free(&reg);
        goto done;
    }
    served_map served;
    served_load(&reg, &served);
    psum *sums = calloc(reg.n, sizeof *sums);
    grow *rows = NULL; /* one per bin group seen (grows as needed) */
    size_t rows_cap = 0;
    /* the output in order: an item (index >= 0) or a group row (-(g+1)) */
    long *order = calloc(items->n + 1, sizeof *order);
    size_t nrows = 0, norder = 0;
    if (!sums || !order) {
        b.oom = 1;
        goto out;
    }
    for (size_t i = 0; i < items->n; i++) {
        const pj_val *it = items->items[i];
        const char *id = pj_gets(it, "id", ""), *dir = pj_gets(it, "dir", ""), *kind = pj_gets(it, "kind", "");
        const pool_member *m = NULL;
        const pool_def *p = reg_by_member(&reg, dir, &m);
        if (!p) {
            order[norder++] = (long)i;
            continue;
        }
        if (!strcmp(kind, "dir")) {
            if (p->state == PS_DELETED) {
                psum *s = &sums[p - reg.p];
                s->files += pj_geti(it, "files", 0);
                s->size += pj_geti(it, "size", 0);
                s->unknown |= pj_getb(it, "latest_unknown");
            }
            continue; /* the shared directory has one row of its own */
        }
        if (p->state != PS_LIVE || m->trash_id[0]) continue; /* comes back with the shared directory */
        bin_group g;
        int have = bin_find(id, 1, &g) == 0;
        if (have && strcmp(g.pool, p->id) != 0) {
            group_free(&g);
            have = 0;
        }
        if (!have) {
            order[norder++] = (long)i;
            continue;
        }
        size_t r;
        for (r = 0; r < nrows && strcmp(rows[r].id, g.id); r++) {
        }
        if (r == nrows) {
            if (nrows == rows_cap) {
                size_t nc = rows_cap ? rows_cap * 2 : 8;
                grow *nr = realloc(rows, nc * sizeof *nr);
                if (!nr) {
                    group_free(&g);
                    b.oom = 1;
                    goto out;
                }
                memset(nr + rows_cap, 0, (nc - rows_cap) * sizeof *nr);
                rows = nr, rows_cap = nc;
            }
            grow *row = &rows[nrows++];
            pool_cpy(row->id, sizeof row->id, g.id);
            row->p = p;
            row->path = pj_get(it, "path");
            pool_cpy(row->kind, sizeof row->kind, kind);
            pb_init(&row->trash);
            pb_init(&row->members);
            pool_op op;
            if (sys_jr_get(g.id, &op) == 0) {
                row->pending = (int)op_pending(&op);
                op_free(&op);
            }
            row->operation = NULL;
            order[norder++] = -(long)(r + 1);
            /* the kind string outlives g: keep it in the row */
            pool_cpy(row->kind, sizeof row->kind, kind);
        }
        grow *row = &rows[r];
        if (!row->operation) row->operation = strdup(g.kind);
        row->items++;
        pb_sep(&row->trash);
        pb_str(&row->trash, id);
        if (row->nseq < sizeof row->seqs / sizeof row->seqs[0]) row->seqs[row->nseq++] = m->seq;
        row->files = sat_add(row->files, pj_geti(it, "files", 0));
        row->size = sat_add(row->size, pj_geti(it, "size", 0));
        long long at = pj_geti(it, "deleted_at", 0);
        if (at > row->deleted_at) row->deleted_at = at;
        if (pj_getb(it, "latest_unknown")) row->latest_unknown = 1;
        group_free(&g);
    }
    for (size_t k = 0; k < norder; k++) {
        if (order[k] >= 0) {
            const pj_val *it = items->items[order[k]];
            const pool_member *m = NULL;
            const pool_def *p = reg_by_member(&reg, pj_gets(it, "dir", ""), &m);
            pb_sep(&b);
            if (!p) {
                if (pool_reserved_name(pj_gets(it, "dir_name", ""))) pb_obj_with(&b, it, flag_k, flag_v, 1);
                else pb_val(&b, it);
                continue;
            }
            char *jd = json_str(p->id), *jn = json_str(served_of(&served, p)), *js = json_int(m->seq);
            const char *ks[] = { "dir", "dir_name", "mode", "member" };
            const char *vs[] = { jd, jn, "\"shared\"", js };
            if (jd && jn && js) pb_obj_with(&b, it, ks, vs, 4);
            else b.oom = 1;
            free(jd), free(jn), free(js);
            continue;
        }
        grow *row = &rows[-order[k] - 1];
        qsort(row->seqs, row->nseq, sizeof row->seqs[0], cmp_int);
        for (size_t s = 0; s < row->nseq; s++) {
            pb_sep(&row->members);
            pb_int(&row->members, row->seqs[s]);
        }
        char *tr = pb_take(&row->trash, NULL), *ms = pb_take(&row->members, NULL);
        pb_sep(&b);
        pb_c(&b, '{');
        pb_kint(&b, "deleted_at", row->deleted_at);
        pb_kstr(&b, "dir", row->p->id);
        pb_kstr(&b, "dir_name", served_of(&served, row->p));
        pb_kint(&b, "files", row->files);
        pb_kbool(&b, "group", 1);
        pb_kstr(&b, "id", row->id);
        pb_kint(&b, "items", row->items);
        pb_kstr(&b, "kind", row->kind);
        pb_kbool(&b, "latest_unknown", row->latest_unknown);
        pb_key(&b, "members");
        pb_c(&b, '[');
        pb_s(&b, ms ? ms : "");
        pb_c(&b, ']');
        pb_kstr(&b, "mode", "shared");
        pb_kstr(&b, "operation", row->operation ? row->operation : "");
        pb_key(&b, "path");
        if (row->path) pb_val(&b, row->path);
        else pb_s(&b, "null");
        pb_kint(&b, "pending_members", row->pending);
        pb_kint(&b, "size", row->size);
        pb_key(&b, "trash_ids");
        pb_c(&b, '[');
        pb_s(&b, tr ? tr : "");
        pb_c(&b, ']');
        pb_c(&b, '}');
        if (!tr || !ms) b.oom = 1;
        free(tr), free(ms);
    }
    /* one row per deleted shared directory, the latest delete first */
    {
        size_t *del = calloc(reg.n + 1, sizeof *del), nd = 0;
        for (size_t i = 0; del && i < reg.n; i++)
            if (reg.p[i].state == PS_DELETED) del[nd++] = i;
        for (size_t i = 1; i < nd; i++) /* stable insertion sort: a before b when both have a time and a's is later */
            for (size_t j = i; j > 0; j--) {
                const pool_def *a = &reg.p[del[j - 1]], *c = &reg.p[del[j]];
                if (!(c->has_deleted_at && a->has_deleted_at && c->deleted_at > a->deleted_at)) break;
                size_t t = del[j];
                del[j] = del[j - 1], del[j - 1] = t;
            }
        for (size_t k = 0; k < nd; k++) {
            const pool_def *p = &reg.p[del[k]];
            int in_bin = 0;
            for (size_t m = 0; m < p->nm; m++)
                if (p->m[m].trash_id[0]) in_bin++;
            const psum *s = &sums[del[k]];
            pb_sep(&b);
            pb_c(&b, '{');
            if (p->has_deleted_at) pb_kint(&b, "deleted_at", p->deleted_at);
            pb_kstr(&b, "dir", p->id);
            pb_kstr(&b, "dir_name", p->name);
            pb_kint(&b, "files", s->files);
            pb_kstr(&b, "id", p->id);
            pb_kstr(&b, "kind", "dir");
            pb_kbool(&b, "latest_unknown", s->unknown);
            pb_kint(&b, "members", (long long)p->nm);
            pb_kint(&b, "members_in_bin", in_bin);
            pb_kstr(&b, "mode", "shared");
            pb_kstr(&b, "path", "");
            pb_kint(&b, "pending_members", (long long)p->nm - in_bin);
            pb_kstr(&b, "pool_state", pool_state_name(p->state));
            pb_kint(&b, "size", s->size);
            pb_c(&b, '}');
        }
        free(del);
    }
out:
    for (size_t r = 0; rows && r < nrows; r++) {
        pb_free(&rows[r].trash);
        pb_free(&rows[r].members);
        free((char *)rows[r].operation);
    }
    free(rows);
    free(order);
    free(sums);
    served_free(&served);
    reg_free(&reg);
done:
    pb_s(&b, "]}");
    pj_free(doc);
    char *s = pb_take(&b, NULL);
    return s;
}

/* ---------------- resolve ---------------- */

enum { T_PLAIN, T_POOL, T_ITEMS };

typedef struct titem {
    char trash[POOL_ID_LEN + 1], dir[POOL_ID_LEN + 1];
    char *path;
    int folder;
} titem;

typedef struct btarget {
    int kind;
    pool_def pool;
    int have_pool;
    char group[POOL_ID_LEN + 1];
    size_t n;
    titem *items;
    int row_dir;        /* plain: the row is a directory */
    char row_name[600]; /* its dir_name */
} btarget;

static void target_free(btarget *t)
{
    if (t->have_pool) pool_def_free(&t->pool);
    for (size_t i = 0; i < t->n; i++) free(t->items[i].path);
    free(t->items);
    memset(t, 0, sizeof *t);
}

static int reply_with(ok_response *res, perr *e);

/* -1 with e set while pool items cannot be told apart: the registry or journal cannot be used, or
 * a lost registry is not rebuilt yet. */
static int refuse_unknown(perr *e)
{
    if (sys_ok(e) != 0) return -1;
    if (rebuild_pending())
        return perr_set(e, PK_REGISTRY,
                        "the registry of shared directories is missing and not rebuilt yet; bin items of shared directories cannot be told apart");
    return 0;
}

/* trash-list (CLI), its items array in *items. */
static int trash_list(pcli_res *r, const pj_val **items, perr *e)
{
    const char *args[] = { "trash-list", NULL };
    if (core_do(r, e, args) != 0) return -1;
    *items = pj_get(r->doc, "items");
    if (!*items || (*items)->t != PJ_ARR) {
        perr_set(e, PK_CORE, "core trash-list did not return items");
        e->status = 500;
        snprintf(e->code, sizeof e->code, "cli_bad_output");
        return -1;
    }
    return 0;
}

static int add_item(btarget *t, const pj_val *it)
{
    titem *ni = realloc(t->items, (t->n + 1) * sizeof *ni);
    if (!ni) return -1;
    t->items = ni;
    titem *x = &t->items[t->n];
    memset(x, 0, sizeof *x);
    pool_cpy(x->trash, sizeof x->trash, pj_gets(it, "id", ""));
    pool_cpy(x->dir, sizeof x->dir, pj_gets(it, "dir", ""));
    x->folder = !strcmp(pj_gets(it, "kind", ""), "folder");
    if (!(x->path = strdup(pj_gets(it, "path", "")))) return -1;
    t->n++;
    return 0;
}

/* 0 with t set; -1 with e set (the reply). Caller holds a->data_mu. */
static int resolve_bin(const char *id, btarget *t, perr *e)
{
    memset(t, 0, sizeof *t);
    pool_reg reg;
    if (refuse_unknown(e) != 0) return -1;
    if (usable_registry(&reg) != 0) return perr_set(e, PK_REGISTRY, "the registry of shared directories cannot be used");
    if (!reg.n) {
        reg_free(&reg);
        t->kind = T_PLAIN;
        return 0;
    }
    pool_def *p = reg_find(&reg, id);
    if (p) {
        t->kind = T_POOL;
        t->have_pool = pool_def_clone(p, &t->pool) == 0;
        reg_free(&reg);
        return t->have_pool ? 0 : perr_set(e, PK_INTERNAL, "out of memory");
    }
    pcli_res r;
    const pj_val *items;
    if (trash_list(&r, &items, e) != 0) {
        pcli_free(&r);
        reg_free(&reg);
        return -1;
    }
    int rc = 0;
    bin_group g;
    int have = bin_find(id, 0, &g) == 0 || bin_find(id, 1, &g) == 0;
    if (have) {
        pool_def *gp = reg_find(&reg, g.pool);
        if (!gp || gp->state != PS_LIVE) {
            rc = perr_set(e, PK_CONFLICT, "the items belong to a shared directory that is not live; restore or delete the shared directory");
        } else {
            t->kind = T_ITEMS;
            pool_cpy(t->group, sizeof t->group, g.id);
            t->have_pool = pool_def_clone(gp, &t->pool) == 0;
            for (size_t k = 0; t->have_pool && k < g.n; k++)
                for (size_t i = 0; i < items->n; i++)
                    if (!strcmp(pj_gets(items->items[i], "id", ""), g.it[k].trash)) {
                        if (add_item(t, items->items[i]) != 0) rc = perr_set(e, PK_INTERNAL, "out of memory");
                        break;
                    }
            if (!t->have_pool) rc = perr_set(e, PK_INTERNAL, "out of memory");
            else if (!rc && !t->n) rc = perr_set(e, PK_NOT_FOUND, "bin item not found");
        }
        group_free(&g);
        goto out;
    }
    const pj_val *it = NULL;
    for (size_t i = 0; i < items->n && !it; i++)
        if (!strcmp(pj_gets(items->items[i], "id", ""), id)) it = items->items[i];
    t->kind = T_PLAIN;
    if (!it) goto out; /* the core answers not_found */
    const pool_member *m = NULL;
    const pool_def *mp = reg_by_member(&reg, pj_gets(it, "dir", ""), &m);
    if (!mp) {
        t->row_dir = !strcmp(pj_gets(it, "kind", ""), "dir");
        pool_cpy(t->row_name, sizeof t->row_name, pj_gets(it, "dir_name", ""));
        goto out;
    }
    if (!strcmp(pj_gets(it, "kind", ""), "dir") || mp->state != PS_LIVE || m->trash_id[0]) {
        rc = perr_set(e, PK_CONFLICT, "the item belongs to shared directory \"%s\" (%s); restore or delete the shared directory itself", mp->name,
                      mp->id);
        goto out;
    }
    t->kind = T_ITEMS;
    t->have_pool = pool_def_clone(mp, &t->pool) == 0;
    if (!t->have_pool || add_item(t, it) != 0) rc = perr_set(e, PK_INTERNAL, "out of memory");
out:
    pcli_free(&r);
    reg_free(&reg);
    if (rc) target_free(t);
    return rc;
}

/* ---------------- RestoreBinItems / PurgeBinItems (lifecycle.go) ---------------- */

static void ids_json(perr *e, const char *key, char ids[][POOL_ID_LEN + 1], size_t n)
{
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '[');
    for (size_t i = 0; i < n; i++) {
        pb_sep(&b);
        pb_str(&b, ids[i]);
    }
    pb_c(&b, ']');
    char *s = pb_take(&b, NULL);
    if (s) perr_extra(e, key, s);
    free(s);
}

/* Caller holds a->data_mu. done[] gets the restored ids. */
static int restore_items(pool_def *p, const btarget *t, char done[][POOL_ID_LEN + 1], size_t *ndone, perr *e)
{
    *ndone = 0;
    if (p->state != PS_LIVE) return perr_set(e, PK_NOT_FOUND, "directory not found");
    if (!t->n) return 0;
    if (engine_write_gate(p, e) != 0) return -1;
    pview v;
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, e) != 0) {
        if (v.m || v.pool.name) view_close(&v);
        return -1;
    }
    int rc = 0;
    for (size_t i = 0; i < t->n && !rc; i++) {
        const titem *it = &t->items[i];
        const pool_member *m = pool_member_by_dir(p, it->dir);
        if (!m || m->trash_id[0]) {
            rc = perr_set(e, PK_POOL_STATE, "the bin item does not belong to a member that is served");
            break;
        }
        if (!pool_valid_path(it->path)) {
            rc = perr_set(e, PK_INVALID, "invalid argument: invalid path \"%s\"", it->path);
            break;
        }
        int seen = 0;
        for (size_t k = 0; k < i; k++)
            if (!strcmp(t->items[k].path, it->path)) seen = 1;
        if (!seen) {
            for (size_t k = 0; k < v.n && !rc; k++) {
                pmem *mm = &v.m[k];
                pfacts f;
                if (mm->proof == PF_ERROR) {
                    rc = perr_set(e, PK_MEMBER_FAILED, "pool member failed its proof: a member could not be checked: %s (member %d)",
                                  mm->err[0] ? mm->err : "error", mm->seq);
                    break;
                }
                if (view_facts(&v, mm, it->path, 0, NULL, &f, e) != 0) {
                    rc = -1;
                    break;
                }
                const char *clash = f.kind == K_FILE ? "file_at_path" : f.kind == K_FOLDER ? "folder_at_path" : f.file_at_ancestor ? "file_at_ancestor" : NULL;
                if (clash) {
                    rc = perr_set(e, PK_CONFLICT, "conflict: %s (member %d)",
                                  f.kind == K_FILE     ? "a file exists at the path of the bin item (a restore never overwrites)"
                                  : f.kind == K_FOLDER ? "a folder exists at the path of the bin item (a restore never overwrites)"
                                                       : "a parent of the path of the bin item is a file",
                                  mm->seq);
                    pool_cpy(e->clash, sizeof e->clash, clash);
                }
            }
        }
        if (rc) break;
        pmem *own = view_member(&v, it->dir);
        pfacts f;
        if (!own || view_facts(&v, own, it->path, 0, NULL, &f, e) != 0 || !mem_usable(own, &f)) {
            if (e->kind == PK_NONE)
                perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the disk that holds the bin item is not available now (member %d)", m->seq);
            rc = -1;
        }
    }
    view_close(&v);
    if (rc) return -1;
    if (t->group[0]) {
        pool_op op;
        if (sys_jr_get(t->group, &op) == 0) {
            int pend = !strcmp(op.pool, p->id) && !op_done(&op);
            op_free(&op);
            if (pend && sys_jr_cancel(t->group, "", NULL, NULL, NULL, e) != 0) return -1;
        }
    }
    for (size_t i = 0; i < t->n; i++) {
        pcli_res r;
        const char *args[] = { "trash-restore", t->items[i].trash, NULL };
        if (core_run(&r, args) != 0) {
            perr_cli(e, &r, "trash-restore");
            pcli_free(&r);
            rc = -1;
            break;
        }
        pcli_free(&r);
        pool_cpy(done[(*ndone)++], POOL_ID_LEN + 1, t->items[i].trash);
    }
    const char *ids[256];
    for (size_t i = 0; i < *ndone && i < 256; i++) ids[i] = done[i];
    bin_remove_items(ids, *ndone < 256 ? *ndone : 256);
    return rc;
}

static int purge_items(const btarget *t, char done[][POOL_ID_LEN + 1], size_t *ndone, perr *e)
{
    *ndone = 0;
    int rc = 0;
    for (size_t i = 0; i < t->n; i++) {
        pcli_res r;
        const char *args[] = { "trash-purge", t->items[i].trash, NULL };
        if (core_run(&r, args) != 0 && strcmp(r.code, "not_found") != 0) {
            perr_cli(e, &r, "trash-purge");
            pcli_free(&r);
            rc = -1;
            break;
        }
        pcli_free(&r);
        pool_cpy(done[(*ndone)++], POOL_ID_LEN + 1, t->items[i].trash);
    }
    const char *ids[256];
    for (size_t i = 0; i < *ndone && i < 256; i++) ids[i] = done[i];
    bin_remove_items(ids, *ndone < 256 ? *ndone : 256);
    return rc;
}

/* ---------------- the admin bin routes ---------------- */

static int reply_text(ok_response *res, int status, pj_buf *b)
{
    char *s = pb_take(b, NULL);
    if (!s) return app_error(res, 500, "internal_error", "out of memory") == 0 ? 0 : -1;
    int rc = app_json(res, status, s);
    free(s);
    return rc == 0 ? 0 : -1;
}

static int reply_with(ok_response *res, perr *e)
{
    int status = e->status ? e->status : 500;
    const char *code = e->code[0] ? e->code : "internal_error";
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kstr(&b, "error", code);
    pb_kstr(&b, "message", e->msg[0] ? e->msg : code);
    if (e->extra) pb_s(&b, e->extra);
    pb_c(&b, '}');
    perr_clear(e);
    if (status == 503 && ok_res_header(res, "Retry-After", "30")) {
        pb_free(&b);
        return -1;
    }
    return reply_text(res, status, &b);
}

static int items_reply(ok_response *res, const char *id, const btarget *t, const char *key, char done[][POOL_ID_LEN + 1], size_t n,
                       int restore)
{
    pj_buf b;
    pb_init(&b);
    pb_c(&b, '{');
    pb_kstr(&b, "dir", t->pool.id);
    pb_kbool(&b, "group", t->group[0] != '\0');
    pb_kstr(&b, "id", id);
    if (restore) pb_kstr(&b, "kind", t->items[0].folder ? "folder" : "file");
    pb_kstr(&b, "mode", "shared");
    pb_kbool(&b, "ok", 1);
    if (restore) pb_kstr(&b, "path", t->items[0].path);
    pb_key(&b, key);
    pb_c(&b, '[');
    for (size_t i = 0; i < n; i++) {
        pb_sep(&b);
        pb_str(&b, done[i]);
    }
    pb_c(&b, ']');
    pb_c(&b, '}');
    return reply_text(res, 200, &b);
}

int pool_bin_restore(app *a, const char *id, const char *name, ok_response *res)
{
    (void)a;
    perr e = { 0 };
    btarget t;
    if (!id || !pool_valid_id(id)) {
        /* not a pool, group or core id of a shared directory: only the core can know it */
        if (refuse_unknown(&e) != 0) return reply_with(res, &e);
        return 1;
    }
    if (resolve_bin(id, &t, &e) != 0) return reply_with(res, &e);
    int rc;
    if (t.kind == T_POOL) {
        rc = pool_admin_restore(res, id, name);
    } else if (t.kind == T_ITEMS) {
        char (*done)[POOL_ID_LEN + 1] = calloc(t.n + 1, sizeof *done);
        size_t nd = 0;
        pool_def cur;
        if (!done) {
            rc = app_error(res, 500, "internal_error", "out of memory") == 0 ? 0 : -1;
        } else if (sys_pool(t.pool.id, &cur) != 0 || cur.state != PS_LIVE) {
            if (cur.name) pool_def_free(&cur);
            rc = app_error(res, 404, "not_found", "directory not found") == 0 ? 0 : -1;
        } else if (restore_items(&cur, &t, done, &nd, &e) != 0) {
            if (nd) {
                ids_json(&e, "restored", done, nd);
                pool_log("WARNING", "restore of bin row %s of shared directory %s stopped after %zu of %zu items: %s", id, cur.id, nd, t.n, e.msg);
            }
            pool_def_free(&cur);
            rc = reply_with(res, &e);
        } else {
            pool_def_free(&cur);
            rc = items_reply(res, id, &t, "restored", done, nd, 1);
        }
        free(done);
    } else {
        rc = 1;
        /* a plain directory never comes back under the name of a live shared directory */
        if (t.row_dir) {
            pool_reg reg;
            if (sys_reg_snapshot(&reg) == 0) {
                if (reg_live_by_name(&reg, t.row_name))
                    rc = app_error(res, 409, "conflict", "a shared directory named that exists; a restore never takes a name that is in use") == 0 ? 0
                                                                                                                                                  : -1;
                reg_free(&reg);
            }
        }
    }
    target_free(&t);
    return rc;
}

int pool_bin_purge(app *a, const char *id, ok_response *res)
{
    (void)a;
    perr e = { 0 };
    btarget t;
    if (!id || !pool_valid_id(id)) {
        if (refuse_unknown(&e) != 0) return reply_with(res, &e);
        return 1;
    }
    if (resolve_bin(id, &t, &e) != 0) return reply_with(res, &e);
    int rc = 1;
    if (t.kind == T_POOL) {
        rc = pool_admin_purge(res, id);
    } else if (t.kind == T_ITEMS) {
        char (*done)[POOL_ID_LEN + 1] = calloc(t.n + 1, sizeof *done);
        size_t nd = 0;
        if (!done) {
            rc = app_error(res, 500, "internal_error", "out of memory") == 0 ? 0 : -1;
        } else if (purge_items(&t, done, &nd, &e) != 0) {
            if (nd) ids_json(&e, "purged", done, nd);
            rc = reply_with(res, &e);
        } else {
            rc = items_reply(res, id, &t, "purged", done, nd, 0);
        }
        free(done);
    }
    target_free(&t);
    return rc;
}

int pool_bin_empty_prepare(app *a, ok_response *res, int *pools_purged)
{
    (void)a;
    perr e = { 0 };
    *pools_purged = 0;
    pool_reg reg;
    if (refuse_unknown(&e) != 0) return reply_with(res, &e) == 0 ? 1 : -1;
    if (usable_registry(&reg) != 0) {
        perr_set(&e, PK_REGISTRY, "the registry of shared directories cannot be used");
        return reply_with(res, &e) == 0 ? 1 : -1;
    }
    for (size_t i = 0; i < reg.n; i++) {
        const pool_def *p = &reg.p[i];
        if (p->state == PS_NEEDS_REVIEW) {
            perr_set(&e, PK_CONFLICT, "shared directory \"%s\" (%s) needs review first: some of its members are in the bin", p->name, p->id);
            reg_free(&reg);
            return reply_with(res, &e) == 0 ? 1 : -1;
        }
        if (p->state == PS_LIVE && pool_binned_count(p) > 0) {
            perr_set(&e, PK_CONFLICT, "shared directory \"%s\" (%s) is still being restored from the bin", p->name, p->id);
            reg_free(&reg);
            return reply_with(res, &e) == 0 ? 1 : -1;
        }
    }
    for (size_t i = 0; i < reg.n; i++) {
        if (reg.p[i].state != PS_DELETED) continue;
        pool_jr ops;
        int pending = 0, removed = 0;
        perr deferred = { 0 };
        if (engine_purge_pool(reg.p[i].id, &ops, &pending, &removed, &deferred, &e) != 0) {
            perr_clear(&deferred);
            reg_free(&reg);
            return reply_with(res, &e) == 0 ? 1 : -1;
        }
        jr_free(&ops);
        perr_clear(&deferred);
        (*pools_purged)++;
    }
    reg_free(&reg);
    return 0;
}

void pool_bin_empty_done(void) { bin_rewrite(NULL, 0, NULL, 1); }

/* ---------------- GET /admin/bin/<id>/browse ---------------- */

typedef struct mentry {
    char *name;
    const pj_val *v;
} mentry;

static int cmp_mentry(const void *a, const void *b) { return strcmp(((const mentry *)a)->name, ((const mentry *)b)->name); }

int pool_bin_browse(app *a, const char *id, const char *path, ok_response *res)
{
    (void)a;
    perr e = { 0 };
    pool_reg reg;
    if (usable_registry(&reg) != 0) return 1;
    if (!reg.n || !id || !pool_valid_id(id)) {
        reg_free(&reg);
        return 1;
    }
    pool_def p;
    memset(&p, 0, sizeof p);
    char (*tids)[POOL_ID_LEN + 1] = NULL;
    size_t nt = 0;
    int incomplete = 0, rc;
    pool_def *rp = reg_find(&reg, id);
    if (rp) {
        if (rp->state != PS_DELETED) {
            reg_free(&reg);
            return app_error(res, 404, "not_found", "bin item not found") == 0 ? 0 : -1;
        }
        int ok = pool_def_clone(rp, &p) == 0 && (tids = calloc(p.nm + 1, sizeof *tids)) != NULL;
        reg_free(&reg);
        if (!ok) goto oom;
        size_t order[512], no = 0;
        for (size_t i = 0; i < p.nm && no < 512; i++) order[no++] = i;
        for (size_t i = 1; i < no; i++)
            for (size_t j = i; j > 0 && p.m[order[j - 1]].seq > p.m[order[j]].seq; j--) {
                size_t x = order[j];
                order[j] = order[j - 1], order[j - 1] = x;
            }
        for (size_t i = 0; i < no; i++) {
            if (p.m[order[i]].trash_id[0]) pool_cpy(tids[nt++], sizeof tids[0], p.m[order[i]].trash_id);
            else incomplete = 1; /* a member that is away has not reached the bin yet */
        }
    } else {
        btarget t;
        reg_free(&reg);
        if (resolve_bin(id, &t, &e) != 0) return reply_with(res, &e);
        if (t.kind != T_ITEMS) {
            target_free(&t);
            return 1;
        }
        p = t.pool;
        t.have_pool = 0;
        if (!(tids = calloc(t.n + 1, sizeof *tids))) {
            target_free(&t);
            goto oom;
        }
        for (size_t i = 0; i < t.n; i++) pool_cpy(tids[nt++], sizeof tids[0], t.items[i].trash);
        target_free(&t);
    }
    pcli_res *runs = calloc(nt + 1, sizeof *runs);
    mentry *ents = NULL;
    size_t nents = 0, capents = 0;
    const pj_val *first = NULL;
    pcli_res last = { 0 };
    int have_last = 0;
    if (!runs) goto oom;
    for (size_t i = 0; i < nt; i++) {
        const char *args[] = { "trash-browse", tids[i], path && *path ? path : NULL, NULL };
        if (core_run(&runs[i], args) != 0) {
            if (!strcmp(runs[i].code, "not_found")) continue; /* this member holds nothing at the path */
            if (have_last) pcli_free(&last);
            last = runs[i];
            memset(&runs[i], 0, sizeof runs[i]);
            have_last = 1;
            incomplete = 1;
            continue;
        }
        if (!first) first = runs[i].doc;
        const pj_val *es = pj_get(runs[i].doc, "entries");
        for (size_t k = 0; es && es->t == PJ_ARR && k < es->n; k++) {
            const char *nm = pj_gets(es->items[k], "name", "");
            int dup = 0;
            for (size_t m = 0; m < nents && !dup; m++)
                if (!strcmp(ents[m].name, nm)) dup = 1; /* folders merge; a file listed twice: the lowest seq wins */
            if (dup) continue;
            if (nents == capents) {
                size_t nc = capents ? capents * 2 : 64;
                mentry *ne = realloc(ents, nc * sizeof *ne);
                if (!ne) goto oom2;
                ents = ne, capents = nc;
            }
            ents[nents].name = (char *)nm;
            ents[nents++].v = es->items[k];
        }
    }
    if (!first) {
        if (have_last) {
            perr_cli(&e, &last, "trash-browse");
            rc = reply_with(res, &e);
        } else {
            rc = app_error(res, 404, "not_found", "bin item or folder not found") == 0 ? 0 : -1;
        }
    } else {
        qsort(ents, nents, sizeof *ents, cmp_mentry);
        pj_buf b;
        pb_init(&b);
        pb_c(&b, '{');
        const pj_val *dv = pj_get(first, "deleted_at");
        if (dv) {
            pb_key(&b, "deleted_at");
            pb_val(&b, dv);
        }
        pb_kstr(&b, "dir", p.id);
        pb_kstr(&b, "dir_name", p.name);
        pb_key(&b, "entries");
        pb_c(&b, '[');
        for (size_t i = 0; i < nents; i++) {
            pb_sep(&b);
            pb_val(&b, ents[i].v);
        }
        pb_c(&b, ']');
        pb_kstr(&b, "id", id);
        pb_kbool(&b, "incomplete", incomplete);
        const pj_val *kv = pj_get(first, "kind"), *ov = pj_get(first, "original_path");
        if (kv) {
            pb_key(&b, "kind");
            pb_val(&b, kv);
        }
        pb_kint(&b, "members", (long long)nt);
        pb_kstr(&b, "mode", "shared");
        if (ov) {
            pb_key(&b, "original_path");
            pb_val(&b, ov);
        }
        pb_kstr(&b, "path", path ? path : "");
        pb_c(&b, '}');
        rc = reply_text(res, 200, &b);
    }
    for (size_t i = 0; i < nt; i++) pcli_free(&runs[i]);
    free(runs);
    if (have_last) pcli_free(&last);
    free(ents);
    free(tids);
    pool_def_free(&p);
    return rc;
oom2:
    for (size_t i = 0; i < nt; i++) pcli_free(&runs[i]);
    free(runs);
    if (have_last) pcli_free(&last);
    free(ents);
oom:
    free(tids);
    if (p.name || p.m) pool_def_free(&p);
    return app_error(res, 500, "internal_error", "out of memory") == 0 ? 0 : -1;
}
