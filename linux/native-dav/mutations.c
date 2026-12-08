/* Only private transfer files are opened here; the catalog and replicas are
 * mutated solely by okdiskctl. The caller serializes all DAV writes. */
#if defined(__linux__) && !defined(_GNU_SOURCE)
#define _GNU_SOURCE
#endif
#define _POSIX_C_SOURCE 200809L
#define _XOPEN_SOURCE 700
#if defined(__APPLE__) && !defined(_DARWIN_C_SOURCE)
#define _DARWIN_C_SOURCE
#endif
#if defined(__linux__) && !defined(_FILE_OFFSET_BITS)
#define _FILE_OFFSET_BITS 64
#endif
#include "mutations.h"
#include "nd_meta.h"
#include "store.h"
#include "../core/okd.h"

#include <errno.h>
#include <fcntl.h>
#include <inttypes.h>
#include <spawn.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <unistd.h>

extern char **environ;

#define MAX_CTL_OUTPUT (64u * 1024u)
#define MAX_COPY_NODES 4096u
#define MAX_TREE_DEPTH 128u
#define MAX_DAV_PATH (1 + 255 + 1 + OKD_MAX_PATH)
#define STAGE_PREFIX ".okdisk-dav-stage-"

static char *state_dir, *companion;
static uint64_t byte_limit;

int nd_mutations_init(const char *state, uint64_t max_bytes, const char *ctl_path)
{
    if (!state || !ctl_path) return -1;
    char *s = realpath(state, NULL), *p = realpath(ctl_path, NULL);
    struct stat st;
    if (!s || !p || stat(s, &st) || !S_ISDIR(st.st_mode) ||
        stat(p, &st) || !S_ISREG(st.st_mode) || access(p, X_OK)) {
        free(s);
        free(p);
        return -1;
    }
    free(state_dir);
    free(companion);
    state_dir = s;
    companion = p;
    byte_limit = max_bytes <= INT64_MAX ? max_bytes : INT64_MAX;
    return 0;
}

static int error_status(const char *code)
{
    if (!code) return 500;
    if (!strcmp(code, "too_large")) return 413;
    if (!strcmp(code, "precondition_failed") || !strcmp(code, "not_sync")) return 412;
    if (!strcmp(code, "not_found") || !strcmp(code, "dir_not_found")) return 404;
    if (!strcmp(code, "not_directory") || !strcmp(code, "is_directory") ||
        !strcmp(code, "conflict") || !strcmp(code, "exists") || !strcmp(code, "not_empty")) return 409;
    if (!strcmp(code, "invalid_path") || !strcmp(code, "invalid_argument") ||
        !strcmp(code, "unsafe_path")) return 400;
    if (!strcmp(code, "refused")) return 403;
    if (!strcmp(code, "insufficient_storage") || !strcmp(code, "no_space")) return 507;
    if (!strcmp(code, "replica_unavailable") || !strcmp(code, "replica_stale") ||
        !strcmp(code, "insufficient_stores") || !strcmp(code, "locked") ||
        !strcmp(code, "in_doubt") || !strcmp(code, "frozen") || !strcmp(code, "read_only") ||
        !strcmp(code, "not_initialized") || !strcmp(code, "unavailable") ||
        !strcmp(code, "busy")) return 503;
    return 500;
}

/* No shell, PATH search, request-derived options, or unbounded captured output.
 * Drain even if the JSON is too large so the worker can complete its commit. */
