#include "bridge.h"
#include "readcache.h"
#include "volume.h"

#include <arpa/inet.h>
#include <CommonCrypto/CommonDigest.h>
#include <errno.h>
#include <inttypes.h>
#include <fcntl.h>
#include <poll.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <time.h>
#include <unistd.h>

#define MOUNT_PROG 100005U
#define NFS_PROG 100003U
#define AUTH_SYS 1U
#define FH_LEN 24U
#define IN_MAX (128 * 1024)
#define OUT_MAX (READ_MAX + 512)
#define CONN_MAX 32
#define NODE_MAX 65536
#define BUCKETS 8192
#define REPLY_MAX 256
#define REPLAY_MAX 256
#define REPLAY_SECONDS 60
#define DIRTY_MAX (2 * 1024 * 1024)
#define DIRTY_IDLE_NS UINT64_C(200000000)
#define DIRTY_RETRY_NS UINT64_C(1000000000)
enum { WRITE_UNSTABLE, WRITE_DATA_SYNC, WRITE_FILE_SYNC };

struct input { const unsigned char *p; size_t n; bool bad; };
struct output { unsigned char data[OUT_MAX]; size_t n; bool bad; };

static size_t padded(size_t n) { return (n + 3) & ~(size_t)3; }

static const unsigned char *take(struct input *i, size_t n)
{
    if (n > i->n || i->bad) { i->bad = true; return NULL; }
    const unsigned char *p = i->p;
    i->p += n;
    i->n -= n;
    return p;
}
static uint32_t get32(struct input *i)
{
    const unsigned char *p = take(i, 4);
    uint32_t n = 0;
    if (p) memcpy(&n, p, 4);
    return ntohl(n);
}
static uint64_t get64(struct input *i)
{
    uint64_t hi = get32(i);
    return (hi << 32) | get32(i);
}
static const unsigned char *blob(struct input *i, size_t *n, size_t max)
{
    *n = get32(i);
    if (*n > max) { i->bad = true; return NULL; }
    return take(i, padded(*n));
}
static bool text(struct input *i, char *out, size_t cap)
{
    size_t n;
    const unsigned char *p = blob(i, &n, cap - 1);
    if (!p || memchr(p, 0, n)) { i->bad = true; return false; }
    memcpy(out, p, n);
    out[n] = 0;
    return true;
}
static void put(struct output *o, const void *p, size_t n)
{
    if (n > sizeof(o->data) - o->n) { o->bad = true; return; }
    if (n) memcpy(o->data + o->n, p, n);
    o->n += n;
}
static void put32(struct output *o, uint32_t n) { n = htonl(n); put(o, &n, 4); }
static void put64(struct output *o, uint64_t n) { put32(o, (uint32_t)(n >> 32)); put32(o, (uint32_t)n); }
static void opaque(struct output *o, const void *p, size_t n)
{
    static const char zero[3];
    put32(o, (uint32_t)n);
    put(o, p, n);
    put(o, zero, padded(n) - n);
}

/* Handles retain identity and local namespace change markers, not upstream attrs. */
struct node {
    struct node *next, *parent;
    uint32_t id;
    bool dir, dead;
    uint32_t changed, changed_ns;
    unsigned char fh[FH_LEN];
    char name[NAME_MAX_NFS + 1];
};
/* Bounded volatile ONC RPC duplicate replies only; no file data. EXCLUSIVE
 * CREATE with a fresh XID is handled separately by upstream idempotency. */
struct duplicate {
    unsigned char digest[CC_SHA256_DIGEST_LENGTH], reply[REPLY_MAX];
    size_t bytes;
    uint64_t expiry;
};
struct dirty_range {
    struct node *node;
    uint64_t offset, generation, limit, flush_at;
    size_t len;
    int error;
    bool conflict;
    unsigned char data[DIRTY_MAX];
};
struct server {
    struct upstream u;
    struct readcache *reads;
    uid_t uid;
    gid_t gid;
    int listener;
    unsigned port;
    char export[34 + VOLUME_NAME_MAX];
    unsigned char writeverf[8];
    pthread_t thread;
    /* The RPC worker owns dispatch, and the lifecycle thread can drain under
     * the same lock. Never hold this lock across the kernel unmount syscall. */
    pthread_mutex_t dispatch;
    bool write_through;
    struct dirty_range dirty;
    atomic_bool stop;
    atomic_int error, mount_state;
    atomic_bool sealed;
    bool reported_nfs_denial;
    size_t used;
    struct node *nodes[NODE_MAX], *buckets[BUCKETS];
    struct duplicate recent[REPLAY_MAX];
    size_t recent_next;
};

