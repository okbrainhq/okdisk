#include "engine.h"
#include "http.h"

#include <errno.h>
#include <fcntl.h>
#include <inttypes.h>
#include <limits.h>
#include <pthread.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define HANDLE_MAX 256
#define DIR_CACHE_MAX 64
#define DIR_MEMORY_MAX (32u * 1024 * 1024)
#define DIR_TTL_NS UINT64_C(1000000000)
#define READ_BLOCK (256u * 1024)
#define READ_SLOTS 16
#define WRITE_CHUNK (4u * 1024 * 1024)

struct snapshot {
    struct okfs_listing list;
    unsigned refs;
    size_t bytes;
};
struct cached_dir {
    char path[OKFS_PATH_MAX + 1];
    uint64_t expires, use;
    struct snapshot *snap;
};
struct span {
    unsigned char *bytes;
    char path[OKFS_PATH_MAX + 1], sha[65];
    uint64_t generation, size, base, use;
};
struct handle {
    okfs_handle id;
    char path[OKFS_PATH_MAX + 1];
    struct okfs_meta m, parent;
    struct snapshot *snapshot; /* non-NULL for a directory; immutable across pages */
    int flags, write_error;
    bool stale, refresh_attrs, unknown_dir_attrs;
};
struct okfs {
    struct okfs_http http;
    pthread_mutex_t lock;
    uid_t uid;
    gid_t gid;
    bool drained;
    okfs_handle sequence;
    uint64_t lru;
    size_t dir_bytes;
    struct cached_dir dirs[DIR_CACHE_MAX];
    struct handle handles[HANDLE_MAX];
    struct span blocks[READ_SLOTS];
};

static int enter(okfs *e, bool allow_drained)
{
    if (!e) return EINVAL;
    int rc = pthread_mutex_lock(&e->lock);
    if (rc) return rc;
    if (e->drained && !allow_drained) {
        pthread_mutex_unlock(&e->lock);
        return EBUSY;
    }
    return 0;
}

static uint64_t ns_now(void)
{
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts)) return 0;
    return (uint64_t)ts.tv_sec * UINT64_C(1000000000) + (uint64_t)ts.tv_nsec;
}

static struct okfs_meta root_meta(void)
{
    return (struct okfs_meta){.dir = true, .mode = 0700};
}

static int remote_path(const okfs *e, const char *path, char out[OKFS_PATH_MAX + 1])
{
    if (!path || *path != '/') return EINVAL;
    size_t len = strnlen(path, OKFS_PATH_MAX + 2), root = strlen(e->http.root);
    if (len == 1) { memcpy(out, e->http.root, root + 1); return 0; }
    if (len - 1 + root + !!root > OKFS_PATH_MAX) return ENAMETOOLONG;
    for (const char *p = path + 1;;) {
        const char *sep = strchr(p, '/');
        size_t n = sep ? (size_t)(sep - p) : strlen(p);
        if (n > OKFS_NAME_MAX) return ENAMETOOLONG;
        char name[OKFS_NAME_MAX + 1];
        memcpy(name, p, n);
        name[n] = 0;
        if (!okfs_valid_name(name) || (!root && p == path + 1 && *name == '-')) return EINVAL;
        if (!sep) break;
        p = sep + 1;
    }
    if (root) { memcpy(out, e->http.root, root); memcpy(out + root, path, len + 1); }
    else memcpy(out, path + 1, len);
    return 0;
}

static const char *parent_of(const char *path, char parent[OKFS_PATH_MAX + 1])
{
    const char *slash = strrchr(path, '/');
    size_t n = slash ? (size_t)(slash - path) : 0;
    memcpy(parent, path, n);
    parent[n] = 0;
    return slash ? slash + 1 : path;
}

static bool within(const char *path, const char *prefix)
{
    size_t n = strlen(prefix);
    return !n || (!strncmp(path, prefix, n) && (!path[n] || path[n] == '/'));
}

static void unsnap(okfs *e, struct snapshot *s)
{
    if (!s || --s->refs) return;
    e->dir_bytes -= s->bytes;
    okfs_listing_free(&s->list);
    free(s);
}

static void evict(okfs *e, struct cached_dir *d)
{
    unsnap(e, d->snap);
    d->snap = NULL;
}

static struct cached_dir *oldest_dir(okfs *e, bool occupied_only)
{
    struct cached_dir *old = NULL;
    for (size_t i = 0; i < DIR_CACHE_MAX; ++i) {
        struct cached_dir *d = &e->dirs[i];
        if (!d->snap) {
            if (!occupied_only) return d;
        } else if (!old || d->use < old->use) old = d;
    }
    return old;
}

