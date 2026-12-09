/* store.c - store identity, durable publication, immutable objects and commit records. */
#include "okd.h"
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdlib.h>
#include <string.h>
#ifdef __APPLE__
#include <sys/clonefile.h>
#include <sys/xattr.h>
#endif
#include <sys/file.h>
#include <sys/stat.h>
#include <unistd.h>
#include <time.h>

#define MARKER "okdisk-store.json"
#define STORE_LOCK "okdisk-store.lock"
#define MARKER_FORMAT "okdisk-store-v1"
#define COMMIT_FORMAT "okdisk-commit-v1"
#define ATTR_COMMIT_FORMAT "okdisk-commit-v2"

/* ---------------- identity ---------------- */

int store_read_marker(int fd, char id[OKD_ID_HEX + 1], char cat[OKD_ID_HEX + 1], okd_err *e) {
    okd_buf b;
    buf_init(&b);
    int rc = read_file_at(fd, MARKER, 4096, &b, e);
    if (rc == 0) { buf_free(&b); return okd_fail(e, "marker_missing", "store marker missing"); }
    if (rc < 0) { buf_free(&b); return -1; }
    jnode *j = json_parse(b.p, b.len, e);
    buf_free(&b);
    if (!j) return okd_fail(e, "marker_invalid", "store marker is not valid JSON");
    const char *fmt = jstr(j, "format"), *sid = jstr(j, "store_id"), *cid = jstr(j, "catalog_id");
    if (!fmt || strcmp(fmt, MARKER_FORMAT) || !is_hex_id(sid, OKD_ID_HEX) || !is_hex_id(cid, OKD_ID_HEX)) {
        json_free(j);
        return okd_fail(e, "marker_invalid", "store marker has unexpected content");
    }
    memcpy(id, sid, OKD_ID_HEX + 1);
    memcpy(cat, cid, OKD_ID_HEX + 1);
    json_free(j);
    return 0;
}

int store_open(okd_store *s, const char *catalog_id, int check_ino) {
    s->online = 0;
    s->reason[0] = 0;
    if (s->fd >= 0) { close(s->fd); s->fd = -1; }
    if (!s->path) { snprintf(s->reason, sizeof s->reason, "path_unknown"); return -1; }
    int fd = open(s->path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) {
        snprintf(s->reason, sizeof s->reason, "%s", errno == ENOENT ? "path_missing" : "path_unreadable");
        return -1;
    }
    struct stat st;
    if (fstat(fd, &st) != 0) { close(fd); snprintf(s->reason, sizeof s->reason, "stat_failed"); return -1; }
    s->cur_dev = (long long)st.st_dev;
    okd_err e = {{0}, {0}};
    char id[OKD_ID_HEX + 1], cat[OKD_ID_HEX + 1];
    if (store_read_marker(fd, id, cat, &e) != 0) {
        /* e.g. an unmounted mountpoint: never re-initialise, never write */
        close(fd);
        snprintf(s->reason, sizeof s->reason, "%s", e.code);
        return -1;
    }
    if (strcmp(id, s->id) != 0) {
        close(fd);
        snprintf(s->reason, sizeof s->reason, "store_id_mismatch");
        return -1;
    }
    if (catalog_id && strcmp(cat, catalog_id) != 0) {
        close(fd);
        snprintf(s->reason, sizeof s->reason, "catalog_mismatch");
        return -1;
    }
    if (check_ino && s->ino && (long long)st.st_ino != s->ino) {
        /* same marker, different root directory: a copy/clone of the store, refuse it */
        close(fd);
        snprintf(s->reason, sizeof s->reason, "identity_changed");
        return -1;
    }
    s->fd = fd;
    s->online = 1;
    return 0;
}

void store_close(okd_store *s) {
    if (s->fd >= 0) close(s->fd);
    if (s->lock_fd >= 0) close(s->lock_fd);
    s->fd = s->lock_fd = -1;
}

int store_reason_missing(const char *reason) {
    return reason && (!strcmp(reason, "path_missing") || !strcmp(reason, "marker_missing"));
}

int store_probe_missing(okd_store *s, const char *catalog_id) {
    if (!s || !s->path) return 1;
    if (s->fd >= 0 && s->online) return 0;
    if (store_open(s, catalog_id, 1) == 0) return 0;
    return store_reason_missing(s->reason);
}