static uint64_t hash_bytes(uint64_t h, const char *text)
{
    do { h ^= (unsigned char)*text; h *= UINT64_C(1099511628211); } while (*text++);
    return h;
}
static bool same_secret(const void *a, const void *b, size_t n)
{
    const unsigned char *x = a, *y = b;
    unsigned char diff = 0;
    for (size_t j = 0; j < n; j++) diff |= x[j] ^ y[j];
    return diff == 0;
}
static size_t path_bucket(const struct node *parent, const char *name, bool dir)
{
    return hash_bytes((parent ? parent->id : 0) * UINT64_C(1099511628211) + dir, name) % BUCKETS;
}
static struct node *find_node(struct server *s, const struct node *parent, const char *name, bool dir)
{
    for (struct node *n = s->buckets[path_bucket(parent, name, dir)]; n; n = n->next)
        if (n->parent == parent && n->dir == dir && !strcmp(n->name, name)) return n;
    return NULL;
}
static void unlink_node(struct server *s, struct node *n)
{
    struct node **p = &s->buckets[path_bucket(n->parent, n->name, n->dir)];
    while (*p != n) p = &(*p)->next;
    *p = n->next;
}
static void retire_node(struct server *s, struct node *n)
{
    if (n) { unlink_node(s, n); n->dead = true; }
}
static void relink_node(struct server *s, struct node *n, struct node *parent, const char *name)
{
    unlink_node(s, n);
    size_t bucket = path_bucket(parent, name, n->dir);
    n->parent = parent;
    strcpy(n->name, name);
    n->next = s->buckets[bucket];
    s->buckets[bucket] = n;
}
static struct node *node_for(struct server *s, struct node *parent, const char *name, bool dir)
{
    struct node *n = find_node(s, parent, name, dir);
    if (n) return n;
    if (s->used == NODE_MAX) return NULL;
    n = calloc(1, sizeof(*n));
    if (!n) return NULL;
    size_t bucket = path_bucket(parent, name, dir);
    n->parent = parent;
    n->dir = dir;
    n->id = (uint32_t)s->used + 1;
    strcpy(n->name, name);
    uint32_t id = htonl(n->id);
    memcpy(n->fh, &id, 4);
    arc4random_buf(n->fh + 4, FH_LEN - 4);
    n->next = s->buckets[bucket];
    s->buckets[bucket] = n;
    s->nodes[s->used++] = n;
    return n;
}
static struct node *from_handle(struct server *s, struct input *i, int *err)
{
    size_t len;
    const unsigned char *p = blob(i, &len, 64);
    if (!p || len != FH_LEN) { *err = BADHANDLE; return NULL; }
    uint32_t id;
    memcpy(&id, p, 4);
    id = ntohl(id);
    if (id == 0 || id > s->used || !same_secret(p + 4, s->nodes[id - 1]->fh + 4, FH_LEN - 4)) {
        *err = STALE; return NULL;
    }
    struct node *n = s->nodes[id - 1];
    for (struct node *p = n; p; p = p->parent)
        if (p->dead) { *err = STALE; return NULL; }
    return n;
}
static bool path_of(const struct server *s, const struct node *n, char path[REMOTE_MAX + 1])
{
    size_t start = REMOTE_MAX;
    path[start] = 0;
    for (; n->parent; n = n->parent) {
        size_t len = strlen(n->name);
        bool slash = n->parent->parent || *s->u.root;
        if (start < len + slash) return false;
        start -= len;
        memcpy(path + start, n->name, len);
        if (slash) path[--start] = '/';
    }
    size_t root = strlen(s->u.root);
    if (root > start) return false;
    memmove(path + root, path + start, REMOTE_MAX + 1 - start);
    memcpy(path, s->u.root, root);
    return true;
}
static int list_node(struct server *s, struct node *n, struct listing *l)
{
    *l = (struct listing){0};
    if (!n->dir) return NOTDIR;
    char path[REMOTE_MAX + 1];
    if (!path_of(s, n, path)) return NAMETOOLONG;
    int rc = browse(&s->u, path, l);
    if (rc == NOENT && n->parent) { retire_node(s, n); return STALE; }
    return rc;
}
static const struct meta *find(const struct listing *l, const char *name)
{
    size_t lo = 0, hi = l->n;
    while (lo < hi) {
        size_t mid = lo + (hi - lo) / 2;
        int cmp = strcmp(name, l->v[mid].name);
        if (!cmp) return &l->v[mid].m;
        if (cmp < 0) hi = mid;
        else lo = mid + 1;
    }
    return NULL;
}
static struct meta dir_attrs(const struct node *n)
{
    return (struct meta){.dir = true, .mode = 0700, .mtime = n->changed, .mtime_ns = n->changed_ns,
                         .ctime = n->changed, .ctime_ns = n->changed_ns};
}
static void dir_changed(struct node *n)
{
    struct timespec ts;
    if (!clock_gettime(CLOCK_REALTIME, &ts) && ((uint64_t)ts.tv_sec > n->changed ||
            ((uint64_t)ts.tv_sec == n->changed && (uint32_t)ts.tv_nsec > n->changed_ns))) {
        n->changed = (uint32_t)ts.tv_sec;
        n->changed_ns = (uint32_t)ts.tv_nsec;
    } else if (++n->changed_ns == 1000000000) {
        n->changed_ns = 0;
        n->changed++;
    }
}
static void dir_overlay(const struct node *n, struct meta *m)
{
    if (m->dir && !m->stored_times && (n->changed > m->mtime || (n->changed == m->mtime && n->changed_ns > m->mtime_ns))) {
        m->mtime = n->changed;
        m->mtime_ns = n->changed_ns;
        m->ctime = m->mtime;
        m->ctime_ns = m->mtime_ns;
    }
}
static int flush_dirty(struct server *s)
{
    struct dirty_range *d = &s->dirty;
    if (!d->len) return OK;
    if (d->conflict) return d->error;
    char path[REMOTE_MAX + 1];
    int rc = NAMETOOLONG;
    if (path_of(s, d->node, path)) {
        /* A drain can run on the RPC or eject thread, under dispatch. A
         * lost PATCH response may also have changed the upstream object. */
        readcache_invalidate(s->reads, path);
        rc = patch_guarded(&s->u, path, d->offset, d->data, d->len, d->generation);
    }
    if (!rc) {
        d->node = NULL;
        d->len = 0;
        d->error = 0;
        return OK;
    }
    /* Retain the exact generation and bytes on failure. A retry cannot
     * clobber a newer revision even if the first response was lost. */
    if (rc == EXIST || rc == NOENT || rc == ISDIR || rc == NOTDIR) {
        rc = IO;
        d->conflict = true;
        fputs("okdisk-mount: upstream changed or a prior write receipt was lost; dirty range retained, eject blocked\n", stderr);
    } else if (!d->error) {
        fprintf(stderr, "okdisk-mount: deferred write failed (NFS status %d); dirty range retained\n", rc);
    }
    d->error = rc;
    d->flush_at = clock_gettime_nsec_np(CLOCK_MONOTONIC) + DIRTY_RETRY_NS;
    return rc;
}

static int stat_node_mode(struct server *s, struct node *n, struct meta *m, bool for_read)
{
    if (s->dirty.node == n && flush_dirty(s)) return IO;
    if (!n->parent) { *m = dir_attrs(n); return OK; }
    struct listing l;
    int rc = list_node(s, n->parent, &l);
    if (rc) return rc == NOENT ? STALE : rc;
    const struct meta *entry = find(&l, n->name);
    if (for_read && (l.unverified || (entry && entry->unverified))) rc = IO;
    else if (!entry || entry->dir != n->dir) { retire_node(s, n); rc = STALE; }
    else { *m = *entry; dir_overlay(n, m); }
    listing_free(&l);
    return rc;
}

static int stat_node(struct server *s, struct node *n, struct meta *m)
{
    return stat_node_mode(s, n, m, false);
}