static struct cached_dir *get_cached(okfs *e, const char *path)
{
    uint64_t now = ns_now();
    for (size_t i = 0; i < DIR_CACHE_MAX; ++i) {
        struct cached_dir *d = &e->dirs[i];
        if (!d->snap || strcmp(path, d->path)) continue;
        if (!now || now >= d->expires) { evict(e, d); return NULL; }
        d->use = ++e->lru;
        return d;
    }
    return NULL;
}

static int directory(okfs *e, const char *path, bool fresh, struct snapshot **out)
{
    struct cached_dir *d = get_cached(e, path);
    if (d && !fresh) { *out = d->snap; return 0; }
    if (d) evict(e, d);
    struct okfs_listing list;
    int err = okfs_http_browse(&e->http, path, &list);
    if (err) return err;
    size_t bytes = sizeof(struct snapshot) + list.n * sizeof(*list.v);
    for (size_t i = 0; i < list.n; ++i) bytes += strlen(list.v[i].name) + 1;
    while (bytes > DIR_MEMORY_MAX - e->dir_bytes && (d = oldest_dir(e, true))) evict(e, d);
    if (bytes > DIR_MEMORY_MAX - e->dir_bytes) err = ENOMEM;
    struct snapshot *s = err ? NULL : malloc(sizeof(*s));
    if (!s) { okfs_listing_free(&list); return ENOMEM; }
    *s = (struct snapshot){.list = list, .refs = 1, .bytes = bytes};
    d = oldest_dir(e, false);
    evict(e, d);
    strcpy(d->path, path);
    d->snap = s;
    d->expires = ns_now() + DIR_TTL_NS;
    d->use = ++e->lru;
    e->dir_bytes += bytes;
    *out = s;
    return 0;
}

static const struct okfs_meta *lookup(const struct snapshot *s, const char *name)
{
    size_t lo = 0, hi = s->list.n;
    while (lo < hi) {
        size_t mid = lo + (hi - lo) / 2;
        const struct okfs_entry *ent = &s->list.v[mid];
        int cmp = strcmp(name, ent->name);
        if (!cmp) return &ent->m;
        if (cmp < 0) hi = mid; else lo = mid + 1;
    }
    return NULL;
}

static int resolve(okfs *e, const char *path, bool fresh, struct okfs_meta *out, uint64_t *head)
{
    if (!strcmp(path, e->http.root)) {
        if (*path) { /* Verify an exported subfolder, not a synthetic success for a missing path. */
            struct snapshot *s;
            int rc = directory(e, path, fresh, &s);
            if (rc) return rc;
            if (head) *head = s->list.generation;
        }
        *out = root_meta();
        return 0;
    }
    char parent[OKFS_PATH_MAX + 1];
    const char *name = parent_of(path, parent);
    struct snapshot *s;
    int rc = directory(e, parent, fresh, &s);
    if (rc) return rc;
    if (head) *head = s->list.generation;
    const struct okfs_meta *m = lookup(s, name);
    if (!m) return ENOENT; /* negative from the same proved listing */
    if (m->unverified) return EIO;
    *out = *m;
    return 0;
}

static void invalidate(okfs *e, const char *path, bool subtree)
{
    char parent[OKFS_PATH_MAX + 1], grandparent[OKFS_PATH_MAX + 1];
    parent_of(path, parent);
    parent_of(parent, grandparent);
    for (size_t i = 0; i < DIR_CACHE_MAX; ++i) {
        struct cached_dir *d = &e->dirs[i];
        if (d->snap && (!strcmp(d->path, parent) || !strcmp(d->path, grandparent) ||
                        (subtree && within(d->path, path)))) evict(e, d);
    }
}

static void attr_stat(const okfs *e, const struct okfs_meta *m, struct stat *st)
{
    memset(st, 0, sizeof(*st));
    st->st_mode = (m->dir ? S_IFDIR : S_IFREG) | m->mode;
    st->st_uid = e->uid;
    st->st_gid = e->gid;
    st->st_nlink = m->dir ? 2 : 1;
    st->st_size = (off_t)m->size;
    st->st_blksize = 4096;
    st->st_blocks = (blkcnt_t)((m->size + 511) / 512);
#ifdef __APPLE__
    st->st_atimespec = (struct timespec){m->atime, m->atime_ns};
    st->st_mtimespec = (struct timespec){m->mtime, m->mtime_ns};
    st->st_ctimespec = (struct timespec){m->ctime, m->ctime_ns};
#else
    st->st_atim = (struct timespec){m->atime, m->atime_ns};
    st->st_mtim = (struct timespec){m->mtime, m->mtime_ns};
    st->st_ctim = (struct timespec){m->ctime, m->ctime_ns};
#endif
}

