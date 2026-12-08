/* Read-only snapshot of effective capacity for one live directory. */
#include "okd.h"
#include "capacity.h"
#include <errno.h>
#include <fcntl.h>
#include <inttypes.h>

#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#ifdef __APPLE__
#include <sys/mount.h>
#else
#include <sys/statvfs.h>
#endif
#include <unistd.h>

static int64_t smaller(int64_t a, int64_t b) { return a < b ? a : b; }
static int64_t left(int64_t a, int64_t b) { return a > b ? a - b : 0; }

/* Saturate before multiplying; rounding down later can only understate the capacity.
 * Stay within the exact signed integer range used by the CLI and the HTTP consumer. */
static int64_t bytes(uintmax_t blocks, uintmax_t unit) {
    if (!unit) return 0;
    return blocks > INT64_MAX / unit ? INT64_MAX : (int64_t)(blocks * unit);
}

static int64_t known(uint64_t n, uint64_t unit) {
    /* An unknown counter is not evidence of free blocks or inodes. */
    return n == UINT64_MAX ? 0 : bytes(n, unit);
}

okd_capacity capacity_from_counts(okd_space_counts v) {
    okd_capacity r;
    r.total_bytes = known(v.blocks, v.unit);
    r.free_bytes = smaller(r.total_bytes, known(v.bfree, v.unit));
    r.avail_bytes = smaller(r.free_bytes, known(v.bavail, v.unit));
    r.total_files = known(v.files, 1);
    r.free_files = smaller(r.total_files, known(v.ffree, 1));
    r.avail_files = smaller(r.free_files, known(v.favail, 1));
    return r;
}

static void limit(okd_capacity *a, okd_capacity b) {
    a->total_bytes = smaller(a->total_bytes, b.total_bytes);
    a->free_bytes = smaller(a->free_bytes, b.free_bytes);
    a->avail_bytes = smaller(a->avail_bytes, b.avail_bytes);
    a->total_files = smaller(a->total_files, b.total_files);
    a->free_files = smaller(a->free_files, b.free_files);
    a->avail_files = smaller(a->avail_files, b.avail_files);
}

okd_capacity capacity_estimate(const okd_space_sample *members, int count,
                               const okd_space_sample *state, const okd_space_sample *stage,
                               int64_t reserve, int64_t budget, int64_t scratch) {
    if (count < 1 || count > OKD_MAX_R) return (okd_capacity){0};
    okd_capacity r = {INT64_MAX, INT64_MAX, INT64_MAX, INT64_MAX, INT64_MAX, INT64_MAX};
    int writable = state->writable && stage->writable;
    int64_t stage_bytes = left(left(stage->cap.avail_bytes, reserve), scratch);
    int stage_inodes = stage->dev == state->dev ? 3 : 2; /* allow a catalog journal on a shared fs */
    for (int i = 0; i < count; i++) {
        okd_capacity g = members[i].cap;
        int copies = 0;
        for (int j = 0; j < count; j++) {
            if (members[j].dev != members[i].dev) continue;
            copies++;
            limit(&g, members[j].cap); /* a lower snapshot wins if free space moved */
        }
        writable = writable && members[i].writable;
        int shared = members[i].dev == stage->dev;
        /* Allow an object, its possible new hash bucket, and prepare + commit per replica. */
        int inodes = 4 * copies;
        int64_t avail_bytes = g.avail_bytes / copies;
        int64_t avail_inodes = g.avail_files;
        if (shared) {
            /* On the shared fs replicas and the upload body draw from the same
             * pool, after leaving room for the maximum PATCH scratch file. */
            avail_bytes = left(left(smaller(g.avail_bytes, stage->cap.avail_bytes), reserve), scratch) / (copies + 1);
            avail_inodes = left(smaller(avail_inodes, stage->cap.avail_files), 2);
        }
        if (members[i].dev == state->dev) avail_inodes = left(avail_inodes, 1);
        limit(&r, (okd_capacity){g.total_bytes / copies, g.free_bytes / copies, avail_bytes,
                                g.total_files / inodes, g.free_files / inodes, avail_inodes / inodes});
    }
    /* PATCH admission reserves its configured scratch bound plus the request body.
     * Physically, a PATCH can also need the body and the scratch file at once. */
    r.avail_bytes = smaller(r.avail_bytes, smaller(stage_bytes, left(budget, scratch)));
    if (!writable || !state->cap.avail_bytes || !state->cap.avail_files ||
        stage->cap.avail_files < stage_inodes || !r.avail_files || !r.avail_bytes)
        r.avail_bytes = r.avail_files = 0;
    return r;
}