/* XDR fattr3 and post_op_attr. Ownership is for the invoking macOS uid only. */
static void attributes(struct server *s, struct output *o, const struct node *n, const struct meta *m)
{
    put32(o, m->dir ? 2 : 1); put32(o, m->mode);
    put32(o, m->dir ? 2 : 1); put32(o, s->uid); put32(o, s->gid);
    put64(o, m->size); put64(o, m->size);
    put32(o, 0); put32(o, 0); /* specdata */
    put64(o, s->port); put64(o, n->id);
    put32(o, m->atime); put32(o, m->atime_ns);
    put32(o, m->mtime); put32(o, m->mtime_ns);
    put32(o, m->ctime); put32(o, m->ctime_ns);
}
static void post_attr(struct server *s, struct output *o, const struct node *n, const struct meta *m)
{
    put32(o, m != NULL);
    if (m) attributes(s, o, n, m);
}
static void wcc(struct server *s, struct output *o, const struct node *n,
                const struct meta *before, const struct meta *after)
{
    put32(o, before != NULL);
    if (before) {
        put64(o, before->size);
        put32(o, before->mtime); put32(o, before->mtime_ns);
        put32(o, before->ctime); put32(o, before->ctime_ns);
    }
    post_attr(s, o, n, after);
}

static void dir_read(struct server *s, struct output *o, struct input *i, struct node *dir,
                     int rc, bool plus)
{
    uint64_t cookie = get64(i), verifier = get64(i);
    size_t dircount = get32(i), limit = plus ? get32(i) : dircount;
    if (i->bad || i->n) { o->bad = true; return; }
    struct listing l = {0};
    if (!rc && plus && s->dirty.node && s->dirty.node->parent == dir && flush_dirty(s)) rc = IO;
    struct meta dm;
    if (!rc) rc = stat_node(s, dir, &dm);
    if (!rc && !(dm.mode & 0400)) rc = ACCESS;
    if (!rc) rc = list_node(s, dir, &l);
    size_t first = o->n;
    uint64_t stamp = UINT64_C(14695981039346656037);
    for (size_t j = 0; j < l.n; j++) {
        stamp = hash_bytes(stamp, l.v[j].name);
        stamp = (stamp ^ l.v[j].m.dir) * UINT64_C(1099511628211);
    }
    if (!rc) stamp ^= ((uint64_t)dir->changed << 32) | dir->changed_ns;
    if (!rc && cookie && (verifier != stamp || cookie > l.n + 2)) rc = BADCOOKIE;
    if (!rc && limit < 24) rc = TOOSMALL;
    if (!rc) {
        put32(o, OK);
        post_attr(s, o, NULL, NULL);
        put64(o, stamp);
        size_t names = 0, pos = (size_t)cookie;
        struct meta dot = {.dir = true};
        for (; pos < l.n + 2; pos++) {
            const char *name = pos == 0 ? "." : (pos == 1 ? ".." : l.v[pos - 2].name);
            const struct meta *m = pos < 2 ? &dot : &l.v[pos - 2].m;
            size_t base = 24 + padded(strlen(name));
            size_t wire = base + (plus ? (4 + 84 + 4 + 4 + FH_LEN) : 0);
            if (o->n - first + wire + 8 > limit || o->n + wire + 8 > sizeof(o->data) ||
                (plus && names + base > dircount)) {
                if (pos == cookie) rc = TOOSMALL;
                break;
            }
            struct node *n = pos == 0 ? dir : (pos == 1 ? (dir->parent ? dir->parent : dir) :
                                               node_for(s, dir, name, m->dir));
            if (!n) { rc = NOSPC; break; }
            put32(o, 1); put64(o, n->id); opaque(o, name, strlen(name)); put64(o, pos + 1);
            if (plus) {
                struct meta attrs = *m;
                dir_overlay(n, &attrs);
                post_attr(s, o, n, &attrs); put32(o, 1); opaque(o, n->fh, FH_LEN);
            }
            names += base;
        }
        put32(o, 0); put32(o, pos == l.n + 2);
    }
    if (rc) { o->n = first; put32(o, (uint32_t)rc); post_attr(s, o, NULL, NULL); }
    listing_free(&l);
}

static bool xbool(struct input *i)
{
    uint32_t value = get32(i);
    if (value > 1) i->bad = true;
    return value != 0;
}
static uint32_t nanoseconds(struct input *i)
{
    uint32_t ns = get32(i);
    if (ns >= 1000000000) i->bad = true;
    return ns;
}
struct sattr {
    bool mode_set, uid_set, gid_set, size_set;
    uint32_t mode, uid, gid, atime, mtime;
    uint32_t asec, ans, msec, mns;
    uint64_t size;
};
static struct sattr decode_attrs(struct input *i)
{
    struct sattr a = {0};
    if ((a.mode_set = xbool(i))) a.mode = get32(i);
    if ((a.uid_set = xbool(i))) a.uid = get32(i);
    if ((a.gid_set = xbool(i))) a.gid = get32(i);
    if ((a.size_set = xbool(i))) a.size = get64(i);
    a.atime = get32(i);
    if (a.atime == 2) { a.asec = get32(i); a.ans = nanoseconds(i); }
    a.mtime = get32(i);
    if (a.mtime == 2) { a.msec = get32(i); a.mns = nanoseconds(i); }
    if (a.atime > 2 || a.mtime > 2) i->bad = true;
    return a;
}
static int check_attrs(const struct server *s, const struct sattr *a, bool dir, bool creating)
{
    if ((a->uid_set && a->uid != s->uid) || (a->gid_set && a->gid != s->gid)) return PERM;
    if (a->mode_set && (a->mode & ~0777U)) return NOTSUPP;
    if (a->size_set && dir && (!creating || a->size)) return ISDIR;
    if (a->size_set && a->size > FILE_MAX) return FBIG;
    return OK;
}

static long long packed_time(uint32_t how, uint32_t sec, uint32_t ns)
{
    return how == 2 ? (long long)sec * 1000000000LL + ns : how == 1 ? -2 : -1;
}

static void attr_tuple(char out[48], const struct sattr *a, bool mode)
{
    out[0] = 0;
    if ((mode && a->mode_set) || a->atime || a->mtime)
        snprintf(out, 48, "%d:%lld:%lld", mode && a->mode_set ? (int)a->mode : -1,
                 packed_time(a->atime, a->asec, a->ans), packed_time(a->mtime, a->msec, a->mns));
}