static struct handle *find_handle(okfs *e, okfs_handle id)
{
    if (id) for (size_t i = 0; i < HANDLE_MAX; ++i) if (e->handles[i].id == id) return &e->handles[i];
    return NULL;
}

static struct handle *reserve_handle(okfs *e)
{
    if (e->sequence == UINT64_MAX) return NULL;
    for (size_t i = 0; i < HANDLE_MAX; ++i) if (!e->handles[i].id) return &e->handles[i];
    return NULL;
}

static void publish_handle(okfs *e, struct handle *h, const char *path,
                           const struct okfs_meta *m, int flags, okfs_handle *out)
{
    *h = (struct handle){.id = ++e->sequence, .m = *m, .flags = flags};
    strcpy(h->path, path);
    *out = h->id;
}

static bool same_version(const struct okfs_meta *a, const struct okfs_meta *b)
{
    return a->dir == b->dir && a->has_generation == b->has_generation &&
           a->generation == b->generation && a->size == b->size && !strcasecmp(a->sha, b->sha);
}

static void advance(okfs *e, const char *path, const struct okfs_meta *before,
                    const struct okfs_meta *after, bool refresh)
{
    for (size_t i = 0; i < HANDLE_MAX; ++i) {
        struct handle *h = &e->handles[i];
        if (h->id && !h->stale && !strcmp(path, h->path) && same_version(&h->m, before)) {
            h->m = *after;
            h->refresh_attrs = refresh;
        }
    }
}

/* Cold opendir browses only the directory itself. Fetch its own metadata
 * lazily from the parent, but only bind it to the same catalog snapshot. */
static int resolve_dir_handle(okfs *e, struct handle *h)
{
    if (!h->unknown_dir_attrs) return 0;
    struct okfs_meta m;
    uint64_t head = 0;
    int rc = resolve(e, h->path, false, &m, &head);
    if (rc == ENOENT || rc == ENOTDIR || (!rc && (!m.dir || head != h->snapshot->list.generation))) {
        h->stale = true;
        return ESTALE;
    }
    if (rc) return rc;
    h->m = m;
    h->unknown_dir_attrs = false;
    return 0;
}

static void stale_subtree(okfs *e, const char *path)
{
    for (size_t i = 0; i < HANDLE_MAX; ++i) {
        struct handle *h = &e->handles[i];
        if (h->id && within(h->path, path)) h->stale = true;
    }
}

int okfs_init(const struct okfs_config *c, okfs **out)
{
    if (!out) return -EINVAL;
    *out = NULL;
    if (!c || !c->host || !c->port || !c->directory_id) return -EINVAL;
    okfs *e = calloc(1, sizeof(*e));
    if (!e) return -ENOMEM;
    int rc = pthread_mutex_init(&e->lock, NULL);
    if (rc) { free(e); return -rc; }
    rc = okfs_http_init(&e->http, c->host, c->port, c->directory_id, c->remote_root ? c->remote_root : "");
    if (rc) { pthread_mutex_destroy(&e->lock); free(e); return -rc; }
    e->uid = c->uid;
    e->gid = c->gid;
    *out = e;
    return 0;
}

int okfs_drain(okfs *e)
{
    int rc = enter(e, true);
    if (rc) return -rc;
    if (e->http.uncertain) rc = EIO;
    else e->drained = true; /* lock serializes with all write-through calls */
    pthread_mutex_unlock(&e->lock);
    return -rc;
}

int okfs_resume(okfs *e)
{
    int rc = enter(e, true);
    if (rc) return -rc;
    e->drained = false;
    pthread_mutex_unlock(&e->lock);
    return 0;
}

int okfs_destroy(okfs *e)
{
    int rc = okfs_drain(e);
    if (rc) return rc;
    for (size_t i = 0; i < HANDLE_MAX; ++i) unsnap(e, e->handles[i].snapshot);
    for (size_t i = 0; i < DIR_CACHE_MAX; ++i) evict(e, &e->dirs[i]);
    for (size_t i = 0; i < READ_SLOTS; ++i) free(e->blocks[i].bytes);
    okfs_http_cleanup(&e->http);
    pthread_mutex_destroy(&e->lock);
    free(e);
    return 0;
}