static int ctl_args(const char *op, const char *a, const char *b, const char *arg,
                    const char *d, const char *e, jnode **out)
{
    if (out) *out = NULL;
    char *buf = malloc(MAX_CTL_OUTPUT);
    if (!buf) return 500;
    int p[2];
#ifdef __linux__
    if (pipe2(p, O_CLOEXEC)) { free(buf); return 500; }
#else
    if (pipe(p)) { free(buf); return 500; }
#endif
    /* Use private descriptors above all standard descriptors. */
    int rd = fcntl(p[0], F_DUPFD_CLOEXEC, 3), wr = fcntl(p[1], F_DUPFD_CLOEXEC, 3);
    close(p[0]);
    close(p[1]);
    if (rd < 0 || wr < 0) {
        if (rd >= 0) close(rd);
        if (wr >= 0) close(wr);
        free(buf);
        return 500;
    }
    posix_spawn_file_actions_t fa;
    int rc = posix_spawn_file_actions_init(&fa);
    pid_t pid;
    if (!rc) {
        rc = posix_spawn_file_actions_addopen(&fa, STDIN_FILENO, "/dev/null", O_RDONLY, 0);
        if (!rc) rc = posix_spawn_file_actions_addopen(&fa, STDERR_FILENO, "/dev/null", O_WRONLY, 0);
        if (!rc) rc = posix_spawn_file_actions_adddup2(&fa, wr, STDOUT_FILENO);
        if (!rc) rc = posix_spawn_file_actions_addclose(&fa, wr);
        if (!rc) rc = posix_spawn_file_actions_addclose(&fa, rd);
        char *argv[] = {companion, "--state", state_dir, (char *)op,
                        (char *)a, (char *)b, (char *)arg, (char *)d, (char *)e, NULL};
        if (!rc) rc = posix_spawn(&pid, companion, &fa, NULL, argv, environ);
        posix_spawn_file_actions_destroy(&fa);
    }
    close(wr);
    if (rc) { close(rd); free(buf); return 503; }

    char transfer[4096];
    size_t used = 0;
    int invalid = 0, status;
    for (;;) {
        ssize_t n = read(rd, transfer, sizeof transfer);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) { if (n < 0) invalid = 1; break; }
        if ((size_t)n > MAX_CTL_OUTPUT - used) invalid = 1;
        if (!invalid) { memcpy(buf + used, transfer, (size_t)n); used += (size_t)n; }
    }
    close(rd);
    pid_t waited;
    do { waited = waitpid(pid, &status, 0); } while (waited < 0 && errno == EINTR);
    okd_err err = {0};
    jnode *res = !invalid && waited == pid && WIFEXITED(status) && used
        ? json_parse(buf, used, &err) : NULL;
    free(buf);
    const jnode *ok = res ? jget(res, "ok") : NULL;
    rc = 500;
    if (ok && ok->t == JN_BOOL) {
        if (!ok->b && WEXITSTATUS(status) != 0) rc = error_status(jstr(res, "error"));
        if (ok->b && WEXITSTATUS(status) == 0) {
            rc = 0;
            if (out) { *out = res; res = NULL; }
        }
    }
    json_free(res);
    return rc;
}

static int ctl(const char *op, const char *a, const char *b, const char *arg, jnode **out)
{
    return ctl_args(op, a, b, arg, NULL, NULL, out);
}

/* A resource below a top-level directory; no translation of '%' here. */
static const char *relative(const char *p)
{
    if (!p || p[0] != '/') return NULL;
    const char *slash = strchr(p + 1, '/');
    return slash && slash != p + 1 && slash[1] ? slash + 1 : NULL;
}

static int valid_path(const char *p)
{
    if (!p || p[0] != '/' || strlen(p) > MAX_DAV_PATH) return 0;
    if (!p[1]) return 1;
    const char *slash = strchr(p + 1, '/');
    if (!slash) return strlen(p + 1) <= 255 && valid_logical_path(p + 1);
    size_t n = (size_t)(slash - p - 1);
    char top[256];
    if (!n || n >= sizeof top) return 0;
    memcpy(top, p + 1, n);
    top[n] = 0;
    return valid_logical_path(top) && valid_logical_path(slash + 1);
}

#define NS_PER_SECOND INT64_C(1000000000)

static int digit(char c) { return c >= '0' && c <= '9'; }

/* Bounded ASCII decimal, with no signs, exponents or locale-specific digits. */
static int64_t decimal(const char **in, const char *end, int64_t max)
{
    const char *p = *in;
    if (p == end || !digit(*p)) return -1;
    int64_t n = 0;
    do {
        int d = *p++ - '0';
        if (n > max / 10 || (n == max / 10 && d > max % 10)) return -1;
        n = n * 10 + d;
    } while (p != end && digit(*p));
    *in = p;
    return n;
}

static int field(const char *p, size_t len)
{
    const char *end = p + len;
    int n = (int)decimal(&p, end, 9999);
    return p == end ? n : -1;
}

static int leap(int y) { return y % 4 == 0 && (y % 100 != 0 || y % 400 == 0); }