static void file_mutation(struct server *s, struct output *o, struct input *i, struct node *n,
                          int rc, uint32_t op)
{
    struct sattr a = {0};
    size_t count = 0, len = 0;
    uint64_t offset = 0;
    const unsigned char *bytes = NULL;
    bool guarded = false;
    uint32_t sec = 0, ns = 0, stable = WRITE_FILE_SYNC;
    if (op == 2) {
        a = decode_attrs(i);
        if ((guarded = xbool(i))) { sec = get32(i); ns = nanoseconds(i); }
    } else {
        offset = get64(i);
        count = get32(i);
        if (op == 7) {
            stable = get32(i);
            bytes = blob(i, &len, IN_MAX);
            if (stable > WRITE_FILE_SYNC || len != count) i->bad = true;
        }
    }
    if (i->bad || i->n) { o->bad = true; return; }
    struct meta before, after;
    const struct meta *pre = NULL, *post = NULL;
    if (!rc && n->dir && op != 2) rc = op == 7 ? ISDIR : IO;
    if (!rc && op == 7) {
        /* The authenticated owner may be flushing an fd opened at CREATE,
         * including CREATE 0444. ACCESS still denies a new writable open. */
        if (count > WRITE_MAX) count = WRITE_MAX; /* legal short WRITE */
        if (offset > FILE_MAX || count > FILE_MAX - offset) rc = FBIG;
    }
    bool buffer = !rc && op == 7 && stable == WRITE_UNSTABLE && count && !s->write_through;
    struct dirty_range *d = &s->dirty;
    if (buffer && d->node == n && offset != d->offset + d->len) buffer = false;
    if (buffer && d->node == n && !d->error && count <= DIRTY_MAX - d->len && offset + count <= d->limit)
        goto buffered;
    /* COMMIT may flush the entire file, including for a partial or a
     * count-zero (through EOF) request. Never commit another file instead.
     * Stable WRITE and SETATTR are barriers before any new mutation. */
    if (!rc && (op != 21 || d->node == n)) rc = flush_dirty(s);
    if (!rc && !(rc = stat_node(s, n, &before))) pre = &before;
    if (!rc && buffer && before.has_generation && before.generation &&
        before.size <= before.guarded_write_limit &&
        offset + count <= before.guarded_write_limit) {
        d->node = n;
        d->generation = before.generation;
        d->limit = before.guarded_write_limit;
        d->offset = offset;
        goto buffered;
    }
    if (!rc && guarded && (sec != before.ctime || ns != before.ctime_ns)) rc = NOTSYNC;
    char attrs[48] = "";
    if (!rc && op == 2) {
        rc = check_attrs(s, &a, n->dir, false);
        attr_tuple(attrs, &a, true);
        /* Root is the synthetic, private export, not a logical entry. An
         * implied folder has no entry revision to use for a guarded change. */
        if (!rc && (attrs[0] || a.size_set) && (!n->parent || (guarded && !before.generation))) rc = NOTSUPP;
    }
    if (!rc && ((op == 7 && count) || (op == 2 && (a.size_set || attrs[0])))) {
        char path[REMOTE_MAX + 1];
        if (!path_of(s, n, path)) rc = NAMETOOLONG;
        else {
            readcache_invalidate(s->reads, path);
            if (op == 7 || (!guarded && !attrs[0]))
                rc = patch_file(&s->u, path, op == 7 ? offset : a.size, bytes, count);
            else rc = set_attrs(&s->u, path, n->dir, attrs, a.size_set, a.size, guarded ? before.generation : 0);
        }
        if (rc == NOENT || rc == ISDIR) { retire_node(s, n); rc = STALE; }
        /* Omit post attrs if the fresh browse fails; never mask an already
         * committed operation, and never return its pre-write attrs as fresh. */
        if (!rc && !stat_node(s, n, &after)) post = &after;
    } else if (!rc) post = pre;
    if (op == 21 && rc != STALE && rc != BADHANDLE && rc != SERVERFAULT && rc != OK) rc = IO;
    put32(o, (uint32_t)rc);
    wcc(s, o, n, pre, post);
    if (!rc && op == 7) { put32(o, (uint32_t)count); put32(o, WRITE_FILE_SYNC); }
    if (!rc && op != 2) put(o, s->writeverf, sizeof(s->writeverf));
    return;

buffered:
    memcpy(d->data + d->len, bytes, count);
    d->len += count;
    d->flush_at = clock_gettime_nsec_np(CLOCK_MONOTONIC) + DIRTY_IDLE_NS;
    put32(o, OK);
    /* Omit unknown post-op attributes: never return the old size/mtime as
     * current. Observers (including a LOOKUP or READDIRPLUS) drain first. */
    wcc(s, o, n, pre, NULL);
    put32(o, (uint32_t)count);
    put32(o, WRITE_UNSTABLE);
    put(o, s->writeverf, sizeof(s->writeverf));
}

static int mut_name(struct input *i, char name[NAME_MAX_NFS + 1])
{
    size_t n;
    const unsigned char *p = blob(i, &n, IN_MAX);
    if (!p || memchr(p, 0, n)) { i->bad = true; return INVAL; }
    if (n > NAME_MAX_NFS) return NAMETOOLONG;
    memcpy(name, p, n);
    name[n] = 0;
    return valid_name(name) ? OK : INVAL;
}
static int child_path(struct server *s, const struct node *dir, const char *name, char *path)
{
    if (!dir->dir) return NOTDIR;
    if (!path_of(s, dir, path)) return NAMETOOLONG;
    size_t len = strlen(path), n = strlen(name);
    if (len + (len != 0) + n > REMOTE_MAX) return NAMETOOLONG;
    if (!len && *name == '-') return INVAL;
    if (len) path[len++] = '/';
    memcpy(path + len, name, n + 1);
    return OK;
}