int okfs_getattr(okfs *e, const char *path, okfs_handle id, struct stat *st)
{
    if (!st) return -EINVAL;
    int rc = enter(e, false);
    if (rc) return -rc;
    struct okfs_meta m;
    if (id) {
        struct handle *h = find_handle(e, id);
        if (!h) rc = EBADF;
        else if (h->stale) rc = ESTALE;
        else if ((rc = resolve_dir_handle(e, h)) != 0) { /* keep the lookup error */ }
        else if (h->refresh_attrs) {
            rc = resolve(e, h->path, false, &m, NULL);
            if (rc == ENOENT || rc == ENOTDIR || (!rc && !same_version(&h->m, &m))) {
                h->stale = true;
                rc = ESTALE;
            }
            if (!rc) {
                struct okfs_meta old = h->m;
                advance(e, h->path, &old, &m, false);
            }
        } else m = h->m;
    } else {
        char remote[OKFS_PATH_MAX + 1];
        rc = remote_path(e, path, remote);
        if (!rc) rc = resolve(e, remote, false, &m, NULL);
    }
    if (!rc) attr_stat(e, &m, st);
    pthread_mutex_unlock(&e->lock);
    return -rc;
}

int okfs_opendir(okfs *e, const char *path, okfs_handle *out)
{
    if (!out) return -EINVAL;
    *out = 0;
    int rc = enter(e, false);
    if (rc) return -rc;
    char remote[OKFS_PATH_MAX + 1], parent[OKFS_PATH_MAX + 1], grandparent[OKFS_PATH_MAX + 1];
    struct handle *h = reserve_handle(e);
    if (!h) rc = EMFILE;
    if (!rc) rc = remote_path(e, path, remote);
    struct okfs_meta self = root_meta(), up = root_meta();
    bool unknown = false;
    if (!rc && strcmp(remote, e->http.root)) {
        const char *name = parent_of(remote, parent);
        struct cached_dir *d = get_cached(e, parent);
        const struct okfs_meta *m = d ? lookup(d->snap, name) : NULL;
        if (d && !m) rc = ENOENT;
        if (m) self = *m;
        else unknown = true;
        if (m && !m->dir) rc = ENOTDIR;
        if (strcmp(parent, e->http.root)) {
            name = parent_of(parent, grandparent);
            d = get_cached(e, grandparent);
            m = d ? lookup(d->snap, name) : NULL;
            if (m && m->dir) up = *m;
        }
    }
    struct snapshot *s;
    if (!rc && !(self.mode & S_IRUSR)) rc = EACCES;
    if (!rc) rc = directory(e, remote, false, &s);
    if (!rc) {
        publish_handle(e, h, remote, &self, 0, out);
        h->snapshot = s;
        h->unknown_dir_attrs = unknown;
        h->parent = up;
        ++s->refs;
    }
    pthread_mutex_unlock(&e->lock);
    return -rc;
}

int okfs_readdir(okfs *e, okfs_handle id, off_t offset, okfs_emit emit, void *arg)
{
    if (!emit || offset < 0) return -EINVAL;
    int rc = enter(e, false);
    if (rc) return -rc;
    const struct handle *h = find_handle(e, id);
    if (!h || !h->snapshot) rc = EBADF;
    else if ((uint64_t)offset > h->snapshot->list.n + 2) rc = EINVAL;
    else for (size_t i = (size_t)offset; i < h->snapshot->list.n + 2; ++i) {
        const struct okfs_entry *ent = i < 2 ? NULL : &h->snapshot->list.v[i - 2];
        const struct okfs_meta *m = i == 0 ? &h->m : i == 1 ? &h->parent : &ent->m;
        struct stat st;
        attr_stat(e, m, &st);
        if (emit(arg, i == 0 ? "." : i == 1 ? ".." : ent->name, &st, (off_t)(i + 1))) break;
    }
    pthread_mutex_unlock(&e->lock);
    return -rc;
}

int okfs_statfs(okfs *e, struct statvfs *st)
{
    if (!st) return -EINVAL;
    int rc = enter(e, false);
    if (rc) return -rc;
    struct okfs_capacity cap;
    rc = okfs_http_capacity(&e->http, &cap);
    if (!rc) {
        memset(st, 0, sizeof(*st));
        st->f_bsize = st->f_frsize = 4096;
        st->f_blocks = cap.total_bytes / 4096;
        st->f_bfree = cap.free_bytes / 4096;
        st->f_bavail = cap.available_bytes / 4096;
        st->f_files = cap.total_files;
        st->f_ffree = cap.free_files;
        st->f_favail = cap.available_files;
        st->f_namemax = OKFS_NAME_MAX;
    }
    pthread_mutex_unlock(&e->lock);
    return -rc;
}