/* RFC 1123 / IMF-fixdate with GMT or an RFC 822 numeric UTC offset. Use
 * bounded Gregorian arithmetic instead of process TZ, locale or time_t. */
static int64_t date_seconds(const char *s, size_t len)
{
    static const char *const months[] = {"Jan", "Feb", "Mar", "Apr", "May", "Jun",
        "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"};
    static const char *const weekdays[] = {"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"};
    static const int days[] = {31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31};
    if ((len != 29 && len != 31) || memcmp(s + 3, ", ", 2) || s[7] != ' ' || s[11] != ' ' ||
        s[16] != ' ' || s[19] != ':' || s[22] != ':' || s[25] != ' ') return -1;
    int day = field(s + 5, 2), y = field(s + 12, 4), hour = field(s + 17, 2),
        min = field(s + 20, 2), sec = field(s + 23, 2), mon = 0;
    while (mon < 12 && memcmp(s + 8, months[mon], 3)) mon++;
    if (y < 1969 || y > 2106 || mon == 12 || day < 1 || day > days[mon] + (mon == 1 && leap(y)) ||
        hour < 0 || hour > 23 || min < 0 || min > 59 || sec < 0 || sec > 59) return -1;
    int offset = 0;
    if (len == 31) {
        int h = field(s + 27, 2), m = field(s + 29, 2);
        if ((s[26] != '+' && s[26] != '-') || h < 0 || h > 23 || m < 0 || m > 59) return -1;
        offset = (h * 60 + m) * 60 * (s[26] == '+' ? 1 : -1);
    } else if (memcmp(s + 26, "GMT", 3) && memcmp(s + 26, "UTC", 3)) return -1;
    int elapsed = y == 1969 ? -365 : 0;
    for (int year = 1970; year < y; year++) elapsed += 365 + leap(year);
    for (int month = 0; month < mon; month++) elapsed += days[month] + (month == 1 && leap(y));
    elapsed += day - 1;
    if (memcmp(s, weekdays[((elapsed + 4) % 7 + 7) % 7], 3)) return -1;
    return (int64_t)elapsed * 86400 + hour * 3600 + min * 60 + sec - offset;
}

int nd_parse_mtime(const char *value, int header, int64_t *ns)
{
    if (!value) return 400;
    const char *ws = header ? " \t" : " \t\r\n";
    const char *p = value + strspn(value, ws), *end = p + strlen(p);
    while (end > p && strchr(ws, end[-1])) end--;
    int64_t frac = 0, max = OKD_MAX_ATTR_TIME / NS_PER_SECOND;
    int64_t sec;
    if (p != end && digit(*p)) {
        sec = decimal(&p, end, max);
        if (!header && p != end && *p == '.') {
            const char *start = ++p;
            frac = decimal(&p, end, NS_PER_SECOND - 1);
            if (frac < 0 || p - start > 9) return 400;
            for (ptrdiff_t i = p - start; i < 9; i++) frac *= 10;
        }
        if (p != end) return 400;
    } else sec = header ? -1 : date_seconds(p, (size_t)(end - p));
    if (sec < 0 || sec > max || frac > OKD_MAX_ATTR_TIME - sec * NS_PER_SECOND) return 400;
    *ns = sec * NS_PER_SECOND + frac;
    return 0;
}

static int within(const char *p, const char *root)
{
    size_t n = strlen(root);
    return !strncmp(p, root, n) && (p[n] == '/' || !p[n]);
}

static int lookup(const char *path, int children, nd_listing *out)
{
    memset(out, 0, sizeof *out);
    int rc = nd_lookup(path, children, out);
    if (!rc) return 0;
    if (rc == 1 || rc == 404 || rc == -404) return 404;
    return rc >= 400 && rc <= 599 ? rc : 500;
}

/* Store snapshots (including top-level parents) use canonical DAV paths.
 * Only CLI operands should use share-relative paths. */
static int valid_item(const nd_item *i, const char *dav)
{
    return i->dir_id && is_hex_id(i->dir_id, OKD_ID_HEX) && i->path &&
        !strcmp(i->path, dav) && (i->collection || (i->sha && is_hex_id(i->sha, OKD_SHA_HEX)));
}

/* Core merges -1 fields with existing mode and atime, and owns ctime. A
 * generation guard pins follow-up writes to the PUT/MKCOL operation's result. */