int store_lock(okd_store *s, int exclusive, okd_err *e) {
    if (s->lock_fd >= 0) return 0;
    int fd = openat(s->fd, STORE_LOCK, (exclusive ? O_RDWR | O_CREAT : O_RDONLY) | O_NOFOLLOW | O_CLOEXEC, 0600);
    if (fd < 0) {
        if (!exclusive && errno == ENOENT) return 0;
        return okd_fail(e, "replica_unavailable", "store %s: cannot open lock: %s", s->id, strerror(errno));
    }
    const char *t = getenv("OKDISK_LOCK_TIMEOUT_MS");
    long timeout = t ? atol(t) : 30000;
    for (long waited = 0;; waited += 50) {
        if (flock(fd, (exclusive ? LOCK_EX : LOCK_SH) | LOCK_NB) == 0) break;
        if (errno != EWOULDBLOCK && errno != EINTR) {
            close(fd);
            return okd_fail(e, "io_error", "flock store %s: %s", s->id, strerror(errno));
        }
        if (waited >= timeout) {
            close(fd);
            return okd_fail(e, "locked", "store %s is locked by another writer", s->id);
        }
        usleep(50000);
    }
    s->lock_fd = fd;
    return 0;
}

static int store_injected_failure(okd_store *s) {
    const char *f = getenv("OKDISK_FAIL_STORE");
    return f && !strcmp(f, s->id);
}

/* ---------------- durable publication ---------------- */

static int tmp_name(char out[64], okd_err *e) {
    char id[OKD_ID_HEX + 1];
    if (okd_random_id(id, e)) return -1;
    snprintf(out, 64, "tmp/%s.tmp", id);
    return 0;
}

static int parent_of(const char *rel, char out[PATH_MAX]) {
    snprintf(out, PATH_MAX, "%s", rel);
    char *slash = strrchr(out, '/');
    if (!slash) { strcpy(out, "."); return 0; }
    *slash = 0;
    return 1;
}

/* write data into a fresh tmp file, fsync, close. */
static int write_tmp(okd_store *s, const void *data, size_t n, char tmp[64], okd_err *e) {
    if (store_injected_failure(s) || okd_failpoint("store_write"))
        return okd_fail(e, "io_error", "store %s: injected write failure", s->id);
    if (mkdirs_at(s->fd, "tmp", e)) return -1;
    if (tmp_name(tmp, e)) return -1;
    int fd = openat(s->fd, tmp, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0600);
    if (fd < 0) {
        int er = errno;
        return okd_fail(e, okd_errno_code(er), "store %s: create %s: %s", s->id, tmp, strerror(er));
    }
    if (write_all(fd, data, n) != 0 || fsync(fd) != 0) {
        int er = errno;
        close(fd);
        unlinkat(s->fd, tmp, 0);
        return okd_fail(e, okd_errno_code(er), "store %s: write/fsync: %s", s->id, strerror(er));
    }
    fchmod(fd, 0400);
    if (close(fd) != 0) {
        int er = errno;
        unlinkat(s->fd, tmp, 0);
        return okd_fail(e, okd_errno_code(er), "store %s: close: %s", s->id, strerror(er));
    }
    return 0;
}

int store_publish(okd_store *s, const char *rel, const void *data, size_t n, okd_err *e) {
    char parent[PATH_MAX], tmp[64];
    parent_of(rel, parent);
    if (mkdirs_at(s->fd, parent, e)) return -1;
    if (write_tmp(s, data, n, tmp, e)) return -1;
    int rc = 0;
    if (linkat(s->fd, tmp, s->fd, rel, 0) != 0) {
        if (errno == EEXIST) {
            okd_buf cur;
            buf_init(&cur);
            int r = read_file_at(s->fd, rel, OKD_MAX_RECORD, &cur, e);
            if (r == 1 && cur.len == n && !memcmp(cur.p, data, n)) rc = 1;
            else if (r < 0 && !strcmp(e->code, "io_error"))
                /* the existing file could not be read: that is no evidence of different content */
                rc = okd_fail(e, "io_error", "store %s: %s exists but cannot be read: %s", s->id, rel, e->msg);
            else rc = okd_fail(e, "conflict", "store %s: %s already exists with different content", s->id, rel);
            buf_free(&cur);
        } else {
            int er = errno;
            rc = okd_fail(e, okd_errno_code(er), "store %s: link %s: %s", s->id, rel, strerror(er));
        }
    }
    unlinkat(s->fd, tmp, 0);
    if (rc < 0) return rc;
    if (fsync_dirfd_path(s->fd, parent, e)) return -1;
    return rc;
}

