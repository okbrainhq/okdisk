/* dav_meta.c - see dav_meta.h (port of linux/dav/meta.go MetaStore). */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "dav_meta.h"
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <sys/random.h>
#include <time.h>

typedef struct {
    char *path;
    char *owner_xml; /* serialized <D:owner>...</D:owner> or "" */
    char token[64];  /* opaquelocktoken:<uuid> */
    struct timespec expires;
    int shared, infinite, collection;
} dm_lock;

typedef struct {
    char *path, *ns, *local, *val;
} dm_prop;

static pthread_mutex_t mu = PTHREAD_MUTEX_INITIALIZER;
static dm_lock *locks[DM_MAX_LOCKS];
static int nlocks;
static dm_prop *props;
static size_t nprops, capprops;

static struct timespec now_ts(void) {
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return t;
}

static int ts_after(struct timespec a, struct timespec b) {
    return a.tv_sec > b.tv_sec || (a.tv_sec == b.tv_sec && a.tv_nsec > b.tv_nsec);
}

static void lock_free(dm_lock *l) {
    if (!l) return;
    free(l->path);
    free(l->owner_xml);
    free(l);
}

static void drop_lock(int i) {
    lock_free(locks[i]);
    locks[i] = locks[--nlocks];
    locks[nlocks] = NULL;
}

static void prune_locked(struct timespec now) {
    for (int i = 0; i < nlocks;)
        if (!ts_after(locks[i]->expires, now)) drop_lock(i);
        else i++;
}

static int covers(const dm_lock *l, const char *path) {
    if (l->infinite && l->collection) return du_path_within(path, l->path);
    return !strcmp(l->path, path);
}

static dm_lock *find_token(const char *tok) {
    for (int i = 0; i < nlocks; i++)
        if (!strcmp(locks[i]->token, tok)) return locks[i];
    return NULL;
}

int dm_lock_count(void) {
    pthread_mutex_lock(&mu);
    prune_locked(now_ts());
    int n = nlocks;
    pthread_mutex_unlock(&mu);
    return n;
}

/* ---------------- XML of locks ---------------- */

static void active_lock_xml(dbuf *b, const dm_lock *l, struct timespec now) {
    db_puts(b, "<D:activelock><D:locktype><D:write/></D:locktype><D:lockscope>");
    db_puts(b, l->shared ? "<D:shared/>" : "<D:exclusive/>");
    db_puts(b, "</D:lockscope><D:depth>");
    db_puts(b, l->infinite ? "infinity" : "0");
    db_puts(b, "</D:depth>");
    db_puts(b, l->owner_xml);
    long long rem = (long long)(l->expires.tv_sec - now.tv_sec);
    long ns = l->expires.tv_nsec - now.tv_nsec;
    if (ns < 0) {
        rem--;
        ns += 1000000000L;
    }
    if (ns > 0) rem++; /* Go rounds the remaining time up to whole seconds */
    if (rem < 0) rem = 0;
    db_printf(b, "<D:timeout>Second-%lld</D:timeout>", rem);
    db_puts(b, "<D:locktoken><D:href>");
    db_puts(b, l->token);
    db_puts(b, "</D:href></D:locktoken><D:lockroot><D:href>");
    db_dav_href(b, l->path, l->collection);
    db_puts(b, "</D:href></D:lockroot></D:activelock>");
}

void dm_supportedlock_xml(dbuf *b, int names_only) {
    if (names_only) {
        db_puts(b, "<D:supportedlock/>");
        return;
    }
    db_puts(b, "<D:supportedlock>"
               "<D:lockentry><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry>"
               "<D:lockentry><D:lockscope><D:shared/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry>"
               "</D:supportedlock>");
}