static void namespace_mutation(struct server *s, struct output *o, struct input *i, struct node *dir,
                               int rc, uint32_t op)
{
    char name[NAME_MAX_NFS + 1], new_name[NAME_MAX_NFS + 1];
    char path[REMOTE_MAX + 1], new_path[REMOTE_MAX + 1];
    struct node *to = NULL;
    bool create = op == 8 || op == 9;
    const unsigned char *exclusive = NULL;
    struct sattr a = {0};
    uint32_t how = 0;
    int name_rc = mut_name(i, name), to_rc = OK;
    if (create) {
        if (op == 8) how = get32(i);
        if (how == 2) exclusive = take(i, 8);
        else if (how <= 1) a = decode_attrs(i);
        else i->bad = true;
    } else if (op == 14) {
        to = from_handle(s, i, &to_rc);
        int name2_rc = mut_name(i, new_name);
        if (!to_rc) to_rc = name2_rc;
    }
    if (i->bad || i->n) { o->bad = true; return; }
    if (!rc) rc = name_rc;
    if (!rc) rc = to_rc;
    if (!rc) rc = child_path(s, dir, name, path);
    if (!rc && to) rc = child_path(s, to, new_name, new_path);
    if (!rc && create) rc = check_attrs(s, &a, op == 9, true);
    /* Includes directory renames and unchecked CREATE+resize. */
    if (!rc && flush_dirty(s)) rc = IO;
    struct listing l = {0}, l2 = {0};
    struct meta before, before2, after, after2, child_attrs;
    const struct meta *pre = NULL, *pre2 = NULL, *post = NULL, *post2 = NULL, *attr = NULL;
    const struct meta *src = NULL, *dst = NULL;
    struct node *child = NULL;
    if (!rc && !(rc = list_node(s, dir, &l))) {
        rc = stat_node(s, dir, &before);
        if (!rc) {
            pre = &before;
            if ((before.mode & 0300) != 0300) rc = ACCESS;
        }
        src = find(&l, name);
        if (!rc && to && (dir == to || !(rc = list_node(s, to, &l2)))) {
            if (to == dir) before2 = before;
            else rc = stat_node(s, to, &before2);
            if (!rc) {
                pre2 = &before2;
                if ((before2.mode & 0300) != 0300) rc = ACCESS;
                dst = find(dir == to ? &l : &l2, new_name);
            }
        }
    }
    if (!rc) {
        /* Evict before attempting a mutation, including an uncertain commit. */
        readcache_invalidate(s->reads, path);
        if (to) readcache_invalidate(s->reads, new_path);
    }
    bool changed = false;
    if (!rc && create) {
        char attrs[48];
        attr_tuple(attrs, &a, true);
        bool replayed = false;
        uint64_t gen = 0;
        if (op == 9) {
            rc = src ? EXIST : change_folder(&s->u, path, true, attrs);
            changed = !rc;
        } else if (src && (src->dir || how == 1)) rc = EXIST;
        else if (!src || how == 2) {
            rc = create_file(&s->u, path, a.size, exclusive, attrs, &replayed, &gen);
            changed = !rc && !replayed;
        }
        if (op == 8 && how == 0 && !changed && (rc == OK || rc == EXIST)) {
            /* Stock nonexclusive CREATE with no size is open-if-present,
             * never PUT-overwrite. A conditional collision needs fresh type. */
            if (rc == EXIST) {
                listing_free(&l);
                rc = list_node(s, dir, &l);
                src = rc ? NULL : find(&l, name);
                if (!rc && (!src || src->dir)) rc = EXIST;
            }
            /* Open-if-present does not chmod an existing file. Any requested
             * times and size apply together, against the observed entry. */
            attr_tuple(attrs, &a, false);
            if (!rc && a.size_set && !(src->mode & 0200)) rc = ACCESS;
            if (!rc && (attrs[0] || a.size_set))
                rc = set_attrs(&s->u, path, false, attrs, a.size_set, a.size, src->generation);
        }
        if (!rc) {
            if (changed) {
                retire_node(s, find_node(s, dir, name, false));
                retire_node(s, find_node(s, dir, name, true));
            }
            child = node_for(s, dir, name, op == 9);
            if (child && !stat_node(s, child, &child_attrs)) attr = &child_attrs;
            if (child && child->dead) child = NULL;
            /* The server returns the current generation of the same live
             * creation, even after writes. Reject a receipt that no longer
             * matches fresh metadata. */
            if (replayed && (!attr || !gen || gen != attr->generation)) rc = attr ? EXIST : IO;
        }
    } else if (!rc && !src) rc = NOENT;
    else if (!rc && op == 14) {
        bool same = dir == to && !strcmp(name, new_name);
        if (!same && dst && src->dir != dst->dir) rc = src->dir ? NOTDIR : ISDIR;
        struct node *moved = find_node(s, dir, name, src->dir);
        for (struct node *p = to; !rc && !same && moved && p; p = p->parent)
            if (p == moved) rc = INVAL;
        if (!rc && !same) {
            rc = move_path(&s->u, path, new_path);
            if (!rc) {
                changed = true;
                retire_node(s, find_node(s, to, new_name, false));
                retire_node(s, find_node(s, to, new_name, true));
                if (moved) { relink_node(s, moved, to, new_name); if (moved->dir) dir_changed(moved); }
            }
        }
    } else if (!rc) {
        if (op == 12 && src->dir) rc = ISDIR;
        else if (op == 13 && !src->dir) rc = NOTDIR;
        else if (op == 13) rc = change_folder(&s->u, path, false, NULL);
        else rc = delete_file(&s->u, path);
        if (!rc) { changed = true; retire_node(s, find_node(s, dir, name, src->dir)); }
    }
    if (changed) { dir_changed(dir); if (to && to != dir) dir_changed(to); }
    if ((!rc || changed) && pre && !stat_node(s, dir, &after)) post = &after;
    if (!rc && pre2 && !stat_node(s, to, &after2)) post2 = &after2;
    put32(o, (uint32_t)rc);
    if (!rc && create) {
        put32(o, child != NULL);
        if (child) opaque(o, child->fh, FH_LEN);
        post_attr(s, o, child, attr);
    }
    wcc(s, o, dir, pre, post);
    if (op == 14) wcc(s, o, to, pre2, post2);
    listing_free(&l2);
    listing_free(&l);
}

