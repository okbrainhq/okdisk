#include "readcache.h"

#include <CommonCrypto/CommonDigest.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define CACHE_SLOTS 16
#define CACHE_BYTES (32U * 1024 * 1024)
#define WHOLE_MAX (16U * 1024 * 1024)
#define WINDOW_BYTES (4U * 1024 * 1024)
#define SEQUENTIAL_MIN (16U * 1024)
#define COPY_START_MIN (1024U * 1024)

struct span {
    char path[REMOTE_MAX + 1];
    struct meta version;
    unsigned char *data; /* Non-NULL only after all verification succeeds. */
    size_t len;
    uint64_t start, next, used;
};
struct readcache {
    struct span slots[CACHE_SLOTS];
    size_t bytes;
    uint64_t clock;
};

struct readcache *readcache_new(void) { return calloc(1, sizeof(struct readcache)); }

void readcache_free(struct readcache *c)
{
    if (!c) return;
    for (size_t i = 0; i < CACHE_SLOTS; i++) free(c->slots[i].data);
    free(c);
}

static void drop(struct readcache *c, struct span *s)
{
    c->bytes -= s->len;
    free(s->data);
    *s = (struct span){0};
}

void readcache_invalidate(struct readcache *c, const char *path)
{
    if (!c) return;
    size_t n = strlen(path);
    for (size_t i = 0; i < CACHE_SLOTS; i++) {
        struct span *s = &c->slots[i];
        if (s->used && (!n || (!strncmp(s->path, path, n) &&
                               (!s->path[n] || s->path[n] == '/')))) drop(c, s);
    }
}

static bool same_version(const struct meta *a, const struct meta *b)
{
    return a->size == b->size && a->generation == b->generation &&
           a->has_generation == b->has_generation && a->require_generation == b->require_generation &&
           a->mtime == b->mtime &&
           a->mtime_ns == b->mtime_ns && !strcasecmp(a->sha, b->sha);
}

static struct span *find_span(struct readcache *c, const char *path, const struct meta *m)
{
    if (!c) return NULL;
    for (size_t i = 0; i < CACHE_SLOTS; i++) {
        struct span *s = &c->slots[i];
        if (!s->used || strcmp(s->path, path)) continue;
        if (same_version(&s->version, m)) return s;
        drop(c, s);
        break;
    }
    return NULL;
}

static struct span *oldest(struct readcache *c, bool data_only)
{
    struct span *best = NULL;
    for (size_t i = 0; i < CACHE_SLOTS; i++) {
        struct span *s = &c->slots[i];
        if (data_only && !s->data) continue;
        if (!best || s->used < best->used) best = s;
    }
    return best;
}

static struct span *claim(struct readcache *c, const char *path, const struct meta *m)
{
    struct span *s = oldest(c, false);
    drop(c, s);
    strcpy(s->path, path);
    s->version = *m;
    return s;
}

/* For a partial transfer, the v2 API verifies the staged whole object before
 * sending its slice. read_bytes checks the version, whole-object digest and
 * framing; a whole response additionally gets an independent local body hash. */
static int fetch(const struct upstream *u, const char *path, const struct meta *m,
                 uint64_t start, size_t len, unsigned char *data)
{
    int rc = read_bytes(u, path, m, start, len, data);
    if (rc || start || len != m->size) return rc;
    unsigned char hash[CC_SHA256_DIGEST_LENGTH];
    char hex[sizeof(hash) * 2 + 1];
    CC_SHA256(data, (CC_LONG)len, hash);
    for (size_t i = 0; i < sizeof(hash); i++) snprintf(hex + 2 * i, 3, "%02x", hash[i]);
    if (!strcasecmp(hex, m->sha)) return OK;
    fputs("okdisk-mount: whole read body SHA-256 mismatch\n", stderr);
    return IO;
}

int readcache_read(struct readcache *c, const struct upstream *u, const char *path,
                   const struct meta *m, uint64_t off, size_t count, unsigned char *dst)
{
    struct span *s = find_span(c, path, m);
    if (!count) return OK;
    if (!c) return fetch(u, path, m, off, count, dst);
    uint64_t next = count >= SEQUENTIAL_MIN ? off + count : 0;
    if (s && s->data && off >= s->start && off + count <= s->start + s->len) {
        memcpy(dst, s->data + (size_t)(off - s->start), count);
        s->used = ++c->clock;
        s->next = next;
        return OK;
    }

    /* A full first 64 KiB at zero looks like copy-out. Otherwise require two
     * adjacent substantial reads. Small random reads neither prefetch nor
     * allocate a hint. Never cache an exact partial-range fallback. */
    bool sequential = (!off && count == READ_MAX && m->size >= COPY_START_MIN) ||
                      (next && s && s->next == off && off);
    uint64_t start = off;
    size_t len = count;
    if (sequential && m->size <= WHOLE_MAX) {
        start = 0;
        len = (size_t)m->size;
    } else if (sequential) {
        uint64_t left = m->size - off;
        len = left < WINDOW_BYTES ? (size_t)left : WINDOW_BYTES;
    }

    if (len > count || (!off && count == m->size)) {
        /* Admit only one span per path. Reserve budget for the in-flight
         * allocation as well: RPC dispatch serializes fills and their users. */
        if (s) { drop(c, s); s = NULL; }
        while (len > CACHE_BYTES - c->bytes) drop(c, oldest(c, true));
        unsigned char *data = malloc(len);
        if (data) {
            int rc = fetch(u, path, m, start, len, data);
            if (rc) { free(data); return rc; }
            s = claim(c, path, m);
            s->data = data;
            s->len = len;
            s->start = start;
            c->bytes += len;
            s->used = ++c->clock;
            s->next = next;
            memcpy(dst, data + (size_t)(off - start), count);
            return OK;
        }
    }
    int rc = fetch(u, path, m, off, count, dst);
    if (rc) {
        if (s) drop(c, s);
        return rc;
    }
    if (next || s) {
        if (!s) s = claim(c, path, m);
        s->used = ++c->clock;
        s->next = next;
    }
    return OK;
}
