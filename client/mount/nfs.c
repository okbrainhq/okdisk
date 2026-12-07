#include "bridge.h"

#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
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

/* Only path identity survives a request. No listing, attrs, or bytes are kept.
 * Type is part of identity so an old file handle cannot turn into a directory. */
struct node {
    struct node *next, *parent;
    uint32_t id;
    bool dir;
    unsigned char fh[FH_LEN];
    char name[];
};
struct server {
    struct upstream u;
    uid_t uid;
    gid_t gid;
    int listener;
    unsigned port;
    char export[34];
    pthread_t thread;
    atomic_bool stop;
    atomic_int error, mount_state;
    atomic_bool sealed;
    bool reported_nfs_denial;
    size_t used;
    struct node *nodes[NODE_MAX], *buckets[BUCKETS];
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
static struct node *node_for(struct server *s, struct node *parent, const char *name, bool dir)
{
    size_t bucket = hash_bytes((parent ? parent->id : 0) * UINT64_C(1099511628211) + dir, name) % BUCKETS;
    for (struct node *n = s->buckets[bucket]; n; n = n->next)
        if (n->parent == parent && n->dir == dir && !strcmp(n->name, name)) return n;
    if (s->used == NODE_MAX) return NULL;
    struct node *n = malloc(sizeof(*n) + strlen(name) + 1);
    if (!n) return NULL;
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
    return s->nodes[id - 1];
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
    return browse(&s->u, path, l);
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
static int stat_node(struct server *s, struct node *n, struct meta *m)
{
    if (!n->parent) { *m = (struct meta){.dir = true}; return OK; }
    struct listing l;
    int rc = list_node(s, n->parent, &l);
    if (rc) return rc == NOENT ? STALE : rc;
    const struct meta *entry = find(&l, n->name);
    if (!entry || entry->dir != n->dir) rc = STALE;
    else *m = *entry;
    listing_free(&l);
    return rc;
}

/* XDR fattr3 and post_op_attr. Ownership is for the invoking macOS uid only. */
static void attributes(struct server *s, struct output *o, const struct node *n, const struct meta *m)
{
    put32(o, m->dir ? 2 : 1); put32(o, m->dir ? 0500 : 0400);
    put32(o, m->dir ? 2 : 1); put32(o, s->uid); put32(o, s->gid);
    put64(o, m->size); put64(o, m->size);
    put32(o, 0); put32(o, 0); /* specdata */
    put64(o, s->port); put64(o, n->id);
    put32(o, 0); put32(o, 0); /* no access timestamp */
    for (int time = 0; time < 2; time++) { put32(o, m->mtime); put32(o, m->mtime_ns); }
}
static void post_attr(struct server *s, struct output *o, const struct node *n, const struct meta *m)
{
    put32(o, m != NULL);
    if (m) attributes(s, o, n, m);
}
static void no_wcc(struct output *o) { put32(o, 0); put32(o, 0); }

static void dir_read(struct server *s, struct output *o, struct input *i, struct node *dir,
                     int rc, bool plus)
{
    uint64_t cookie = get64(i), verifier = get64(i);
    size_t dircount = get32(i), limit = plus ? get32(i) : dircount;
    if (i->bad || i->n) { o->bad = true; return; }
    struct listing l = {0};
    if (!rc) rc = list_node(s, dir, &l);
    size_t first = o->n;
    uint64_t stamp = UINT64_C(14695981039346656037);
    for (size_t j = 0; j < l.n; j++) {
        stamp = hash_bytes(stamp, l.v[j].name);
        stamp = (stamp ^ l.v[j].m.dir) * UINT64_C(1099511628211);
    }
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
            if (plus) { post_attr(s, o, n, m); put32(o, 1); opaque(o, n->fh, FH_LEN); }
            names += base;
        }
        put32(o, 0); put32(o, pos == l.n + 2);
    }
    if (rc) { o->n = first; put32(o, (uint32_t)rc); post_attr(s, o, NULL, NULL); }
    listing_free(&l);
}

static bool mutating(uint32_t op)
{
    return op == 2 || (op >= 7 && op <= 15) || op == 21;
}
static void deny_mutation(struct output *o, uint32_t op)
{
    put32(o, ROFS);
    if (op == 15) put32(o, 0); /* LINK: file post_op_attr */
    no_wcc(o);
    if (op == 14) no_wcc(o); /* RENAME: second dir wcc_data */
}