void dm_lockdiscovery_xml(dbuf *b, const char *path, int names_only) {
    if (names_only) {
        db_puts(b, "<D:lockdiscovery/>");
        return;
    }
    pthread_mutex_lock(&mu);
    struct timespec now = now_ts();
    db_puts(b, "<D:lockdiscovery>");
    for (int i = 0; i < nlocks; i++)
        if (ts_after(locks[i]->expires, now) && covers(locks[i], path)) active_lock_xml(b, locks[i], now);
    db_puts(b, "</D:lockdiscovery>");
    pthread_mutex_unlock(&mu);
}

/* ---------------- dead properties ---------------- */

static dm_prop *prop_find(const char *path, const char *ns, const char *local) {
    for (size_t i = 0; i < nprops; i++)
        if (!strcmp(props[i].path, path) && !strcmp(props[i].ns, ns) && !strcmp(props[i].local, local)) return &props[i];
    return NULL;
}

static void prop_drop(size_t i) {
    free(props[i].path);
    free(props[i].ns);
    free(props[i].local);
    free(props[i].val);
    props[i] = props[--nprops];
}

static int prop_add(const char *path, const char *ns, const char *local, const char *val) {
    if (nprops == capprops) {
        size_t c = capprops ? capprops * 2 : 64;
        dm_prop *p = realloc(props, c * sizeof *p);
        if (!p) return -1;
        props = p;
        capprops = c;
    }
    dm_prop *p = &props[nprops];
    p->path = strdup(path);
    p->ns = strdup(ns);
    p->local = strdup(local);
    p->val = strdup(val);
    if (!p->path || !p->ns || !p->local || !p->val) {
        free(p->path); free(p->ns); free(p->local); free(p->val);
        return -1;
    }
    nprops++;
    return 0;
}

int dm_dead_prop(dbuf *b, const char *path, const char *ns, const char *local, int names_only) {
    pthread_mutex_lock(&mu);
    dm_prop *p = prop_find(path, ns, local);
    if (p) {
        if (names_only) dx_prop_name_empty(b, ns, local);
        else db_puts(b, p->val);
    }
    pthread_mutex_unlock(&mu);
    return p != NULL;
}

void dm_all_dead_props(dbuf *b, const char *path, int names_only) {
    pthread_mutex_lock(&mu);
    for (size_t i = 0; i < nprops; i++) {
        if (strcmp(props[i].path, path)) continue;
        if (names_only) dx_prop_name_empty(b, props[i].ns, props[i].local);
        else db_puts(b, props[i].val);
    }
    pthread_mutex_unlock(&mu);
}

void dm_props_apply(const char *path, const dm_prop_op *ops, int n) {
    pthread_mutex_lock(&mu);
    for (int i = 0; i < n; i++) {
        dm_prop *p = prop_find(path, ops[i].ns, ops[i].local);
        if (ops[i].remove) {
            if (p) prop_drop((size_t)(p - props));
        } else if (p) {
            char *v = strdup(ops[i].value_xml);
            if (v) {
                free(p->val);
                p->val = v;
            }
        } else {
            (void)prop_add(path, ops[i].ns, ops[i].local, ops[i].value_xml);
        }
    }
    pthread_mutex_unlock(&mu);
}

/* ---------------- If header (RFC 4918 section 10.4) ---------------- */

void dm_tokens_free(dm_tokens *t) {
    for (int i = 0; i < t->n; i++) free(t->tokens[i]);
    free(t->tokens);
    t->tokens = NULL;
    t->n = 0;
}

static int has_token(const dm_tokens *t, const char *tok) {
    for (int i = 0; i < t->n; i++)
        if (!strcmp(t->tokens[i], tok)) return 1;
    return 0;
}