static int set_mtime(const char *dir, const char *rel, int collection, int64_t ns, long long gen)
{
    if (ns < 0 || ns > OKD_MAX_ATTR_TIME) return 400;
    char attrs[OKD_ATTRS_CAP], guard[24] = "";
    snprintf(attrs, sizeof attrs, "-1:-1:%" PRId64, ns);
    if (gen > 0) snprintf(guard, sizeof guard, "%lld", gen);
    return ctl_args("setattrs", dir, rel, collection ? "folder" : "file", attrs, guard, NULL);
}

int nd_set_mtime(const char *path, int64_t ns)
{
    if (!state_dir) return 500;
    if (!valid_path(path)) return 400;
    const char *rel = relative(path);
    if (!rel) return 403;
    nd_listing item;
    int rc = lookup(path, 0, &item);
    if (!rc && !valid_item(&item.self, path)) rc = 500;
    if (!rc) rc = set_mtime(item.self.dir_id, rel, item.self.collection, ns, 0);
    nd_free(&item);
    return rc;
}

static int parent(const char *path, nd_listing *out)
{
    char pp[MAX_DAV_PATH + 1];
    size_t n = (size_t)(strrchr(path, '/') - path);
    memcpy(pp, path, n);
    pp[n] = 0;
    int rc = lookup(pp, 0, out);
    if (rc) return rc == 404 ? 409 : rc;
    if (!out->self.collection) return 409;
    return valid_item(&out->self, pp) ? 0 : 500;
}

/* Best available snapshot guard for existing resources. okdiskctl has an atomic
 * absent-only PUT, but no generic expected-revision full PUT/MOVE/DELETE. */
static int unchanged(const char *path, const nd_item *before)
{
    nd_listing now;
    int rc = lookup(path, 0, &now);
    if (rc == 404) rc = before ? 412 : 0;
    else if (!rc) {
        const nd_item *i = &now.self;
        if (!before || !valid_item(i, path) || strcmp(i->dir_id, before->dir_id) ||
            i->collection != before->collection || i->mtime != before->mtime ||
            (!i->collection && (i->size != before->size || strcmp(i->sha, before->sha)))) rc = 412;
    }
    nd_free(&now);
    return rc;
}

static int io_status(void)
{
    return errno == ENOSPC || errno == EDQUOT || errno == EFBIG ? 507 : 500;
}

typedef struct {
    char *dir, *file;
} scratch;

static void scratch_free(scratch *s)
{
    if (s->file) unlink(s->file);
    if (s->dir) rmdir(s->dir);
    free(s->file);
    free(s->dir);
}

static int scratch_init(scratch *s)
{
    const char suffix[] = "/.dav-write-XXXXXX";
    size_t n = strlen(state_dir) + sizeof suffix;
    char *dir = malloc(n);
    if (!dir) return 500;
    snprintf(dir, n, "%s%s", state_dir, suffix);
    if (!mkdtemp(dir)) { int rc = io_status(); free(dir); return rc; }
    s->dir = dir;
    n = strlen(dir) + sizeof "/content";
    s->file = malloc(n);
    if (!s->file) return 500;
    snprintf(s->file, n, "%s/content", dir);
    return 0;
}

static int stage_write_all(int fd, const void *buf, size_t n)
{
    const unsigned char *p = buf;
    while (n) {
        size_t chunk = n < 65536 ? n : 65536;
        ssize_t r = write(fd, p, chunk);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) return r < 0 ? io_status() : 500;
        p += r;
        n -= (size_t)r;
    }
    return 0;
}

/* Read/hash exactly the expected bytes; neither a short read nor trailing
 * content is accepted. Optionally spool to our own private regular file. */
static int verify_stream(FILE *in, uint64_t size, int fd, char sha[OKD_SHA_HEX + 1])
{
    okd_sha hash;
    sha_init(&hash);
    unsigned char chunk[32768];
    while (size) {
        size_t want = size < sizeof chunk ? (size_t)size : sizeof chunk;
        size_t got = fread(chunk, 1, want, in);
        if (got != want) return 500;
        sha_update(&hash, chunk, got);
        if (fd >= 0) {
            int rc = stage_write_all(fd, chunk, got);
            if (rc) return rc;
        }
        size -= got;
    }
    if (fgetc(in) != EOF || ferror(in)) return 500;
    sha_final_hex(&hash, sha);
    return 0;
}