int store_replace(okd_store *s, const char *rel, const void *data, size_t n, okd_err *e) {
    char parent[PATH_MAX], tmp[64];
    parent_of(rel, parent);
    if (mkdirs_at(s->fd, parent, e)) return -1;
    if (write_tmp(s, data, n, tmp, e)) return -1;
    if (renameat(s->fd, tmp, s->fd, rel) != 0) {
        int er = errno;
        unlinkat(s->fd, tmp, 0);
        return okd_fail(e, okd_errno_code(er), "store %s: rename %s: %s", s->id, rel, strerror(er));
    }
    return fsync_dirfd_path(s->fd, parent, e);
}

int store_exists(okd_store *s, const char *rel) {
    struct stat st;
    return fstatat(s->fd, rel, &st, AT_SYMLINK_NOFOLLOW) == 0;
}

int store_quarantine(okd_store *s, const char *rel, okd_err *e) {
    if (mkdirs_at(s->fd, "quarantine", e)) return -1;
    char id[OKD_ID_HEX + 1], dst[PATH_MAX];
    if (okd_random_id(id, e)) return -1;
    const char *base = strrchr(rel, '/');
    snprintf(dst, sizeof dst, "quarantine/%s.%lld.%s", base ? base + 1 : rel, okd_now(), id);
    if (renameat(s->fd, rel, s->fd, dst) != 0) {
        int er = errno;
        return okd_fail(e, okd_errno_code(er), "store %s: quarantine %s: %s", s->id, rel, strerror(er));
    }
    char parent[PATH_MAX];
    parent_of(rel, parent);
    if (fsync_dirfd_path(s->fd, parent, e) || fsync_dirfd_path(s->fd, "quarantine", e)) return -1;
    return 0;
}

/* ---------------- objects ---------------- */

void object_rel(const char *sha, char out[128]) { snprintf(out, 128, "objects/%.2s/%s", sha, sha); }

static int hash_fd(int fd, char out[OKD_SHA_HEX + 1], long long *size) {
    okd_sha h;
    sha_init(&h);
    char buf[65536];
    long long total = 0;
    if (lseek(fd, 0, SEEK_SET) < 0) return -1;
    for (;;) {
        ssize_t n = read(fd, buf, sizeof buf);
        if (n < 0) {
            if (errno == EINTR) continue;
            return -1;
        }
        if (n == 0) break;
        sha_update(&h, buf, (size_t)n);
        total += n;
    }
    sha_final_hex(&h, out);
    if (size) *size = total;
    return 0;
}