static int valid_token_uri(const char *s, size_t n) {
    if (n < 2) return 0;
    char c0 = s[0];
    if (!((c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z'))) return 0;
    for (size_t i = 1; i < n; i++) {
        char c = s[i];
        if (c == ':') return 1;
        if (!((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '+' || c == '-' ||
              c == '.'))
            return 0;
    }
    return 0;
}

static const char *trim_left(const char *p) {
    while (*p == ' ' || *p == '\t') p++;
    return p;
}

static int lookup_res(dm_lookup_fn fn, void *ctx, const char *resource, int *exists, char sha[65], int *lookup_err) {
    int ex = 0;
    char s[65] = "";
    int st = fn(ctx, resource, &ex, s);
    if (st == 403) return 403;
    if (st) {
        if (st != 404) *lookup_err = st;
        return 0;
    }
    if (ex) {
        *exists = 1;
        memcpy(sha, s, 65);
    }
    return 0;
}

int dm_eval_if(int has_if, int if_bad, const char *raw, const char *host, const char *req_path, dm_lookup_fn fn,
               void *ctx, dm_tokens *sub) {
    memset(sub, 0, sizeof *sub);
    if (!has_if) return 0;
    if (if_bad || strlen(raw) > DM_IF_MAX) return 400;
    const char *p = trim_left(raw);
    if (!*p) return 400;
    int tagged = *p == '<', any_true = 0, lookup_err = 0, groups = 0, terms = 0;
    pthread_mutex_lock(&mu);
    prune_locked(now_ts());
    pthread_mutex_unlock(&mu);
    char resource[DU_TARGET_LIMIT + 2];
    for (;;) {
        snprintf(resource, sizeof resource, "%s", req_path);
        if (tagged) {
            if (++groups > 32 || *p != '<') goto bad;
            const char *end = strchr(p + 1, '>');
            if (!end || end == p + 1) goto bad;
            char tag[DU_TARGET_LIMIT + 2];
            size_t tl = (size_t)(end - p - 1);
            if (tl >= sizeof tag) goto bad;
            memcpy(tag, p + 1, tl);
            tag[tl] = 0;
            p = trim_left(end + 1);
            int tr;
            if (du_decode_uri(host, tag, resource, sizeof resource, &tr)) goto bad;
        }
        if (*p != '(') goto bad;
        int queried = 0, exists = 0;
        char sha[65] = "";
        while (*p == '(') {
            p = trim_left(p + 1);
            int list_true = 1, term = 0;
            while (*p && *p != ')') {
                if (++terms > 128) goto bad;
                term = 1;
                int negated = 0, match = 0;
                if (!strncmp(p, "Not", 3) && (p[3] == ' ' || p[3] == '\t' || p[3] == '<' || p[3] == '[')) {
                    negated = 1;
                    p = trim_left(p + 3);
                }
                if (!*p) goto bad;
                if (*p == '<') {
                    const char *end = strchr(p + 1, '>');
                    if (!end || end == p + 1) goto bad;
                    size_t tl = (size_t)(end - p - 1);
                    if (!valid_token_uri(p + 1, tl)) goto bad;
                    for (size_t i = 0; i < tl; i++) {
                        unsigned char c = (unsigned char)p[1 + i];
                        if (c <= 0x20 || c >= 0x7f || c == '<' || c == '"' || c == '\\') goto bad;
                    }
                    char *tok = strndup(p + 1, tl);
                    char **nt = tok ? realloc(sub->tokens, (size_t)(sub->n + 1) * sizeof *nt) : NULL;
                    if (!nt) {
                        free(tok);
                        dm_tokens_free(sub);
                        return 500;
                    }
                    sub->tokens = nt;
                    sub->tokens[sub->n++] = tok;
                    p = trim_left(end + 1);
                    pthread_mutex_lock(&mu);
                    dm_lock *l = find_token(tok);
                    int lock_covers = l && ts_after(l->expires, now_ts()) && covers(l, resource);
                    pthread_mutex_unlock(&mu);
                    if (!queried && lock_covers) {
                        queried = 1;
                        if (lookup_res(fn, ctx, resource, &exists, sha, &lookup_err)) {
                            dm_tokens_free(sub);
                            return 403;
                        }
                    }
                    if (exists && lock_covers) match = 1;
                } else if (*p == '[') {
                    p++;
                    if (!strncmp(p, "W/", 2)) p += 2;
                    if (*p != '"') goto bad;
                    const char *end = strchr(p + 1, '"');
                    if (!end || end[1] != ']') goto bad;
                    size_t el = (size_t)(end - p - 1);
                    char etag[256];
                    if (el >= sizeof etag) {
                        el = sizeof etag - 1; /* longer than any tag: never matches */
                        memcpy(etag, p + 1, el);
                        etag[el] = 0;
                        etag[0] = '\1';
                    } else {
                        memcpy(etag, p + 1, el);
                        etag[el] = 0;
                    }
                    p = trim_left(end + 2);
                    if (!queried) {
                        queried = 1;
                        if (lookup_res(fn, ctx, resource, &exists, sha, &lookup_err)) {
                            dm_tokens_free(sub);
                            return 403;
                        }
                    }
                    if (exists && *sha && !strcmp(etag, sha)) match = 1;
                } else {
                    goto bad;
                }
                if (match == negated) list_true = 0;
            }
            if (!term || *p != ')') goto bad;
            if (list_true) any_true = 1;
            p = trim_left(p + 1);
        }
        if (!tagged || !*p) break;
    }
    if (*p) goto bad;
    if (lookup_err) {
        dm_tokens_free(sub);
        return lookup_err;
    }
    if (!any_true) {
        dm_tokens_free(sub);
        return 412;
    }
    return 0;
bad:
    dm_tokens_free(sub);
    return 400;
}

static int is_member_method(const char *m) {
    return !strcmp(m, "PUT") || !strcmp(m, "MKCOL") || !strcmp(m, "DELETE") || !strcmp(m, "MOVE") || !strcmp(m, "COPY");
}

/* checkTarget; mu held */
static int target_ok(const char *method, const char *target, int subtree, const dm_tokens *sub) {
    char parent[DU_TARGET_LIMIT + 2];
    int has_parent = !du_dav_parent(target, parent, sizeof parent);
    for (int i = 0; i < nlocks; i++) {
        const dm_lock *l = locks[i];
        int affects = covers(l, target);
        if (!affects && has_parent && !strcmp(l->path, parent) && is_member_method(method)) affects = 1;
        if (!affects && subtree && du_path_within(l->path, target)) affects = 1;
        if (affects && !has_token(sub, l->token)) return 0;
    }
    return 1;
}

int dm_check_locks(const char *method, int has_if, int if_bad, const char *if_value, const char *host,
                   const char *path, const char *dst, dm_lookup_fn fn, void *ctx) {
    dm_tokens sub;
    int st = dm_eval_if(has_if, if_bad, if_value, host, path, fn, ctx, &sub);
    if (st) return st;
    static const char *const free_methods[] = {"OPTIONS", "PROPFIND", "HEAD", "GET", "UNLOCK", "LOCK"};
    for (size_t i = 0; i < sizeof free_methods / sizeof free_methods[0]; i++)
        if (!strcmp(method, free_methods[i])) {
            dm_tokens_free(&sub);
            return 0;
        }
    pthread_mutex_lock(&mu);
    prune_locked(now_ts());
    if (!strcmp(method, "COPY")) {
        st = dst && *dst && !target_ok(method, dst, 1, &sub) ? 423 : 0;
    } else {
        int sub_tree = !strcmp(method, "DELETE") || !strcmp(method, "MOVE");
        if (!target_ok(method, path, sub_tree, &sub)) st = 423;
        else if (dst && *dst && !target_ok(method, dst, 1, &sub)) st = 423;
    }
    pthread_mutex_unlock(&mu);
    dm_tokens_free(&sub);
    return st;
}

/* ---------------- keeping metadata coherent ---------------- */

static char *rebase(const char *p, const char *src, const char *dst) {
    size_t sl = strlen(src);
    char *out = malloc(strlen(dst) + strlen(p) - sl + 1);
    if (out) {
        strcpy(out, dst);
        strcat(out, p + sl);
    }
    return out;
}

static void props_drop_within(const char *root) {
    for (size_t i = 0; i < nprops;)
        if (du_path_within(props[i].path, root)) prop_drop(i);
        else i++;
}

static void locks_drop_within(const char *root) {
    for (int i = 0; i < nlocks;)
        if (du_path_within(locks[i]->path, root)) drop_lock(i);
        else i++;
}

void dm_after_mutation(const char *method, const char *src, const char *dst, int copy_depth_zero) {
    pthread_mutex_lock(&mu);
    if (!strcmp(method, "DELETE")) {
        props_drop_within(src);
        locks_drop_within(src);
    } else if (!strcmp(method, "MOVE")) {
        props_drop_within(dst);
        for (size_t i = 0; i < nprops; i++)
            if (du_path_within(props[i].path, src)) {
                char *np = rebase(props[i].path, src, dst);
                if (np) {
                    free(props[i].path);
                    props[i].path = np;
                }
            }
        locks_drop_within(src);
    } else if (!strcmp(method, "COPY")) {
        props_drop_within(dst);
        size_t n = nprops;
        for (size_t i = 0; i < n; i++) {
            int take = copy_depth_zero ? !strcmp(props[i].path, src) : du_path_within(props[i].path, src);
            if (!take) continue;
            char *np = rebase(props[i].path, src, dst);
            if (np) {
                dm_prop cp = props[i]; /* prop_add may move the array */
                char *ns = strdup(cp.ns), *lo = strdup(cp.local), *va = strdup(cp.val);
                if (ns && lo && va) (void)prop_add(np, ns, lo, va);
                free(ns); free(lo); free(va);
                free(np);
            }
        }
    }
    pthread_mutex_unlock(&mu);
}

void dm_transfer_meta(const char *src, const char *dst, int move, int collection) {
    pthread_mutex_lock(&mu);
    int had = 0;
    for (size_t i = 0; i < nprops; i++)
        if (!strcmp(props[i].path, src)) had = 1;
    if (had) {
        for (size_t i = 0; i < nprops;)
            if (!strcmp(props[i].path, dst)) prop_drop(i);
            else i++;
        size_t n = nprops;
        for (size_t i = 0; i < n; i++)
            if (!strcmp(props[i].path, src)) {
                char *ns = strdup(props[i].ns), *lo = strdup(props[i].local), *va = strdup(props[i].val);
                if (ns && lo && va) (void)prop_add(dst, ns, lo, va);
                free(ns); free(lo); free(va);
            }
    } else if (!collection) {
        for (size_t i = 0; i < nprops;)
            if (!strcmp(props[i].path, dst)) prop_drop(i);
            else i++;
    }
    if (move) {
        for (size_t i = 0; i < nprops;)
            if (!strcmp(props[i].path, src)) prop_drop(i);
            else i++;
        for (int i = 0; i < nlocks;)
            if (!strcmp(locks[i]->path, src)) drop_lock(i);
            else i++;
    }
    pthread_mutex_unlock(&mu);
}

/* ---------------- LOCK / UNLOCK ---------------- */

int dm_timeout_seconds(int has, const char *v) {
    if (!has || !*v) return DM_LOCK_DEFAULT_SEC;
    const char *s = v;
    while (*s) {
        const char *e = strchr(s, ',');
        size_t n = e ? (size_t)(e - s) : strlen(s);
        while (n && (*s == ' ' || *s == '\t')) { s++; n--; }
        while (n && (s[n - 1] == ' ' || s[n - 1] == '\t')) n--;
        if (n == 8 && !strncasecmp(s, "Infinite", 8)) return DM_LOCK_MAX_SEC;
        if (n > 7 && !strncasecmp(s, "Second-", 7)) {
            const char *d = s + 7;
            size_t dn = n - 7, i = 0;
            int neg = 0;
            if (*d == '+' || *d == '-') { neg = *d == '-'; i = 1; }
            long long x = 0;
            int okd = i < dn;
            for (; i < dn && okd; i++) {
                if (d[i] < '0' || d[i] > '9') okd = 0;
                else if (x < 1000000000000LL) x = x * 10 + (d[i] - '0');
            }
            if (okd && !neg && x > 0) return x > DM_LOCK_MAX_SEC ? DM_LOCK_MAX_SEC : (int)x;
        }
        if (!e) break;
        s = e + 1;
    }
    return DM_LOCK_DEFAULT_SEC;
}

static void lock_reply(dbuf *resp, const dm_lock *l, struct timespec now) {
    db_puts(resp, "<?xml version=\"1.0\" encoding=\"utf-8\"?><D:prop xmlns:D=\"DAV:\"><D:lockdiscovery>");
    active_lock_xml(resp, l, now);
    db_puts(resp, "</D:lockdiscovery></D:prop>");
}

int dm_refresh(const dm_tokens *sub, const char *path, int seconds, dbuf *resp) {
    pthread_mutex_lock(&mu);
    struct timespec now = now_ts();
    prune_locked(now);
    dm_lock *target = NULL;
    for (int i = 0; i < sub->n && !target; i++) {
        dm_lock *l = find_token(sub->tokens[i]);
        if (l && covers(l, path)) target = l;
    }
    if (!target) {
        pthread_mutex_unlock(&mu);
        return 412;
    }
    target->expires = now;
    target->expires.tv_sec += seconds;
    lock_reply(resp, target, now);
    pthread_mutex_unlock(&mu);
    return 200;
}

static int new_token(char out[64]) {
    unsigned char b[16];
    if (getrandom(b, sizeof b, 0) != (ssize_t)sizeof b) return -1;
    b[6] = (unsigned char)((b[6] & 0x0f) | 0x40);
    b[8] = (unsigned char)((b[8] & 0x3f) | 0x80);
    snprintf(out, 64,
             "opaquelocktoken:%02x%02x%02x%02x-%02x%02x-%02x%02x-%02x%02x-%02x%02x%02x%02x%02x%02x",
             b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15]);
    return 0;
}

int dm_create(const char *path, const char *owner_xml, int shared, int infinite, int collection, int seconds,
              char token[64], dbuf *resp) {
    pthread_mutex_lock(&mu);
    struct timespec now = now_ts();
    prune_locked(now);
    if (nlocks >= DM_MAX_LOCKS) {
        pthread_mutex_unlock(&mu);
        return 507;
    }
    for (int i = 0; i < nlocks; i++) {
        const dm_lock *x = locks[i];
        int conflict = covers(x, path) || (infinite && collection && du_path_within(x->path, path));
        if (conflict && (!shared || !x->shared)) {
            pthread_mutex_unlock(&mu);
            return 423;
        }
    }
    dm_lock *l = calloc(1, sizeof *l);
    if (!l || new_token(l->token) || !(l->path = strdup(path)) || !(l->owner_xml = strdup(owner_xml ? owner_xml : ""))) {
        lock_free(l);
        pthread_mutex_unlock(&mu);
        return 500;
    }
    l->expires = now;
    l->expires.tv_sec += seconds;
    l->shared = shared;
    l->infinite = infinite;
    l->collection = collection;
    locks[nlocks++] = l;
    memcpy(token, l->token, 64);
    lock_reply(resp, l, now);
    pthread_mutex_unlock(&mu);
    return 200;
}

int dm_unlock(const char *token, const char *path) {
    pthread_mutex_lock(&mu);
    prune_locked(now_ts());
    for (int i = 0; i < nlocks; i++)
        if (!strcmp(locks[i]->token, token)) {
            int ok = covers(locks[i], path);
            if (ok) drop_lock(i);
            pthread_mutex_unlock(&mu);
            return ok ? 204 : 409;
        }
    pthread_mutex_unlock(&mu);
    return 409;
}