static void nfs(struct server *s, struct output *o, struct input *i, uint32_t op)
{
    if (mutating(op)) { deny_mutation(o, op); return; }
    int rc = OK;
    struct node *n = from_handle(s, i, &rc);
    struct meta m;
    switch (op) {
    case 1: /* GETATTR */
    case 4: { /* ACCESS */
        uint32_t mask = op == 4 ? get32(i) : 0;
        if (i->bad || i->n) { o->bad = true; return; }
        if (!rc) rc = stat_node(s, n, &m);
        put32(o, (uint32_t)rc);
        if (op == 1) { if (!rc) attributes(s, o, n, &m); }
        else {
            post_attr(s, o, n, rc ? NULL : &m);
            if (!rc) put32(o, mask & (m.dir ? 0x23U : 0x01U));
        }
        return;
    }
    case 3: { /* LOOKUP */
        char name[NAME_MAX_NFS + 1];
        if (!text(i, name, sizeof(name)) || i->n) { o->bad = true; return; }
        struct node *child = NULL;
        struct listing l = {0};
        if (!rc && !n->dir) rc = NOTDIR;
        if (!rc) {
            if (!strcmp(name, ".") || !strcmp(name, "..")) {
                child = !strcmp(name, "..") && n->parent ? n->parent : n;
                rc = stat_node(s, child, &m);
            } else if (!valid_name(name)) rc = INVAL;
            else if (!(rc = list_node(s, n, &l))) {
                const struct meta *found = find(&l, name);
                if (!found) rc = NOENT;
                else {
                    m = *found;
                    child = node_for(s, n, name, m.dir);
                    if (!child) rc = NOSPC;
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
        if (!rc && n->dir) rc = ISDIR;
        if (!rc) rc = stat_node(s, n, &m);
        unsigned char bytes[READ_MAX];
        if (!rc) {
            if (count > READ_MAX) count = READ_MAX;
            if (off >= m.size) count = 0;
            else if (count > m.size - off) count = (size_t)(m.size - off);
            if (count) {
                char path[REMOTE_MAX + 1];
                rc = path_of(s, n, path) ? read_bytes(&s->u, path, &m, off, count, bytes) : NAMETOOLONG;
            }
        }
        put32(o, (uint32_t)rc);
        post_attr(s, o, n, rc ? NULL : &m);
        if (!rc) { put32(o, (uint32_t)count); put32(o, off >= m.size || count == m.size - off); opaque(o, bytes, count); }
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
    post_attr(s, o, NULL, NULL);
    if (rc) return;
    switch (op) {
    case 18: /* FSSTAT: service does not report filesystem capacity */
        for (int j = 0; j < 6; j++) put64(o, 0);
        put32(o, 0);
        break;
    case 19: /* FSINFO */
        put32(o, READ_MAX); put32(o, READ_MAX); put32(o, 4096);
        put32(o, READ_MAX); put32(o, READ_MAX); put32(o, 4096);
        put32(o, READ_MAX); put64(o, INT64_MAX);
        put32(o, 1); put32(o, 0); /* time granularity */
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
    /* Darwin sends bootstrap MOUNT/FSINFO as AUTH_SYS uid 0 even when
     * mounted by a normal user. Limit that identity to the export capability
     * and synthetic attributes of the root handle. It cannot list or read. */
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
    accepted(o, 0);
    if (prog == MOUNT_PROG) {
        if (op == 1 || op == 3) { /* MNT, UMNT */
            char path[1025];
            if (!text(&i, path, sizeof(path)) || i.n) o->bad = true;
            else if (op == 1) {
                int rc = ACCESS;
                if (!atomic_load(&s->sealed) && strlen(path) == sizeof(s->export) - 1 && same_secret(path, s->export, strlen(path))) {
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
            rpc(s, &o, c->data, c->used);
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
        int rc = poll(p, CONN_MAX + 1, 200);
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

struct server *server_start(const struct upstream *u, uid_t uid, gid_t gid)
{
    struct server *s = calloc(1, sizeof(*s));
    if (!s) return NULL;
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
    s->export[0] = '/';
    for (size_t j = 0; j < sizeof(secret); j++) snprintf(s->export + 1 + 2 * j, 3, "%02x", secret[j]);
    if (!node_for(s, NULL, "", true)) { errno = ENOMEM; goto fail; }
    s->listener = socket(AF_INET, SOCK_STREAM, 0);
    if (s->listener < 0 || configure_socket(s->listener) < 0) goto fail;
    struct sockaddr_in addr = {.sin_len = sizeof(addr), .sin_family = AF_INET,
                               .sin_addr = {.s_addr = htonl(INADDR_LOOPBACK)}};
    if (bind(s->listener, (struct sockaddr *)&addr, sizeof(addr)) || listen(s->listener, CONN_MAX)) goto fail;
    socklen_t len = sizeof(addr);
    if (getsockname(s->listener, (struct sockaddr *)&addr, &len)) goto fail;
    s->port = ntohs(addr.sin_port);
    int err = pthread_create(&s->thread, NULL, serve, s);
    if (err) { errno = err; goto fail; }
    return s;
fail:;
    int saved = errno;
    if (s->listener >= 0) close(s->listener);
    if (s->used) free(s->nodes[0]);
    free(s);
    errno = saved;
    return NULL;
}
unsigned server_port(const struct server *s) { return s->port; }
const char *server_export(const struct server *s) { return s->export; }
int server_error(const struct server *s) { return atomic_load(&s->error); }
enum mount_rpc_state server_mount_state(const struct server *s) { return atomic_load(&s->mount_state); }
void server_seal_export(struct server *s) { atomic_store(&s->sealed, true); }
void server_stop(struct server *s)
{
    atomic_store(&s->stop, true);
    pthread_join(s->thread, NULL);
    close(s->listener);
    for (size_t j = 0; j < s->used; j++) free(s->nodes[j]);
    free(s);
}