static int sample_fd(int fd, okd_space_sample *s) {
    struct stat info;
    if (fd < 0 || fstat(fd, &info)) return -1;
#ifdef __APPLE__
    /* Darwin statvfs narrows filesystem counters to 32 bits. fstatfs uses
     * 64-bit counters and has just one free-inode count. */
    struct statfs v;
    if (fstatfs(fd, &v)) return -1;
    okd_space_counts raw = {v.f_bsize, v.f_blocks, v.f_bfree, v.f_bavail, v.f_files, v.f_ffree, v.f_ffree};
    int readonly = v.f_flags & MNT_RDONLY;
#else
    struct statvfs v;
    if (fstatvfs(fd, &v)) return -1;
#define COUNT(field, type) (v.field == (type)-1 ? UINT64_MAX : (uint64_t)v.field)
    okd_space_counts raw = {v.f_frsize ? v.f_frsize : v.f_bsize,
        COUNT(f_blocks, fsblkcnt_t), COUNT(f_bfree, fsblkcnt_t), COUNT(f_bavail, fsblkcnt_t),
        COUNT(f_files, fsfilcnt_t), COUNT(f_ffree, fsfilcnt_t), COUNT(f_favail, fsfilcnt_t)};
#undef COUNT
    int readonly = v.f_flag & ST_RDONLY;
#endif
    s->dev = info.st_dev;
    s->writable = !readonly && !faccessat(fd, ".", W_OK | X_OK, 0);
    s->cap = capacity_from_counts(raw);
    return 0;
}

static int sample_path(const char *path, okd_space_sample *s, int state) {
    int fd = open(path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    int rc = sample_fd(fd, s);
    if (!rc && state && faccessat(fd, "okdisk.db", W_OK, 0)) s->writable = 0;
    if (!rc && !state) {
        /* The service's disk-reserve policy samples the parent (tmp root).
         * Do not claim capacity if uploads was mounted on a different fs. */
        int parent = openat(fd, "..", O_RDONLY | O_DIRECTORY | O_CLOEXEC);
        okd_space_sample tmp;
        if (sample_fd(parent, &tmp) || tmp.dev != s->dev) s->writable = 0;
        else limit(&s->cap, tmp.cap);
        if (parent >= 0) close(parent);
    }
    if (fd >= 0) close(fd);
    return rc;
}

static void check_store_dir(int store, const char *path, int optional, okd_space_sample *s) {
    okd_space_sample d;
    int fd = openat(store, path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0 && optional && errno == ENOENT) return; /* prepare is created on first mutation */
    if (sample_fd(fd, &d) || d.dev != s->dev) s->writable = 0;
    else {
        s->writable = s->writable && d.writable;
        limit(&s->cap, d.cap);
    }
    if (fd >= 0) close(fd);
}

static int nonnegative(const char *s, int64_t *n) {
    if (!*s || strspn(s, "0123456789") != strlen(s)) return -1;
    errno = 0;
    intmax_t i = strtoimax(s, NULL, 10);
    if (errno || i > INT64_MAX) return -1;
    *n = (int64_t)i;
    return 0;
}

int op_capacity(okd_ctx *c, const char *dir_id, const char *staging, const char *reserve_str,
                const char *budget_str, const char *scratch_str) {
    int64_t reserve, budget, scratch;
    if (nonnegative(reserve_str, &reserve) || nonnegative(budget_str, &budget) || nonnegative(scratch_str, &scratch))
        return okd_fail(&c->err, "invalid_argument", "invalid staging capacity inputs");
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1;
    okd_capacity r = {0};
    okd_store *ms[OKD_MAX_R];
    if (d.nmembers != d.replicas || d.nmembers < 1 || d.nmembers > OKD_MAX_R ||
        strcmp(c->kind, "authoritative") || strcmp(d.state, "ok") || d.has_pending ||
        load_member_stores(c, d.members, d.nmembers, ms, 0, 1)) goto report;
    for (int i = 0; i < d.nmembers; i++)
        if (verify_member_fence(c, &d, ms[i], &c->err)) goto report;
    okd_proof pf;
    if (proof_dir(c, &d, PROOF_WRITE, &pf)) goto report;

    okd_space_sample state = {0}, stage = {0}, members[OKD_MAX_R];
    if (sample_path(c->state_dir, &state, 1)) state = (okd_space_sample){0};
    if (sample_path(staging, &stage, 0)) stage = (okd_space_sample){0};
    char dir[80], commits[80], prepare[80];
    snprintf(dir, sizeof(dir), "dirs/%s", d.id);
    snprintf(commits, sizeof(commits), "dirs/%s/commits", d.id);
    snprintf(prepare, sizeof(prepare), "dirs/%s/prepare", d.id);
    for (int i = 0; i < d.nmembers; i++) {
        int fd = ms[i]->fd;
        if (sample_fd(fd, &members[i])) goto report;
        check_store_dir(fd, "tmp", 0, &members[i]);
        check_store_dir(fd, "objects", 0, &members[i]);
        check_store_dir(fd, dir, 0, &members[i]);
        check_store_dir(fd, commits, 0, &members[i]);
        check_store_dir(fd, prepare, 1, &members[i]);
    }
    r = capacity_estimate(members, d.nmembers, &state, &stage, reserve, budget, scratch);
report:
    memset(&c->err, 0, sizeof(c->err));
    jw_int(&c->out, "total_bytes", r.total_bytes);
    jw_int(&c->out, "free_bytes", r.free_bytes);
    jw_int(&c->out, "available_bytes", r.avail_bytes);
    jw_int(&c->out, "total_files", r.total_files);
    jw_int(&c->out, "free_files", r.free_files);
    jw_int(&c->out, "available_files", r.avail_files);
    return 0;
}