static int mutable(okfs *e) { return e->http.uncertain ? EIO : 0; }

static int attrs_change(okfs *e, const char *path, const struct okfs_meta *before,
                        const char *attrs, bool resize, uint64_t size, struct okfs_meta *after)
{
    if (resize && before->dir) return EISDIR;
    if (!before->has_generation) return ENOTSUP;
    if (resize && before->guarded_write_limit && size > before->guarded_write_limit) return EFBIG;
    struct okfs_result result;
    int rc = okfs_http_attrs(&e->http, path, before->dir, attrs, resize, size, before->generation, &result);
    invalidate(e, path, false);
    if (rc == ENOENT || rc == ENOTDIR || rc == EISDIR) rc = ESTALE;
    if (rc) return rc;
    *after = *before;
    after->generation = result.generation;
    if (resize) { after->size = result.size; strcpy(after->sha, result.sha); }
    advance(e, path, before, after, true);
    return 0;
}

static bool valid_open(int flags)
{
    int mode = flags & O_ACCMODE;
    return mode == O_RDONLY || mode == O_WRONLY || mode == O_RDWR;
}

static int open_existing(okfs *e, struct handle *h, const char *remote, int flags, bool fresh, okfs_handle *out)
{
    struct okfs_meta m;
    int rc = resolve(e, remote, fresh, &m, NULL);
    if (rc) return rc;
    if (m.dir) return EISDIR;
    if (flags & O_DIRECTORY) return ENOTDIR;
    int mode = flags & O_ACCMODE;
    if ((mode != O_WRONLY && !(m.mode & S_IRUSR)) || (mode != O_RDONLY && !(m.mode & S_IWUSR))) return EACCES;
    if (mode != O_RDONLY && (mutable(e) || !m.guarded_write_limit || !m.has_generation))
        return mutable(e) ? EIO : ENOTSUP;
    if (flags & O_TRUNC) {
        if (mode == O_RDONLY) return EACCES;
        struct okfs_meta updated;
        rc = attrs_change(e, remote, &m, NULL, true, 0, &updated);
        if (rc) return rc;
        m = updated;
    }
    publish_handle(e, h, remote, &m, flags, out);
    h->refresh_attrs = !!(flags & O_TRUNC);
    return 0;
}

int okfs_open(okfs *e, const char *path, int flags, okfs_handle *out)
{
    if (!out || !valid_open(flags)) return -EINVAL;
    *out = 0;
    int rc = enter(e, false);
    if (rc) return -rc;
    char remote[OKFS_PATH_MAX + 1];
    struct handle *h = reserve_handle(e);
    rc = h ? remote_path(e, path, remote) : EMFILE;
    if (!rc) rc = open_existing(e, h, remote, flags, false, out);
    pthread_mutex_unlock(&e->lock);
    return -rc;
}

static int check_parent(okfs *e, const char *path)
{
    char parent[OKFS_PATH_MAX + 1];
    parent_of(path, parent);
    struct okfs_meta m;
    int rc = resolve(e, parent, false, &m, NULL);
    if (rc) return rc;
    if (!m.dir) return ENOTDIR;
    return (m.mode & 0300) == 0300 ? 0 : EACCES;
}

int okfs_create(okfs *e, const char *path, mode_t mode, int flags, okfs_handle *out)
{
    if (!out || !valid_open(flags) || (flags & O_DIRECTORY)) return -EINVAL;
    *out = 0;
    int rc = enter(e, false);
    if (rc) return -rc;
    char remote[OKFS_PATH_MAX + 1], parent[OKFS_PATH_MAX + 1], attrs[48];
    struct handle *h = reserve_handle(e);
    rc = h ? remote_path(e, path, remote) : EMFILE;
    if (!rc && !strcmp(remote, e->http.root)) rc = EISDIR;
    if (!rc) rc = mutable(e);
    if (!rc) rc = check_parent(e, remote);
    struct snapshot *s;
    uint64_t write_limit = 0;
    if (!rc) {
        parent_of(remote, parent);
        rc = directory(e, parent, false, &s);
        if (!rc) write_limit = s->list.write_limit;
        if (!rc && (flags & O_ACCMODE) != O_RDONLY && !write_limit) rc = ENOTSUP;
    }
    if (!rc) {
        snprintf(attrs, sizeof(attrs), "%u:-1:-1", (unsigned)(mode & 0777));
        struct okfs_result result;
        rc = okfs_http_create(&e->http, remote, attrs, &result);
        invalidate(e, remote, false);
        if (!rc) {
            struct okfs_meta m = {.mode = mode & 0700, .generation = result.generation,
                                  .has_generation = true, .require_generation = true,
                                  .guarded_write_limit = write_limit};
            strcpy(m.sha, result.sha);
            publish_handle(e, h, remote, &m, flags, out);
            h->refresh_attrs = true;
        } else if (rc == EEXIST && !(flags & O_EXCL)) rc = open_existing(e, h, remote, flags, false, out);
    }
    pthread_mutex_unlock(&e->lock);
    return -rc;
}