static int put_file(const char *dir, const char *path, const char *file, int absent,
                    uint64_t size, const char *sha, int *committed, long long *gen)
{
    jnode *res = NULL;
    int rc = ctl(absent ? "put-if-absent" : "put", dir, path, file, &res);
    if (!rc) {
        if (committed) *committed = 1;
        long long written;
        const char *hash = jstr(res, "sha256"), *returned_path = jstr(res, "path");
        if (!hash || strcmp(hash, sha) || !returned_path || strcmp(returned_path, path) ||
            jint(res, "size", &written) || written < 0 || (uint64_t)written != size ||
            (gen && (jint(res, "generation", gen) || *gen <= 0))) rc = 500;
    }
    json_free(res);
    return rc;
}

static int put(const nd_request *r, const char *path, const nd_item *before, const char *dir,
               long long *gen)
{
    scratch tmp = {0};
    uint64_t size = r ? (uint64_t)r->body_len : 0;
    const char *file = r ? r->upload_path : NULL;
    char sha[OKD_SHA_HEX + 1];
    int rc = size > byte_limit ? 413 : 0;
    if (rc) return rc;
    if (file) {
        int fd = open(file, O_RDONLY | O_CLOEXEC | O_NOFOLLOW | O_NONBLOCK);
        struct stat st;
        if (fd < 0) return 500;
        if (fstat(fd, &st) || !S_ISREG(st.st_mode) || st.st_size < 0) rc = 500;
        else if ((uint64_t)st.st_size > byte_limit) rc = 413;
        /* Streaming transports may leave body_len zero for a staged upload. */
        else if (size && size != (uint64_t)st.st_size) rc = 400;
        if (!rc) {
            size = (uint64_t)st.st_size;
            FILE *in = fdopen(fd, "rb");
            if (!in) rc = 500;
            else { rc = verify_stream(in, size, -1, sha); fclose(in); fd = -1; }
        }
        if (fd >= 0) close(fd);
    } else {
        const void *body = size && r ? (const void *)r->body : (const void *)"";
        if (!body) return 400;
        rc = scratch_init(&tmp);
        if (!rc) {
            int fd = open(tmp.file, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0600);
            if (fd < 0) rc = io_status();
            else {
                rc = stage_write_all(fd, body, (size_t)size);
                if (close(fd) && !rc) rc = io_status();
            }
            if (!rc) sha_hex(body, (size_t)size, sha);
            file = tmp.file;
        }
    }
    if (!rc) rc = unchanged(path, before);
    if (!rc) rc = put_file(dir, relative(path), file, !before, size, sha, NULL, gen);
    scratch_free(&tmp);
    return rc;
}

static int bin(const char *dir, const char *rel, int collection, char *trash_id)
{
    jnode *res = NULL;
    int rc = ctl(collection ? "folder-delete" : "delete", dir, rel, NULL,
                 trash_id ? &res : NULL);
    if (!rc && trash_id) {
        const char *id = jstr(res, "trash_id");
        if (!id || !is_hex_id(id, OKD_ID_HEX)) rc = 500;
        else memcpy(trash_id, id, OKD_ID_HEX + 1);
    }
    json_free(res);
    return rc;
}

static int project(char out[OKD_MAX_PATH + 1], const char *base, const char *suffix)
{
    size_t n = strlen(base), m = strlen(suffix);
    if (n > OKD_MAX_PATH || m > OKD_MAX_PATH - n) return 414;
    memcpy(out, base, n);
    memcpy(out + n, suffix, m + 1);
    return 0;
}

/* Copy a verified file, not a raw replica. Only one private copy is spooled at
 * a time, and recursive COPY also enforces an aggregate byte budget. */