static void nfs(struct server *s, struct output *o, struct input *i, uint32_t op)
{
    int rc = OK;
    struct node *n = from_handle(s, i, &rc);
    struct meta m;
    switch (op) {
    case 2: case 7: case 21:
        file_mutation(s, o, i, n, rc, op);
        return;
    case 8: case 9: case 12: case 13: case 14:
        namespace_mutation(s, o, i, n, rc, op);
        return;
    case 10: case 11: case 15: /* SYMLINK, MKNOD, LINK are not exported */
        put32(o, NOTSUPP);
        if (op == 15) post_attr(s, o, NULL, NULL);
        wcc(s, o, NULL, NULL, NULL);
        return;
    case 1: /* GETATTR */
    case 4: { /* ACCESS */
        uint32_t mask = op == 4 ? get32(i) : 0;
        if (i->bad || i->n) { o->bad = true; return; }
        if (!rc) rc = stat_node(s, n, &m);
        put32(o, (uint32_t)rc);
        if (op == 1) { if (!rc) attributes(s, o, n, &m); }
        else {
            post_attr(s, o, n, rc ? NULL : &m);
            if (!rc) {
                uint32_t allowed = (m.mode & 0400) ? 0x01 : 0; /* READ */
                if (m.dir) {
                    if (m.mode & 0100) allowed |= 0x02; /* LOOKUP */
                    if ((m.mode & 0300) == 0300) allowed |= 0x1c; /* MODIFY, EXTEND, DELETE */
                } else {
                    if (m.mode & 0200) allowed |= 0x0c; /* MODIFY, EXTEND */
                    if (m.mode & 0100) allowed |= 0x20; /* EXECUTE */
                }
                put32(o, mask & allowed);
            }
        }
        return;
    }
    case 3: { /* LOOKUP */
        char name[NAME_MAX_NFS + 1];
        if (!text(i, name, sizeof(name)) || i->n) { o->bad = true; return; }
        struct node *child = NULL;
        struct listing l = {0};
        if (!rc && !n->dir) rc = NOTDIR;
        if (!rc) rc = stat_node(s, n, &m);
        if (!rc && !(m.mode & 0100)) rc = ACCESS;
        if (!rc) {
            if (!strcmp(name, ".") || !strcmp(name, "..")) {
                child = !strcmp(name, "..") && n->parent ? n->parent : n;
                rc = stat_node(s, child, &m);
            } else if (!valid_name(name)) rc = INVAL;
            else {
                if (s->dirty.node && s->dirty.node->parent == n &&
                    !strcmp(s->dirty.node->name, name) && flush_dirty(s)) rc = IO;
                if (!rc) rc = list_node(s, n, &l);
                if (!rc) {
                    const struct meta *found = find(&l, name);
                    if (!found) rc = NOENT;
                    else {
                        m = *found;
                        child = node_for(s, n, name, m.dir);
                        if (!child) rc = NOSPC;
                        else dir_overlay(child, &m);
                    }
                }
            }
        }
        listing_free(&l);
        put32(o, (uint32_t)rc);
        if (!rc) { opaque(o, child->fh, FH_LEN); post_attr(s, o, child, &m); }
        post_attr(s, o, NULL, NULL); /* directory attrs unavailable for this request */
        return;
    }
    case 6: { /* READ */
        uint64_t off = get64(i);
        size_t count = get32(i);
        if (i->bad || i->n) { o->bad = true; return; }
        char path[REMOTE_MAX + 1];
        if (!rc && n->dir) rc = ISDIR;
        if (!rc && !path_of(s, n, path)) rc = NAMETOOLONG;
        if (!rc) {
            rc = stat_node_mode(s, n, &m, true);
            if (rc) readcache_invalidate(s->reads, path);
        }
        unsigned char bytes[READ_MAX];
        if (!rc && !(m.mode & 0400)) rc = ACCESS;
        if (!rc) {
            if (count > READ_MAX) count = READ_MAX;
            if (off >= m.size) count = 0;
            else if (count > m.size - off) count = (size_t)(m.size - off);
            rc = readcache_read(s->reads, &s->u, path, &m, off, count, bytes);
        }
        put32(o, (uint32_t)rc);
        post_attr(s, o, n, rc ? NULL : &m);
        if (!rc) { put32(o, (uint32_t)count); put32(o, off >= m.size || count == m.size - off); opaque(o, bytes, count); }
        return;
    }
    case 18: { /* FSSTAT: capacity is for the replicated dir, not the exported subtree. */
        if (i->bad || i->n) { o->bad = true; return; }
        const struct meta *attr = NULL;
        struct capacity cap;
        if (!rc) {
            rc = stat_node(s, n, &m);
            if (!rc) { attr = &m; rc = upstream_capacity(&s->u, &cap); }
        }
        put32(o, (uint32_t)rc);
        post_attr(s, o, n, attr);
        if (!rc) {
            put64(o, cap.total_bytes); put64(o, cap.free_bytes); put64(o, cap.available_bytes);
            put64(o, cap.total_files); put64(o, cap.free_files); put64(o, cap.available_files);
            put32(o, 0); /* no invariance promise, no local stale-capacity cache */
        }
        return;
    }
    case 16: case 17:
        dir_read(s, o, i, n, rc, op == 17);
        return;
    default:
        if (i->bad || i->n) { o->bad = true; return; }
        break;
    }
    if (op == 5 && !rc) rc = INVAL; /* no symlinks */
    put32(o, (uint32_t)rc);
    /* The macOS kernel's mount metadata calls can use the synthetic root attributes. */
    bool root_attr = !rc && (op == 19 || op == 20) && !n->parent;
    if (root_attr) m = dir_attrs(n);
    post_attr(s, o, n, root_attr ? &m : NULL);
    if (rc) return;
    switch (op) {
    case 19: /* FSINFO */
        put32(o, READ_MAX); put32(o, READ_MAX); put32(o, 4096);
        put32(o, WRITE_MAX); put32(o, WRITE_MAX); put32(o, 4096);
        put32(o, READ_MAX); put64(o, FILE_MAX);
        put32(o, 0); put32(o, 1); /* time granularity */
        put32(o, 8); /* homogeneous */
        break;
    case 20: /* PATHCONF */
        put32(o, 1); put32(o, NAME_MAX_NFS);
        put32(o, 1); put32(o, 1); put32(o, 0); put32(o, 1);
        break;
    }
}

static void accepted(struct output *o, uint32_t code)
{
    put32(o, 0); put32(o, 0); put32(o, 0); put32(o, code);
}
static bool replayable(uint32_t op)
{
    return op == 2 || op == 7 || op == 8 || op == 9 || (op >= 12 && op <= 14);
}
static uint64_t replay_clock(void)
{
    struct timespec ts;
    return clock_gettime(CLOCK_MONOTONIC, &ts) ? UINT64_MAX : (uint64_t)ts.tv_sec;
}