static int read_span(okfs *e, struct handle *h, uint64_t base, struct span **out)
{
    struct span *victim = &e->blocks[0];
    for (size_t i = 0; i < READ_SLOTS; ++i) {
        struct span *b = &e->blocks[i];
        if (b->use && b->generation == h->m.generation && b->size == h->m.size &&
            b->base == base && !strcmp(b->path, h->path) && !strcasecmp(b->sha, h->m.sha)) {
            b->use = ++e->lru;
            *out = b;
            return 0;
        }
        if (b->use < victim->use) victim = b;
    }
    if (!victim->bytes) victim->bytes = malloc(READ_BLOCK);
    if (!victim->bytes) return ENOMEM;
    uint64_t remain = h->m.size - base;
    size_t want = remain < READ_BLOCK ? (size_t)remain : READ_BLOCK;
    victim->use = 0; /* a failed/partial fill must not publish or poison a hit */
    int rc = okfs_http_read(&e->http, h->path, &h->m, base, want, victim->bytes);
    if (rc) {
        invalidate(e, h->path, false);
        if (rc == ESTALE) h->stale = true;
        return rc;
    }
    victim->base = base;
    victim->generation = h->m.generation;
    victim->size = h->m.size;
    strcpy(victim->path, h->path);
    strcpy(victim->sha, h->m.sha);
    victim->use = ++e->lru;
    *out = victim;
    return 0;
}

ssize_t okfs_read(okfs *e, okfs_handle id, void *buf, size_t n, off_t off)
{
    if (off < 0 || (!buf && n) || n > SSIZE_MAX) return -EINVAL;
    int rc = enter(e, false);
    if (rc) return -rc;
    struct handle *h = find_handle(e, id);
    if (!h || h->snapshot || (h->flags & O_ACCMODE) == O_WRONLY) rc = EBADF;
    else if (h->stale) rc = ESTALE;
    size_t done = 0;
    uint64_t at = (uint64_t)off;
    if (!rc && at < h->m.size) {
        uint64_t remain = h->m.size - at;
        if (n > remain) n = (size_t)remain;
        while (done < n) {
            size_t skip = (size_t)(at % READ_BLOCK), take = READ_BLOCK - skip;
            if (take > n - done) take = n - done;
            struct span *b;
            rc = read_span(e, h, at - skip, &b);
            if (rc) break;
            memcpy((unsigned char *)buf + done, b->bytes + skip, take);
            at += take;
            done += take;
        }
    }
    pthread_mutex_unlock(&e->lock);
    /* A failure before known EOF must not turn into an apparently short EOF. */
    return rc ? -rc : (ssize_t)done;
}

ssize_t okfs_write(okfs *e, okfs_handle id, const void *buf, size_t n, off_t off)
{
    if (off < 0 || (!buf && n) || n > SSIZE_MAX) return -EINVAL;
    int rc = enter(e, false);
    if (rc) return -rc;
    struct handle *h = find_handle(e, id);
    if (!h || h->snapshot || (h->flags & O_ACCMODE) == O_RDONLY) rc = EBADF;
    else if (h->stale) rc = ESTALE;
    else rc = mutable(e);
    size_t done = 0;
    if (!rc && n) {
        uint64_t at = h->flags & O_APPEND ? h->m.size : (uint64_t)off;
        uint64_t cap = h->m.guarded_write_limit;
        if (!cap || !h->m.has_generation) rc = ENOTSUP;
        else if (at > cap || n > cap - at || h->m.size > cap) rc = EFBIG;
        while (!rc && done < n) {
            size_t take = n - done > WRITE_CHUNK ? WRITE_CHUNK : n - done;
            struct okfs_result result;
            struct okfs_meta before = h->m;
            uint64_t size = at + take > before.size ? at + take : before.size;
            rc = okfs_http_write(&e->http, h->path, at, (const unsigned char *)buf + done,
                                 take, before.generation, size, &result);
            invalidate(e, h->path, false);
            if (rc) {
                if (rc == ENOENT || rc == ENOTDIR || rc == EISDIR) rc = ESTALE;
                if (rc == ESTALE) h->stale = true;
                break;
            }
            struct okfs_meta after = before;
            after.generation = result.generation;
            after.size = result.size;
            strcpy(after.sha, result.sha);
            advance(e, h->path, &before, &after, true);
            at += take;
            done += take;
        }
        h->write_error = rc;
    }
    pthread_mutex_unlock(&e->lock);
    return done ? (ssize_t)done : -rc;
}