static int copy_file(const nd_item *src, const char *dst, const char *dst_dav,
                     const nd_item *before, int *committed)
{
    if (src->size > byte_limit) return 413;
    FILE *in = NULL;
    int rc = nd_open(src, 0, 0, src->size, &in);
    if (rc || !in) return rc >= 400 && rc <= 599 ? rc : 500;
    scratch tmp = {0};
    char sha[OKD_SHA_HEX + 1];
    rc = scratch_init(&tmp);
    if (!rc) {
        int fd = open(tmp.file, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0600);
        if (fd < 0) rc = io_status();
        else {
            rc = verify_stream(in, src->size, fd, sha);
            if (close(fd) && !rc) rc = io_status();
            if (!rc && strcmp(sha, src->sha)) rc = 500;
        }
    }
    nd_close(in);
    if (!rc && dst_dav) rc = unchanged(dst_dav, before);
    if (!rc) rc = put_file(src->dir_id, dst, tmp.file, !before, src->size, sha, committed, NULL);
    scratch_free(&tmp);
    return rc;
}

typedef struct {
    nd_item item;
    unsigned depth;
} tree_entry;

typedef struct {
    tree_entry *entries;
    size_t count, capacity;
    uint64_t bytes;
} tree;

static void tree_free(tree *t)
{
    for (size_t i = 0; i < t->count; i++) {
        nd_item *item = &t->entries[i].item;
        free(item->path);
        free(item->dir_id);
        free(item->sha);
    }
    free(t->entries);
}

static int collect_item(tree *t, const char *dav, const nd_item *item, const char *root,
                        const char *dst, const char *stage, unsigned depth)
{
    if (t->count >= MAX_COPY_NODES || depth > MAX_TREE_DEPTH) return 507;
    if (!valid_item(item, dav) || !within(dav, root)) return 500;
    const char *tail = dav + strlen(root);
    char path[OKD_MAX_PATH + 1];
    int rc = project(path, dst, tail);
    if (!rc && stage) rc = project(path, stage, tail);
    if (rc) return rc;
    if (stage && !item->collection) {
        if (item->size > byte_limit - t->bytes) return 413;
        t->bytes += item->size;
    }
    if (t->count == t->capacity) {
        size_t cap = t->capacity ? t->capacity * 2 : 16;
        tree_entry *entries = realloc(t->entries, cap * sizeof *entries);
        if (!entries) return 500;
        t->entries = entries;
        t->capacity = cap;
    }
    tree_entry *entry = &t->entries[t->count++];
    entry->depth = depth;
    nd_item *saved = &entry->item;
    *saved = *item;
    saved->name = NULL;
    saved->path = strdup(item->path);
    saved->dir_id = strdup(item->dir_id);
    saved->sha = item->sha ? strdup(item->sha) : NULL;
    if (!saved->path || !saved->dir_id || (item->sha && !saved->sha)) return 500;
    return 0;
}

/* Plan breadth-first: parents still precede children, but each listing can
 * be freed before the next lookup rather than holding one per tree level. */
static int collect(tree *t, const char *src, const nd_item *source, const char *dst,
                   const char *stage, int descend)
{
    int rc = collect_item(t, src, source, src, dst, stage, 0);
    for (size_t i = 0; !rc && descend && i < t->count; i++) {
        if (!t->entries[i].item.collection) continue;
        const char *dav = t->entries[i].item.path; /* survives array growth */
        unsigned depth = t->entries[i].depth;
        nd_listing children;
        rc = lookup(dav, 1, &children);
        if (!rc && (!children.self.collection || !valid_item(&children.self, dav) ||
                    strcmp(children.self.dir_id, source->dir_id))) rc = 412;
        if (!rc && children.count > MAX_COPY_NODES - t->count) rc = 507;
        size_t n = strlen(dav);
        for (size_t j = 0; !rc && j < children.count; j++) {
            const nd_item *child = &children.children[j];
            if (!child->name || strchr(child->name, '/') || !valid_logical_path(child->name) ||
                !child->dir_id || strcmp(child->dir_id, source->dir_id)) { rc = 500; break; }
            size_t m = strlen(child->name);
            if (n >= MAX_DAV_PATH || m > MAX_DAV_PATH - n - 1) { rc = 414; break; }
            char next[MAX_DAV_PATH + 1];
            memcpy(next, dav, n);
            next[n] = '/';
            memcpy(next + n + 1, child->name, m + 1);
            rc = collect_item(t, next, child, src, dst, stage, depth + 1);
        }
        nd_free(&children);
    }
    return rc;
}

/* A logical staging root lets COPY finish before an existing destination is
 * touched. If a nonempty or unlike-kind destination must be removed, retain
 * its bin ID for best-effort restoration if publication fails. */