static void rpc(struct server *s, struct output *o, const unsigned char *data, size_t len)
{
    struct input i = {data, len, false};
    uint32_t xid = get32(&i), type = get32(&i), rpcvers = get32(&i);
    if (i.bad || type != 0) return;
    put32(o, xid); put32(o, 1); /* REPLY */
    if (rpcvers != 2) {
        put32(o, 1); put32(o, 0); put32(o, 2); put32(o, 2); /* denied RPC_MISMATCH */
        return;
    }
    uint32_t prog = get32(&i), vers = get32(&i), op = get32(&i), flav = get32(&i);
    size_t credlen, verflen;
    const unsigned char *cred = blob(&i, &credlen, 400);
    uint32_t verf_flav = get32(&i);
    blob(&i, &verflen, 400);
    if (i.bad) { accepted(o, 4); return; } /* GARBAGE_ARGS */
    if (atomic_load(&s->mount_state) == NO_RPC) atomic_store(&s->mount_state, RPC_SEEN);
    bool is_mnt = prog == MOUNT_PROG && vers == 3 && op == 1;
    bool authed = false, kernel_mount = false;
    uint32_t uid = UINT32_MAX, groups = UINT32_MAX;
    if (flav == AUTH_SYS) {
        struct input a = {cred, credlen, false};
        size_t hostlen;
        get32(&a); blob(&a, &hostlen, 255);
        uid = get32(&a);
        get32(&a);
        groups = get32(&a);
        if (!a.bad && groups <= 16 && a.n == groups * 4U) {
            authed = uid == s->uid;
            kernel_mount = uid == 0;
        }
    }
    /* Darwin sends bootstrap MOUNT and root metadata as AUTH_SYS uid 0 even
     * when mounted by a normal user. Keep that identity root-handle-only for
     * metadata (including FSSTAT); it cannot list, read or write. */
    if (!authed && kernel_mount && vers == 3) {
        if (prog == MOUNT_PROG && (op == 1 || op == 3)) authed = true;
        if (prog == NFS_PROG && (op == 1 || op == 18 || op == 19 || op == 20)) {
            struct input h = i;
            int err;
            authed = from_handle(s, &h, &err) == s->nodes[0] && !h.n;
        }
    }
    if (verf_flav || verflen || (op && !authed)) {
        if (is_mnt && atomic_load(&s->mount_state) < MNT_DENIED) {
            fprintf(stderr, "okdisk-mount: MOUNT auth rejected (flavor %u, uid %u, groups %u, verifier %u/%zu)\n",
                    flav, uid, groups, verf_flav, verflen);
            atomic_store(&s->mount_state, MNT_DENIED);
        }
        if (prog == NFS_PROG && atomic_load(&s->mount_state) == MNT_OK && !s->reported_nfs_denial) {
            fprintf(stderr, "okdisk-mount: NFS AUTH_SYS credential rejected (operation %u, flavor %u, uid %u)\n",
                    op, flav, uid);
            s->reported_nfs_denial = true;
        }
        put32(o, 1); put32(o, 1); put32(o, 1); /* denied AUTH_ERROR/AUTH_BADCRED */
        return;
    }
    if (prog != MOUNT_PROG && prog != NFS_PROG) { accepted(o, 1); return; }
    if (vers != 3) { accepted(o, 2); put32(o, 3); put32(o, 3); return; }
    if ((prog == NFS_PROG && op > 21) || (prog == MOUNT_PROG && op > 5)) { accepted(o, 3); return; }
    if (op == 0) { accepted(o, i.n ? 4 : 0); return; }
    uint64_t now = UINT64_MAX;
    unsigned char digest[CC_SHA256_DIGEST_LENGTH];
    if (prog == NFS_PROG && replayable(op) && (now = replay_clock()) != UINT64_MAX) {
        CC_SHA256(data, (CC_LONG)len, digest);
        for (size_t j = 0; j < REPLAY_MAX; j++) {
            const struct duplicate *r = &s->recent[j];
            if (r->expiry > now && !memcmp(digest, r->digest, sizeof(digest))) {
                o->n = 0;
                put(o, r->reply, r->bytes);
                return;
            }
        }
    }
    accepted(o, 0);
    if (prog == MOUNT_PROG) {
        if (op == 1 || op == 3) { /* MNT, UMNT */
            char path[1025];
            if (!text(&i, path, sizeof(path)) || i.n) o->bad = true;
            else if (op == 1) {
                int rc = ACCESS;
                if (!atomic_load(&s->sealed) && strlen(path) == strlen(s->export) && same_secret(path, s->export, strlen(path))) {
                    struct listing l;
                    rc = browse(&s->u, s->u.root, &l);
                    listing_free(&l);
                    /* MOUNT has no NOTDIR; preserve only defined errors. */
                    if (rc != NOENT && rc != ACCESS && rc != OK) rc = IO;
                    atomic_store(&s->mount_state, rc ? MNT_FAILED : MNT_OK);
                } else if (atomic_load(&s->mount_state) < MNT_DENIED) {
                    fprintf(stderr, "okdisk-mount: MOUNT export path mismatch (length %zu, leading slash %d)\n", strlen(path), path[0] == '/');
                    atomic_store(&s->mount_state, MNT_DENIED);
                }
                put32(o, (uint32_t)rc);
                if (!rc) { opaque(o, s->nodes[0]->fh, FH_LEN); put32(o, 1); put32(o, AUTH_SYS); }
            }
        } else if (i.n) o->bad = true;
        else if (op != 4) put32(o, 0); /* DUMP/EXPORT: never disclose export name */
    } else nfs(s, o, &i, op);
    if (o->bad) { o->bad = false; o->n = 8; accepted(o, 4); }
    else if (now != UINT64_MAX && o->n >= 28 && o->n <= REPLY_MAX) {
        struct input status = {o->data + 24, o->n - 24, false};
        if (get32(&status) == OK) {
            struct duplicate *r = &s->recent[s->recent_next++ % REPLAY_MAX];
            r->expiry = now + REPLAY_SECONDS;
            r->bytes = o->n;
            memcpy(r->digest, digest, sizeof(digest));
            memcpy(r->reply, o->data, o->n);
        }
    }
}

struct conn {
    int fd;
    unsigned char *data;
    size_t used, part, got;
    unsigned char mark[4];
    bool last;
};
static void conn_close(struct conn *c)
{
    if (c->fd >= 0) close(c->fd);
    free(c->data);
    *c = (struct conn){.fd = -1};
}
static bool send_all(int fd, const void *ptr, size_t len)
{
    const unsigned char *p = ptr;
    while (len) {
        ssize_t n = send(fd, p, len, 0);
        if (n < 0 && errno == EINTR) continue;
        if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) {
            struct pollfd f = {fd, POLLOUT, 0};
            if (poll(&f, 1, 500) > 0 && (f.revents & POLLOUT)) continue;
        }
        if (n <= 0) return false;
        p += n; len -= (size_t)n;
    }
    return true;
}
static bool handle_conn(struct server *s, struct conn *c)
{
    /* One complete RPC per dispatch so one socket cannot starve the listener. */
    for (unsigned step = 0; step < 64; step++) {
        bool marker = c->got < 4;
        ssize_t n = marker ? recv(c->fd, c->mark + c->got, 4 - c->got, 0) :
                             recv(c->fd, c->data + c->used, c->part, 0);
        if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR)) return true;
        if (n <= 0) return false;
        if (marker) {
            c->got += (size_t)n;
            if (c->got < 4) continue;
            uint32_t m;
            memcpy(&m, c->mark, 4);
            m = ntohl(m);
            c->last = (m & 0x80000000U) != 0;
            c->part = m & 0x7fffffffU;
            if (!c->part || c->part > IN_MAX - c->used) return false;
        } else {
            c->part -= (size_t)n;
            c->used += (size_t)n;
            if (c->part) continue;
            c->got = 0;
            if (!c->last) continue;
            struct output o = {.n = 0, .bad = false};
            pthread_mutex_lock(&s->dispatch);
            rpc(s, &o, c->data, c->used);
            pthread_mutex_unlock(&s->dispatch);
            c->used = 0;
            uint32_t m = htonl(0x80000000U | (uint32_t)o.n);
            return o.n && send_all(c->fd, &m, 4) && send_all(c->fd, o.data, o.n);
        }
    }
    return true;
}