static int close_or_sync(okfs *e, okfs_handle id, bool dir, bool release)
{
    int rc = enter(e, true);
    if (rc) return -rc;
    struct handle *h = find_handle(e, id);
    if (!h || (!!h->snapshot != dir)) rc = EBADF;
    else {
        rc = h->write_error;
        if (!rc && !dir && (h->flags & O_ACCMODE) != O_RDONLY && e->http.uncertain) rc = EIO;
        if (release) { unsnap(e, h->snapshot); *h = (struct handle){0}; }
    }
    pthread_mutex_unlock(&e->lock);
    return -rc;
}

int okfs_flush(okfs *e, okfs_handle h) { return close_or_sync(e, h, false, false); }
int okfs_fsync(okfs *e, okfs_handle h, int datasync)
{
    (void)datasync; /* the HTTP commit makes bytes and metadata durable together */
    return close_or_sync(e, h, false, false);
}
int okfs_release(okfs *e, okfs_handle h) { return close_or_sync(e, h, false, true); }
int okfs_releasedir(okfs *e, okfs_handle h) { return close_or_sync(e, h, true, true); }

static int namespace_path(okfs *e, const char *path, char *out)
{
    int rc = remote_path(e, path, out);
    if (!rc && !strcmp(out, e->http.root)) rc = EBUSY;
    if (!rc) rc = mutable(e);
    if (!rc) rc = check_parent(e, out);
    return rc;
}

int okfs_mkdir(okfs *e, const char *path, mode_t mode)
{
    int rc = enter(e, false);
    if (rc) return -rc;
    char remote[OKFS_PATH_MAX + 1], attrs[48];
    rc = namespace_path(e, path, remote);
    if (!rc) {
        snprintf(attrs, sizeof(attrs), "%u:-1:-1", (unsigned)(mode & 0777));
        rc = okfs_http_folder(&e->http, remote, true, attrs);
        invalidate(e, remote, true);
    }
    pthread_mutex_unlock(&e->lock);
    return -rc;
}

static int remove_path(okfs *e, const char *path, bool dir)
{
    int rc = enter(e, false);
    if (rc) return -rc;
    char remote[OKFS_PATH_MAX + 1];
    rc = namespace_path(e, path, remote);
    if (!rc) {
        struct okfs_meta m;
        rc = resolve(e, remote, false, &m, NULL);
        if (!rc && m.dir != dir) rc = dir ? ENOTDIR : EISDIR;
        if (!rc) {
            rc = dir ? okfs_http_folder(&e->http, remote, false, NULL) : okfs_http_unlink(&e->http, remote);
            invalidate(e, remote, true);
            if (!rc || e->http.uncertain) stale_subtree(e, remote);
        }
    }
    pthread_mutex_unlock(&e->lock);
    return -rc;
}

int okfs_unlink(okfs *e, const char *path) { return remove_path(e, path, false); }
int okfs_rmdir(okfs *e, const char *path) { return remove_path(e, path, true); }