static int publish(const char *dir, const char *from_rel, const char *src, const nd_item *source,
                   const char *dst, const nd_item *before, int needs_bin)
{
    int rc = unchanged(src, source);
    if (!rc) rc = unchanged(dst, before);
    const char *to_rel = relative(dst);
    char trash_id[OKD_ID_HEX + 1] = {0};
    if (!rc && needs_bin) {
        rc = bin(before->dir_id, to_rel, before->collection, trash_id);
        if (!rc) rc = unchanged(dst, NULL);
        if (!rc) rc = unchanged(src, source);
    }
    if (!rc) rc = ctl("move", dir, from_rel, to_rel, NULL);
    if (rc && *trash_id) {
        /* Never overwrite a path that another core client has since populated. */
        if (!unchanged(dst, NULL)) (void)ctl("trash-restore", trash_id, to_rel, NULL, NULL);
    }
    return rc;
}

static int staged_copy(const char *src, const nd_item *source, const char *dst,
                       const nd_item *before, int depth_zero)
{
    char id[OKD_ID_HEX + 1];
    okd_err err = {0};
    if (okd_random_id(id, &err)) return 500;
    char stage[sizeof STAGE_PREFIX + OKD_ID_HEX];
    snprintf(stage, sizeof stage, "%s%s", STAGE_PREFIX, id);
    tree t = {0};
    int rc = collect(&t, src, source, relative(dst), stage, !depth_zero);
    const char *dir = source->dir_id;
    size_t root_len = strlen(src);
    int owns_stage = 0;
    for (size_t i = 0; !rc && i < t.count; i++) {
        const nd_item *item = &t.entries[i].item;
        char path[OKD_MAX_PATH + 1];
        rc = project(path, stage, item->path + root_len);
        if (rc) break;
        if (item->collection) {
            rc = ctl("folder-create", dir, path, NULL, NULL);
            if (!rc && !i) owns_stage = 1;
        } else rc = copy_file(item, path, NULL, NULL, i ? NULL : &owns_stage);
    }
    if (!rc) rc = publish(dir, stage, src, source, dst, before, before != NULL);
    if (rc && owns_stage) (void)bin(dir, stage, source->collection, NULL);
    tree_free(&t);
    return rc;
}

static int header_is(const char *value, const char *token, int fold_case)
{
    if (!value) return 0;
    while (*value == ' ' || *value == '\t') value++;
    size_t n = strlen(token);
    if (fold_case ? strncasecmp(value, token, n) : strncmp(value, token, n)) return 0;
    value += n;
    while (*value == ' ' || *value == '\t') value++;
    return !*value;
}

static int copy_move(const nd_request *r, const char *src, const nd_item *source,
                     const char *dst, int move)
{
    const char *depth = nd_header(r, "Depth");
    const char *overwrite = nd_header(r, "Overwrite");
    int zero = header_is(depth, "0", 0);
    if (depth && !zero && !header_is(depth, "infinity", 1)) return 400;
    if (move && source->collection && zero) return 400;
    if (overwrite && !header_is(overwrite, "T", 0) && !header_is(overwrite, "F", 0)) return 400;
    if (!valid_path(dst)) return 400;
    if (!relative(dst)) return 403;
    /* Guards are component-aware, not raw string prefix checks. Never allow an
     * overwrite of the source or any ancestor that contains it. */
    if (within(dst, src) || within(src, dst)) return 403;
    size_t top = (size_t)(relative(src) - src);
    if ((size_t)(relative(dst) - dst) != top || strncmp(src, dst, top)) return 409;
    nd_listing target = {0}, pp = {0};
    int rc = parent(dst, &pp);
    if (!rc && strcmp(pp.self.dir_id, source->dir_id)) rc = 409;
    if (rc) goto out;
    rc = lookup(dst, 0, &target);
    const nd_item *before = rc == 0 ? &target.self : NULL;
    if (rc == 404) rc = 0;
    if (rc) goto out;
    if (before && !valid_item(before, dst)) { rc = 500; goto out; }
    if (before && strcmp(before->dir_id, source->dir_id)) { rc = 409; goto out; }
    if (before && header_is(overwrite, "F", 0)) { rc = 412; goto out; }
    if (move) {
        int needs_bin = before && (before->collection || source->collection);
        if (needs_bin && source->collection) {
            tree t = {0};
            rc = collect(&t, src, source, relative(dst), NULL, 1);
            tree_free(&t);
        }
        if (!rc) rc = publish(source->dir_id, relative(src), src, source, dst, before, needs_bin);
    } else if (source->collection || (before && before->collection))
        rc = staged_copy(src, source, dst, before, zero);
    else rc = copy_file(source, relative(dst), dst, before, NULL);
    if (!rc) {
        nd_meta_after(r->method, src, dst, !move && zero);
        rc = before ? 204 : 201;
    }
out:
    nd_free(&pp);
    nd_free(&target);
    return rc;
}