static int configure_socket(int fd)
{
    int on = 1;
    return (fcntl(fd, F_SETFD, FD_CLOEXEC) == -1 || fcntl(fd, F_SETFL, O_NONBLOCK) == -1 ||
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &on, sizeof(on)) == -1) ? -1 : 0;
}
static void *serve(void *arg)
{
    struct server *s = arg;
    struct conn clients[CONN_MAX];
    for (size_t j = 0; j < CONN_MAX; j++) clients[j] = (struct conn){.fd = -1};
    while (!atomic_load(&s->stop)) {
        struct pollfd p[CONN_MAX + 1] = {{s->listener, POLLIN, 0}};
        for (size_t j = 0; j < CONN_MAX; j++) p[j + 1] = (struct pollfd){clients[j].fd, POLLIN, 0};
        pthread_mutex_lock(&s->dispatch);
        bool dirty = s->dirty.len && !s->dirty.conflict;
        if (dirty && clock_gettime_nsec_np(CLOCK_MONOTONIC) >= s->dirty.flush_at)
            (void)flush_dirty(s);
        pthread_mutex_unlock(&s->dispatch);
        int rc = poll(p, CONN_MAX + 1, dirty ? 25 : 200);
        if (rc < 0 && errno == EINTR) continue;
        if (rc < 0 || (p[0].revents & (POLLERR | POLLHUP | POLLNVAL))) {
            atomic_store(&s->error, rc < 0 ? errno : EIO);
            break;
        }
        for (size_t j = 0; j < CONN_MAX; j++) {
            if (atomic_load(&s->stop)) break;
            if ((p[j + 1].revents & POLLIN) && handle_conn(s, &clients[j])) continue;
            if (p[j + 1].revents) conn_close(&clients[j]);
        }
        if (p[0].revents & POLLIN) {
            int fd = accept(s->listener, NULL, NULL);
            if (fd >= 0) {
                size_t j = 0;
                while (j < CONN_MAX && clients[j].fd >= 0) j++;
                if (j < CONN_MAX && configure_socket(fd) == 0) {
                    clients[j].data = malloc(IN_MAX);
                    if (clients[j].data) { clients[j].fd = fd; continue; }
                }
                close(fd);
            }
        }
    }
    for (size_t j = 0; j < CONN_MAX; j++) conn_close(&clients[j]);
    return NULL;
}

struct server *server_start_named(const struct upstream *u, uid_t uid, gid_t gid, const char *label)
{
    if (label && !volume_name_valid(label)) { errno = EINVAL; return NULL; }
    struct server *s = calloc(1, sizeof(*s));
    if (!s) return NULL;
    int err = pthread_mutex_init(&s->dispatch, NULL);
    if (err) { free(s); errno = err; return NULL; }
    s->u = *u;
    s->uid = uid;
    s->gid = gid;
    atomic_init(&s->stop, false);
    atomic_init(&s->error, 0);
    atomic_init(&s->mount_state, NO_RPC);
    atomic_init(&s->sealed, false);
    s->listener = -1;
    unsigned char secret[16];
    arc4random_buf(secret, sizeof(secret));
    arc4random_buf(s->writeverf, sizeof(s->writeverf));
    s->export[0] = '/';
    for (size_t j = 0; j < sizeof(secret); j++) snprintf(s->export + 1 + 2 * j, 3, "%02x", secret[j]);
    if (label) snprintf(s->export + 33, sizeof(s->export) - 33, "/%s", label);
    if (!node_for(s, NULL, "", true)) { errno = ENOMEM; goto fail; }
    s->listener = socket(AF_INET, SOCK_STREAM, 0);
    if (s->listener < 0 || configure_socket(s->listener) < 0) goto fail;
    struct sockaddr_in addr = {.sin_len = sizeof(addr), .sin_family = AF_INET,
                               .sin_addr = {.s_addr = htonl(INADDR_LOOPBACK)}};
    if (bind(s->listener, (struct sockaddr *)&addr, sizeof(addr)) || listen(s->listener, CONN_MAX)) goto fail;
    socklen_t len = sizeof(addr);
    if (getsockname(s->listener, (struct sockaddr *)&addr, &len)) goto fail;
    s->port = ntohs(addr.sin_port);
    s->reads = readcache_new();
    err = pthread_create(&s->thread, NULL, serve, s);
    if (err) { errno = err; goto fail; }
    return s;
fail:;
    int saved = errno;
    if (s->listener >= 0) close(s->listener);
    if (s->used) free(s->nodes[0]);
    readcache_free(s->reads);
    pthread_mutex_destroy(&s->dispatch);
    free(s);
    errno = saved;
    return NULL;
}
struct server *server_start(const struct upstream *u, uid_t uid, gid_t gid)
{
    return server_start_named(u, uid, gid, NULL);
}
unsigned server_port(const struct server *s) { return s->port; }
const char *server_export(const struct server *s) { return s->export; }
int server_error(const struct server *s) { return atomic_load(&s->error); }
enum mount_rpc_state server_mount_state(const struct server *s) { return atomic_load(&s->mount_state); }
void server_seal_export(struct server *s) { atomic_store(&s->sealed, true); }
int server_drain(struct server *s)
{
    pthread_mutex_lock(&s->dispatch);
    s->write_through = true;
    int rc = flush_dirty(s);
    pthread_mutex_unlock(&s->dispatch);
    return rc == OK ? 0 : rc == NOSPC ? ENOSPC : rc == ROFS ? EROFS : EIO;
}
void server_resume_writes(struct server *s)
{
    pthread_mutex_lock(&s->dispatch);
    s->write_through = false;
    pthread_mutex_unlock(&s->dispatch);
}
int server_stop(struct server *s)
{
    int err = server_drain(s);
    if (err) return err;
    atomic_store(&s->stop, true);
    pthread_join(s->thread, NULL);
    readcache_free(s->reads);
    close(s->listener);
    for (size_t j = 0; j < s->used; j++) free(s->nodes[j]);
    pthread_mutex_destroy(&s->dispatch);
    free(s);
    return 0;
}