int okfs_rename(okfs *e, const char *from, const char *to)
{
    int rc = enter(e, false);
    if (rc) return -rc;
    char src[OKFS_PATH_MAX + 1], dst[OKFS_PATH_MAX + 1];
    rc = namespace_path(e, from, src);
    if (!rc) rc = namespace_path(e, to, dst);
    if (!rc && !strcmp(src, dst)) {
        struct okfs_meta m;
        rc = resolve(e, src, false, &m, NULL);
    } else if (!rc) {
        uint64_t prior[HANDLE_MAX] = {0};
        /* Move operates on live paths under one upstream transaction, but does
         * not accept revision preconditions. Rebind an open handle only when
         * a proved pre-move Browse and the returned commit are consecutive. */
        for (size_t i = 0; i < HANDLE_MAX; ++i) {
            struct handle *h = &e->handles[i];
            if (!h->id || h->stale || !within(h->path, src)) continue;
            if (strlen(dst) + strlen(h->path + strlen(src)) > OKFS_PATH_MAX) continue;
            struct okfs_meta m;
            uint64_t head;
            int found = resolve(e, h->path, false, &m, &head);
            if (!found && h->unknown_dir_attrs && m.dir && head == h->snapshot->list.generation) {
                h->m = m;
                h->unknown_dir_attrs = false;
            }
            if (!found && m.has_generation && same_version(&h->m, &m)) prior[i] = head;
        }
        struct okfs_result result;
        rc = okfs_http_move(&e->http, src, dst, &result);
        invalidate(e, src, true);
        invalidate(e, dst, true);
        if (!rc) {
            for (size_t i = 0; i < HANDLE_MAX; ++i) {
                struct handle *h = &e->handles[i];
                if (!h->id || h->stale) continue;
                if (within(h->path, src)) {
                    if (!prior[i] || prior[i] + 1 != result.generation ||
                        (result.file && (h->m.dir || strcmp(src, h->path)))) h->stale = true;
                    else {
                        char tmp[OKFS_PATH_MAX + 1];
                        strcpy(stpcpy(tmp, dst), h->path + strlen(src));
                        strcpy(h->path, tmp);
                        h->m.generation = result.generation;
                        h->refresh_attrs = true;
                    }
                } else if (within(h->path, dst)) h->stale = true;
            }
        } else if (e->http.uncertain) {
            stale_subtree(e, src);
            stale_subtree(e, dst);
        }
    }
    pthread_mutex_unlock(&e->lock);
    return -rc;
}

static int metadata(okfs *e, const char *path, okfs_handle id, const char *attrs, bool resize, uint64_t size)
{
    int rc = enter(e, false);
    if (rc) return -rc;
    char remote[OKFS_PATH_MAX + 1];
    struct okfs_meta m, after;
    struct handle *h = NULL;
    rc = mutable(e);
    if (!rc && id) {
        h = find_handle(e, id);
        if (!h) rc = EBADF;
        else if (h->stale) rc = ESTALE;
        else if (resize && (h->flags & O_ACCMODE) == O_RDONLY && !h->snapshot) rc = EBADF;
        else if ((rc = resolve_dir_handle(e, h)) != 0) { /* keep the lookup error */ }
        else {
            strcpy(remote, h->path);
            m = h->m;
        }
    } else if (!rc) {
        rc = remote_path(e, path, remote);
        if (!rc) rc = resolve(e, remote, false, &m, NULL);
    }
    if (!rc && !strcmp(remote, e->http.root)) rc = resize ? EISDIR : ENOTSUP;
    if (!rc && resize && !m.dir && !h && !(m.mode & S_IWUSR)) rc = EACCES;
    if (!rc) rc = attrs_change(e, remote, &m, attrs, resize, size, &after);
    if (rc == ESTALE && h) h->stale = true;
    pthread_mutex_unlock(&e->lock);
    return -rc;
}

int okfs_truncate(okfs *e, const char *path, okfs_handle h, off_t size)
{
    if (size < 0) return -EINVAL;
    return metadata(e, path, h, NULL, true, (uint64_t)size);
}

int okfs_chmod(okfs *e, const char *path, okfs_handle h, mode_t mode)
{
    if (mode & (S_ISUID | S_ISGID | S_ISVTX)) return -ENOTSUP;
    char attrs[48];
    snprintf(attrs, sizeof(attrs), "%u:-1:-1", (unsigned)(mode & 0777));
    return metadata(e, path, h, attrs, false, 0);
}

static int time_arg(const struct timespec *t, int64_t *value)
{
    if (t->tv_nsec == UTIME_NOW) *value = -2;
    else if (t->tv_nsec == UTIME_OMIT) *value = -1;
    else if (t->tv_nsec < 0 || t->tv_nsec >= 1000000000L) return EINVAL;
    else if (t->tv_sec < 0 || (uint64_t)t->tv_sec > UINT32_MAX) return EOVERFLOW;
    else *value = (int64_t)t->tv_sec * INT64_C(1000000000) + t->tv_nsec;
    return 0;
}

int okfs_utimens(okfs *e, const char *path, okfs_handle h, const struct timespec times[2])
{
    int64_t atime = -2, mtime = -2;
    if (times) {
        int rc = time_arg(&times[0], &atime);
        if (!rc) rc = time_arg(&times[1], &mtime);
        if (rc) return -rc;
        if (atime == -1 && mtime == -1) {
            struct stat st;
            return okfs_getattr(e, path, h, &st);
        }
    }
    char attrs[48];
    snprintf(attrs, sizeof(attrs), "-1:%" PRId64 ":%" PRId64, atime, mtime);
    return metadata(e, path, h, attrs, false, 0);
}