static int mutate(const nd_request *r, const char *path, const char *dst)
{
    if (!state_dir || !r || !r->method) return 500;
    if (!valid_path(path)) return 400;
    const char *rel = relative(path);
    if (!rel) return 403;
    int is_put = !strcmp(r->method, "PUT"), mkcol = !strcmp(r->method, "MKCOL");
    int del = !strcmp(r->method, "DELETE"), move = !strcmp(r->method, "MOVE");
    int copy = !strcmp(r->method, "COPY");
    if (!is_put && !mkcol && !del && !move && !copy) return 405;
    if (mkcol && (r->body_len || r->upload_path)) return 415;
    if (is_put && nd_header(r, "Content-Range")) return 400;
    const char *mtime = (is_put || mkcol) ? nd_header(r, "X-OC-Mtime") : NULL;
    int64_t ns;
    if (mtime && nd_parse_mtime(mtime, 1, &ns)) return 400;
    nd_listing item, pp = {0};
    int rc = lookup(path, 0, &item);
    const nd_item *before = rc == 0 ? &item.self : NULL;
    if (rc && (rc != 404 || (!is_put && !mkcol))) goto out;
    if (before && !valid_item(before, path)) { rc = 500; goto out; }
    if (mkcol && before) { rc = 405; goto out; }
    if (is_put && before && before->collection) { rc = 405; goto out; }
    if (mkcol || is_put) {
        rc = parent(path, &pp);
        if (!rc && before && strcmp(before->dir_id, pp.self.dir_id)) rc = 409;
        long long gen = 0;
        if (!rc && mkcol) {
            jnode *res = NULL;
            rc = ctl("folder-create", pp.self.dir_id, rel, NULL, mtime ? &res : NULL);
            if (rc == 409 && unchanged(path, NULL) == 412) rc = 405;
            if (!rc && mtime && (jint(res, "generation", &gen) || gen <= 0)) rc = 500;
            json_free(res);
        }
        if (!rc && is_put) rc = put(r, path, before, pp.self.dir_id, mtime ? &gen : NULL);
        if (!rc && mtime) rc = set_mtime(pp.self.dir_id, rel, mkcol, ns, gen);
        if (!rc) rc = before ? 204 : 201;
    } else if (del) {
        const char *depth = nd_header(r, "Depth");
        if (depth && !header_is(depth, "infinity", 1) &&
            (before->collection || !header_is(depth, "0", 0))) rc = 400;
        else rc = unchanged(path, before);
        if (!rc) rc = bin(before->dir_id, rel, before->collection, NULL);
        if (!rc) { nd_meta_after("DELETE", path, NULL, 0); rc = 204; }
    } else rc = copy_move(r, path, before, dst, move);
out:
    nd_free(&pp);
    nd_free(&item);
    return rc;
}

int nd_mutate(nd_conn *c, const nd_request *r, const char *path, const char *dst)
{
    return nd_begin(c, mutate(r, path, dst), NULL, 0, NULL);
}

int nd_touch_empty(const char *path)
{
    if (!state_dir) return 500;
    if (!valid_path(path)) return 400;
    nd_listing item, pp = {0};
    int rc = lookup(path, 0, &item);
    if (rc == 404) {
        if (!relative(path)) rc = 403;
        else {
            rc = parent(path, &pp);
            if (!rc) rc = put(NULL, path, NULL, pp.self.dir_id, NULL);
            if (rc == 412) {
                nd_listing now;
                rc = lookup(path, 0, &now);
                nd_free(&now);
            }
        }
    }
    nd_free(&item);
    nd_free(&pp);
    return rc;
}