int store_verify_object(okd_store *s, const char *sha, long long size, okd_err *e) {
    char rel[128];
    object_rel(sha, rel);
    int fd = openat(s->fd, rel, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
    if (fd < 0) {
        if (errno == ENOENT) return 0;
        okd_fail(e, "io_error", "store %s: open object: %s", s->id, strerror(errno));
        return -1;
    }
    struct stat st;
    if (fstat(fd, &st) != 0) {
        int er = errno;
        close(fd);
        okd_fail(e, "io_error", "store %s: stat object %s: %s", s->id, sha, strerror(er));
        return -1;
    }
    if (!S_ISREG(st.st_mode)) { close(fd); return -2; }
    char got[OKD_SHA_HEX + 1];
    long long n = 0;
    int rc = hash_fd(fd, got, &n);
    int er = errno;
    close(fd);
    /* A read error proves nothing about the bytes (a transient EIO, a USB hiccup): report it as
     * an I/O error, never as corruption, so that nobody quarantines an intact copy (F2). */
    if (rc != 0) { okd_fail(e, "io_error", "store %s: read object %s: %s", s->id, sha, strerror(er)); return -1; }
    if (strcmp(got, sha) != 0 || (size >= 0 && n != size)) return -2;
    return 1;
}

/* Try real copy-on-write into a new inode. Never open the base writable or link it into tmp.
 * A clone inherits the base's read-only mode. Only chmod the freshly cloned inode; if cloning
 * is unavailable or the clone cannot be prepared, let the verified input take the normal path. */
static int clone_object_tmp(okd_store *s, const char *tmp, int base, int *out, okd_err *e) {
#ifdef __APPLE__
    struct stat src, clone, writable;
    if (fstat(base, &src) || (src.st_flags & (UF_IMMUTABLE | SF_IMMUTABLE | UF_APPEND | SF_APPEND)))
        return 0;
    /* Don't propagate extra data/attributes from outside OKDisk. macOS itself can tag
     * ordinary new files with provenance, which is fine to leave kernel-managed. */
    char attrs[sizeof "com.apple.provenance"];
    ssize_t nattrs = flistxattr(base, attrs, sizeof attrs, 0);
    if (nattrs != 0 && (nattrs != sizeof attrs || memcmp(attrs, "com.apple.provenance", sizeof attrs))) return 0;
    if (fclonefileat(base, s->fd, tmp, CLONE_NOOWNERCOPY) != 0) return 0;
    int ro = openat(s->fd, tmp, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
    int rw = -1;
    if (ro >= 0 && !fstat(ro, &clone) && S_ISREG(clone.st_mode) && clone.st_nlink == 1 &&
        (clone.st_dev != src.st_dev || clone.st_ino != src.st_ino) && !fchmod(ro, 0600)) {
        rw = openat(s->fd, tmp, O_RDWR | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
        if (rw >= 0 && (fstat(rw, &writable) || writable.st_dev != clone.st_dev ||
                        writable.st_ino != clone.st_ino || writable.st_nlink != 1)) {
            close(rw);
            rw = -1;
        }
    }
    if (ro >= 0) close(ro);
    if (rw >= 0) { *out = rw; return 1; }
    if (unlinkat(s->fd, tmp, 0) != 0 && errno != ENOENT) {
        int er = errno;
        return okd_fail(e, okd_errno_code(er), "store %s: discard unusable clone: %s", s->id, strerror(er));
    }
#endif
    return 0;
}

/* Only copy the overlap with the PATCH write; resize is done in the shared finalize loop.
 * Write zero bytes too: skipping them would leave old data in the clone. */
static int write_overlay(int fd, const okd_object_overlay *o, const char *buf, long long pos, ssize_t n) {
    long long start = pos > o->offset ? pos : o->offset;
    long long end = pos + n < o->offset + o->length ? pos + n : o->offset + o->length;
    if (start >= end) return 0;
    if (lseek(fd, (off_t)start, SEEK_SET) < 0) return -1;
    return write_all(fd, buf + (size_t)(start - pos), (size_t)(end - start));
}

/*
 * Hash the authoritative input and fill each store's temp (full stream or clone + overlay),
 * fsync and verify whole temp SHA + size, then link into objects/ (no-replace) and fsync the
 * directory. If expect is non-NULL the stream must hash to it. Already-linked objects on a
 * publication failure are unreferenced and therefore invisible.
 */
static int ingest(okd_store **st, int n, int infd, const char *expect, const okd_object_overlay *overlay,
                  char sha_out[OKD_SHA_HEX + 1], long long *size_out, okd_range_builder *range, okd_err *e) {
    char tmps[OKD_MAX_R][64];
    int fds[OKD_MAX_R], cloned[OKD_MAX_R] = {0}, owned[OKD_MAX_R] = {0};
    int rc = -1, i;
    for (i = 0; i < n; i++) fds[i] = -1;
    for (i = 0; i < n; i++) {
        if (store_injected_failure(st[i]) || okd_failpoint("object_write")) {
            okd_fail(e, "io_error", "store %s: injected write failure", st[i]->id);
            goto out;
        }
        if (mkdirs_at(st[i]->fd, "tmp", e) || tmp_name(tmps[i], e)) goto out;
        if (overlay && overlay->base_fds[i] >= 0) {
            cloned[i] = clone_object_tmp(st[i], tmps[i], overlay->base_fds[i], &fds[i], e);
            if (cloned[i] < 0) goto out;
        }
        if (!cloned[i]) fds[i] = openat(st[i]->fd, tmps[i], O_RDWR | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0600);
        if (fds[i] < 0) {
            int er = errno;
            okd_fail(e, okd_errno_code(er), "store %s: create tmp: %s", st[i]->id, strerror(er));
            goto out;
        }
        owned[i] = 1;
    }
    okd_sha h;
    sha_init(&h);
    long long total = 0;
    char buf[65536];
    for (;;) {
        ssize_t r = read(infd, buf, sizeof buf);
        if (r < 0) {
            if (errno == EINTR) continue;
            okd_fail(e, "io_error", "read input: %s", strerror(errno));
            goto out;
        }
        if (r == 0) break;
        sha_update(&h, buf, (size_t)r);
        if (range) range_feed(range, buf, (size_t)r);
        for (i = 0; i < n; i++) {
            int wr = cloned[i] ? write_overlay(fds[i], overlay, buf, total, r)
                               : write_sparse(fds[i], buf, (size_t)r);
            if (wr != 0) {
                int er = errno;
                okd_fail(e, okd_errno_code(er), "store %s: write object: %s", st[i]->id, strerror(er));
                goto out;
            }
        }
        total += r;
    }
    char sha[OKD_SHA_HEX + 1];
    sha_final_hex(&h, sha);
    if (expect && strcmp(sha, expect) != 0) {
        okd_fail(e, "corrupt", "source object does not match its hash %s", expect);
        goto out;
    }
    for (i = 0; i < n; i++) {
        if (set_sparse_size(fds[i], (off_t)total) != 0 || fsync(fds[i]) != 0) {
            int er = errno;
            okd_fail(e, okd_errno_code(er), "store %s: finalize object: %s", st[i]->id, strerror(er));
            goto out;
        }
        char again[OKD_SHA_HEX + 1];
        long long n2 = 0;
        if (hash_fd(fds[i], again, &n2) != 0 || strcmp(again, sha) || n2 != total) {
            okd_fail(e, "io_error", "store %s: written object failed verification", st[i]->id);
            goto out;
        }
        fchmod(fds[i], 0400);
        close(fds[i]);
        fds[i] = -1;
    }
    char rel[128], parent[64];
    object_rel(sha, rel);
    snprintf(parent, sizeof parent, "objects/%.2s", sha);
    for (i = 0; i < n; i++) {
        if (mkdirs_at(st[i]->fd, parent, e)) goto out;
        if (linkat(st[i]->fd, tmps[i], st[i]->fd, rel, 0) != 0) {
            if (errno != EEXIST) {
                int er = errno;
                okd_fail(e, okd_errno_code(er), "store %s: link object: %s", st[i]->id, strerror(er));
                goto out;
            }
            int v = store_verify_object(st[i], sha, total, e);
            if (v == -2) {
                /* existing copy is proven corrupt and the verified replacement is already durable
                 * in tmp/: only now move the damaged copy aside (preserved), then link */
                if (store_quarantine(st[i], rel, e)) goto out;
                if (linkat(st[i]->fd, tmps[i], st[i]->fd, rel, 0) != 0) {
                    int er = errno;
                    okd_fail(e, okd_errno_code(er), "store %s: link object: %s", st[i]->id, strerror(er));
                    goto out;
                }
            } else if (v == 0) {
                okd_fail(e, "io_error", "store %s: object %s vanished while linking", st[i]->id, sha);
                goto out;
            } else if (v != 1) goto out; /* unreadable existing copy: left in place, reported */
        }
        if (fsync_dirfd_path(st[i]->fd, parent, e)) goto out;
    }
    memcpy(sha_out, sha, sizeof sha);
    if (size_out) *size_out = total;
    rc = 0;
out:
    for (i = 0; i < n; i++) {
        if (fds[i] >= 0) close(fds[i]);
        if (owned[i]) unlinkat(st[i]->fd, tmps[i], 0);
    }
    return rc;
}

int store_put_object_from_fd(okd_store **stores, int n, int infd, const okd_object_overlay *overlay,
                             char sha_out[OKD_SHA_HEX + 1], long long *size_out, okd_range_builder *range, okd_err *e) {
    return ingest(stores, n, infd, NULL, overlay, sha_out, size_out, range, e);
}

int store_copy_object(okd_store *src, okd_store *dst, const char *sha, long long size, okd_err *e) {
    char rel[128], got[OKD_SHA_HEX + 1];
    object_rel(sha, rel);
    int fd = openat(src->fd, rel, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) {
        int er = errno;
        if (er == ENOENT) return okd_fail(e, "replica_unavailable", "store %s: object %s missing", src->id, sha);
        return okd_fail(e, "io_error", "store %s: open object %s: %s", src->id, sha, strerror(er));
    }
    long long n = 0;
    okd_store *d[1] = {dst};
    int rc = ingest(d, 1, fd, sha, NULL, got, &n, NULL, e);
    close(fd);
    if (rc == 0 && size >= 0 && n != size) return okd_fail(e, "corrupt", "object %s size mismatch", sha);
    return rc;
}

/* ---------------- commit records ---------------- */

void commit_rel(const char *dir_id, long long gen, char out[256]) {
    snprintf(out, 256, "dirs/%s/commits/%020lld.json", dir_id, gen);
}

void record_free(okd_record *r) {
    free(r->raw);
    free(r->name);
    free(r->path);
    free(r->idem);
    free(r->new_path);
    memset(r, 0, sizeof *r);
}

/* Parse a small canonical tuple without accepting whitespace, overflow or
 * alternate spellings. The CLI request omits ctime; the core assigns it. */
int attrs_parse(const char *text, long long a[4], int request) {
    for (int i = 0; i < 4; i++) a[i] = -1;
    if (!text || !*text) return 0;
    if (strlen(text) >= OKD_ATTRS_CAP) return -1;
    for (int i = 0; i < (request ? 3 : 4); i++) {
        const char *p = text;
        if (*p == '-') p++;
        if (*p < '0' || *p > '9') return -1;
        char *end;
        errno = 0;
        long long value = strtoll(text, &end, 10);
        char canonical[24];
        int n = snprintf(canonical, sizeof canonical, "%lld", value);
        if (errno || end - text != n || strncmp(text, canonical, (size_t)n) ||
            value < (request && i > 0 ? -2 : -1) || value > (i ? OKD_MAX_ATTR_TIME : 0777) ||
            *end != (i == (request ? 2 : 3) ? 0 : ':')) return -1;
        a[i] = value;
        text = end + 1;
    }
    return a[0] == -1 && a[1] == -1 && a[2] == -1 && a[3] == -1 ? -1 : 0;
}

int attrs_resolve(okd_err *e, char out[OKD_ATTRS_CAP], const char *old, const char *request, int touch) {
    long long a[4], b[4];
    if (attrs_parse(old, a, 0)) return okd_fail(e, "corrupt", "invalid catalog metadata");
    if (attrs_parse(request, b, 1)) return okd_fail(e, "invalid_argument", "invalid metadata request");
    if (!touch && (!request || !*request)) return 0;
    struct timespec ts;
    if (clock_gettime(CLOCK_REALTIME, &ts) || ts.tv_sec < 0 || ts.tv_sec > 4294967295LL)
        return okd_fail(e, "io_error", "cannot get representable metadata update time");
    long long now = (long long)ts.tv_sec * 1000000000LL + ts.tv_nsec;
    if (b[0] >= 0) a[0] = b[0];
    if (b[1] != -1) a[1] = b[1] == -2 ? now : b[1];
    if (b[2] != -1 || touch || a[2] < 0) a[2] = b[2] >= 0 ? b[2] : now;
    a[3] = now > a[3] ? now : (a[3] < OKD_MAX_ATTR_TIME ? a[3] + 1 : a[3]);
    snprintf(out, OKD_ATTRS_CAP, "%lld:%lld:%lld:%lld", a[0], a[1], a[2], a[3]);
    return 0;
}

void attrs_emit(okd_jw *w, const char *attrs) {
    long long a[4];
    if (!attrs || !*attrs || attrs_parse(attrs, a, 0)) return;
    jw_obj(w, "attrs");
    if (a[0] >= 0) jw_int(w, "mode", a[0]);
    static const char *names[] = {"atime", "mtime", "ctime"};
    for (int i = 1; i < 4; i++) {
        if (a[i] < 0) continue;
        jw_obj(w, names[i - 1]);
        jw_int(w, "seconds", a[i] / 1000000000LL);
        jw_int(w, "nanoseconds", a[i] % 1000000000LL);
        jw_end_obj(w);
    }
    jw_end_obj(w);
}

void record_serialize(const okd_record *r, okd_buf *out) {
    okd_jw w;
    jw_init(&w);
    jw_obj(&w, NULL);
    jw_str(&w, "format", r->attrs[0] ? ATTR_COMMIT_FORMAT : COMMIT_FORMAT);
    jw_str(&w, "catalog_id", r->catalog_id);
    jw_str(&w, "dir_id", r->dir_id);
    jw_int(&w, "generation", r->gen);
    jw_str(&w, "parent", r->parent);
    jw_str(&w, "txid", r->txid);
    jw_int(&w, "epoch", r->epoch);
    jw_int(&w, "replicas", r->replicas);
    jw_arr(&w, "stores");
    for (int i = 0; i < r->nstores; i++) jw_str(&w, NULL, r->stores[i]);
    jw_end_arr(&w);
    jw_str(&w, "op", r->op);
    jw_str(&w, "name", r->name ? r->name : "");
    jw_str(&w, "path", r->path ? r->path : "");
    jw_str(&w, "object", r->object);
    jw_int(&w, "size", r->size);
    jw_str(&w, "idempotency_key", r->idem ? r->idem : "");
    jw_str(&w, "prepare", r->prepare);
    jw_str(&w, "old_store", r->old_store);
    jw_str(&w, "new_store", r->new_store);
    jw_str(&w, "transition", r->transition);
    jw_int(&w, "time", r->time);
    /* v2 fields: only present on the records that use them, so v1 records keep their exact bytes */
    if (r->new_path && *r->new_path) jw_str(&w, "new_path", r->new_path);
    if (r->trash[0]) jw_str(&w, "trash", r->trash);
    if (r->attrs[0]) jw_str(&w, "attrs", r->attrs);
    jw_end_obj(&w);
    buf_reset(out);
    buf_put(out, w.b.p, w.b.len);
    buf_put(out, "\n", 1);
    jw_free(&w);
}

static int copy_hex(char *dst, const char *src, size_t n, int allow_empty) {
    if (!src) return -1;
    if (allow_empty && !*src) { dst[0] = 0; return 0; }
    if (!is_hex_id(src, n)) return -1;
    memcpy(dst, src, n + 1);
    return 0;
}

int record_parse(const char *raw, size_t n, okd_record *r, okd_err *e) {
    memset(r, 0, sizeof *r);
    jnode *j = json_parse(raw, n, e);
    if (!j) return okd_fail(e, "corrupt", "commit record is not valid JSON");
    const char *fmt = jstr(j, "format"), *op = jstr(j, "op"), *name = jstr(j, "name"),
               *path = jstr(j, "path"), *idem = jstr(j, "idempotency_key"), *npath = jstr(j, "new_path"),
               *trash = jstr(j, "trash");
    const jnode *stores = jget(j, "stores");
    int av = fmt && !strcmp(fmt, ATTR_COMMIT_FORMAT);
    const char *attrs = jstr(j, "attrs");
    long long avalue[4];
    int ok = fmt && (av || !strcmp(fmt, COMMIT_FORMAT)) && op && name && path && idem && stores &&
             stores->t == JN_ARR;
    if (av) {
        if (!attrs || !*attrs || attrs_parse(attrs, avalue, 0) || avalue[2] < 0 || avalue[3] < 0) ok = 0;
        else strcpy(r->attrs, attrs);
    } else if (jget(j, "attrs")) ok = 0;
    /* optional v2 fields: when present they must be strings */
    if ((jget(j, "new_path") && !npath) || (jget(j, "trash") && !trash)) ok = 0;
    if (!npath) npath = "";
    if (ok && trash && *trash && !is_hex_id(trash, OKD_ID_HEX)) ok = 0;
    if (ok && trash && *trash) memcpy(r->trash, trash, OKD_ID_HEX + 1);
    ok = ok && !copy_hex(r->catalog_id, jstr(j, "catalog_id"), OKD_ID_HEX, 0) &&
         !copy_hex(r->dir_id, jstr(j, "dir_id"), OKD_ID_HEX, 0) &&
         !copy_hex(r->parent, jstr(j, "parent"), OKD_SHA_HEX, 1) &&
         !copy_hex(r->txid, jstr(j, "txid"), OKD_ID_HEX, 0) &&
         !copy_hex(r->object, jstr(j, "object"), OKD_SHA_HEX, 1) &&
         !copy_hex(r->prepare, jstr(j, "prepare"), OKD_SHA_HEX, 1) &&
         !copy_hex(r->old_store, jstr(j, "old_store"), OKD_ID_HEX, 1) &&
         !copy_hex(r->new_store, jstr(j, "new_store"), OKD_ID_HEX, 1) &&
         !copy_hex(r->transition, jstr(j, "transition"), OKD_ID_HEX, 1) &&
         !jint(j, "generation", &r->gen) && !jint(j, "epoch", &r->epoch) &&
         !jint(j, "replicas", &r->replicas) && !jint(j, "size", &r->size) && !jint(j, "time", &r->time);
    if (ok) {
        ok = r->gen >= 1 && r->epoch >= 1 && r->replicas >= 1 && r->replicas <= OKD_MAX_R && r->size >= 0 &&
             (r->gen == 1) == (r->parent[0] == 0) && strlen(op) < sizeof r->op;
    }
    if (ok) {
        for (const jnode *k = stores->kids; k; k = k->next) {
            if (k->t != JN_STR || !is_hex_id(k->s, OKD_ID_HEX) || r->nstores >= OKD_MAX_R) { ok = 0; break; }
            for (int i = 0; i < r->nstores; i++)
                if (!strcmp(r->stores[i], k->s)) ok = 0; /* duplicate member */
            memcpy(r->stores[r->nstores++], k->s, OKD_ID_HEX + 1);
        }
        ok = ok && r->nstores == r->replicas;
    }
    if (ok) {
        strcpy(r->op, op);
        if (!strcmp(op, "create")) ok = valid_name(name) && r->gen == 1;
        else if (!strcmp(op, "put")) ok = valid_logical_path(path) && r->object[0];
        else if (!strcmp(op, "put_excl")) ok = valid_logical_path(path) && r->object[0] && *idem;
        else if (!strcmp(op, "file_attrs") || !strcmp(op, "folder_attrs"))
            ok = av && valid_logical_path(path) && !r->object[0] && !r->size && !*idem;
        else if (!strcmp(op, "rmdir") || !strcmp(op, "rmdir_grouped")) ok = valid_logical_path(path) && !r->object[0] && r->size == 0 && !*idem;
        else if (!strcmp(op, "delete")) ok = valid_logical_path(path);
        else if (!strcmp(op, "assign")) ok = r->old_store[0] && r->new_store[0] && r->transition[0];
        else if (!strcmp(op, "trash") || !strcmp(op, "trash_folder") || !strcmp(op, "trash_subtree") || !strcmp(op, "folder_create"))
            ok = valid_logical_path(path);
        else if (!strcmp(op, "folder_rename"))
            ok = valid_logical_path(path) && valid_logical_path(npath) && !logical_within(npath, path) &&
                 !logical_within(path, npath);
        else if (!strcmp(op, "move"))
            ok = valid_logical_path(path) && valid_logical_path(npath) && !logical_within(npath, path) &&
                 !r->object[0] && r->size == 0 && !*idem;
        else if (!strcmp(op, "restore")) ok = valid_logical_path(path) && r->trash[0];
        else if (!strcmp(op, "dir_rename")) ok = valid_name(name);
        else if (!strcmp(op, "dir_trash")) ok = 1;
        else if (!strcmp(op, "dir_restore")) ok = valid_name(name) && r->trash[0];
        else if (!strcmp(op, "trash_purge") || !strcmp(op, "dir_purge") || !strcmp(op, "trash_empty"))
            ok = (!!r->trash[0] == (strcmp(op, "trash_empty") != 0)) &&
                 !*name && !*path && !r->object[0] && !r->size && !*idem;
        else ok = 0;
        /* v2 fields belong to exactly the operations that use them */
        if (av && strcmp(op, "put") && strcmp(op, "put_excl") && strcmp(op, "folder_create") &&
            strcmp(op, "file_attrs") && strcmp(op, "folder_attrs")) ok = 0;
        if (*npath && strcmp(op, "folder_rename") && strcmp(op, "move")) ok = 0;
        if (r->trash[0] && strcmp(op, "restore") && strcmp(op, "dir_restore") && strcmp(op, "trash_purge") &&
            strcmp(op, "dir_purge")) ok = 0;
        if (*idem && !valid_idem_key(idem)) ok = 0;
    }
    if (ok) {
        r->name = strdup(name);
        r->path = strdup(path);
        r->new_path = *npath ? strdup(npath) : NULL;
        r->idem = strdup(idem);
        r->raw = malloc(n + 1);
        if (r->raw) { memcpy(r->raw, raw, n); r->raw[n] = 0; }
        r->rawlen = n;
        sha_hex(raw, n, r->hash);
    }
    json_free(j);
    if (!ok) {
        record_free(r);
        return okd_fail(e, "corrupt", "commit record failed validation");
    }
    return 0;
}

int store_read_commit(okd_store *s, const char *dir_id, long long gen, okd_record *r, okd_err *e) {
    char rel[256];
    commit_rel(dir_id, gen, rel);
    okd_buf b;
    buf_init(&b);
    int rc = read_file_at(s->fd, rel, OKD_MAX_RECORD, &b, e);
    if (rc <= 0) { buf_free(&b); return rc; }
    if (record_parse(b.p, b.len, r, e) != 0) { buf_free(&b); return -1; }
    buf_free(&b);
    if (strcmp(r->dir_id, dir_id) != 0 || r->gen != gen) {
        record_free(r);
        okd_fail(e, "corrupt", "commit record %s does not match its slot", rel);
        return -1;
    }
    return 1;
}

/*
 * Every sealed commit record carries a fresh random 128-bit txid (mutate, mkdir and rebalance
 * each draw one; nothing re-seals a txid with other content). Two records that differ in bytes but
 * agree on catalog, directory, generation and txid therefore cannot both be genuine: one of them is
 * a damaged copy of the same transaction. A record of a divergent history (a fork) has its own txid.
 */
int record_same_transaction(const okd_record *a, const okd_record *b) {
    return !strcmp(a->catalog_id, b->catalog_id) && !strcmp(a->dir_id, b->dir_id) && a->gen == b->gen &&
           !strcmp(a->txid, b->txid);
}
