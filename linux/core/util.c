/* util.c - errors, buffers, ids, path validation, durable I/O helpers, test fault hooks. */
#include "okd.h"
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdarg.h>
#include <stdlib.h>
#include <string.h>
#ifndef __APPLE__
#include <sys/random.h>
#endif
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

/* ---------------- errors ---------------- */

int okd_fail(okd_err *e, const char *code, const char *fmt, ...) {
    if (!e) return -1;
    /* Format into a scratch buffer first: callers re-tag an error with its own message
     * (okd_fail(e, "x", "...: %s", e->msg)), and vsnprintf into an overlapping argument is
     * undefined (it produced empty or garbled messages, FAULTS.md F6). */
    char code_tmp[sizeof e->code], msg_tmp[sizeof e->msg];
    snprintf(code_tmp, sizeof code_tmp, "%s", code);
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(msg_tmp, sizeof msg_tmp, fmt, ap);
    va_end(ap);
    memcpy(e->code, code_tmp, sizeof e->code);
    memcpy(e->msg, msg_tmp, sizeof e->msg);
    return -1;
}

/* Error code for a failed write-side syscall: a full filesystem or exhausted quota is reported
 * as no_space so that callers (and users) can tell "disk full" from a failing device. */
const char *okd_errno_code(int er) { return (er == ENOSPC || er == EDQUOT) ? "no_space" : "io_error"; }

int okd_exit_for(const char *code) {
    static const struct { const char *c; int x; } map[] = {
        {"usage", OKD_EXIT_USAGE},
        {"unknown_command", OKD_EXIT_USAGE},
        {"invalid_argument", OKD_EXIT_USAGE},
        {"invalid_path", OKD_EXIT_USAGE},
        {"unsafe_path", OKD_EXIT_USAGE},
        {"too_large", OKD_EXIT_USAGE},
        {"not_found", OKD_EXIT_NOT_FOUND},
        {"not_initialized", OKD_EXIT_NOT_FOUND},
        {"replica_unavailable", OKD_EXIT_UNAVAILABLE},
        {"replica_stale", OKD_EXIT_UNAVAILABLE},
        {"insufficient_stores", OKD_EXIT_UNAVAILABLE},
        {"locked", OKD_EXIT_UNAVAILABLE},
        {"no_space", OKD_EXIT_UNAVAILABLE},
        {"in_doubt", OKD_EXIT_IN_DOUBT},
        {"conflict", OKD_EXIT_REFUSED},
        {"exists", OKD_EXIT_REFUSED},
        {"precondition_failed", OKD_EXIT_REFUSED},
        {"not_sync", OKD_EXIT_REFUSED},
        {"not_empty", OKD_EXIT_REFUSED},
        {"is_directory", OKD_EXIT_REFUSED},
        {"not_directory", OKD_EXIT_REFUSED},
        {"read_only", OKD_EXIT_REFUSED},
        {"frozen", OKD_EXIT_REFUSED},
        {"idempotency_conflict", OKD_EXIT_REFUSED},
        {"unprovable", OKD_EXIT_REFUSED},
        {"regression_refused", OKD_EXIT_REFUSED},
        {"plan_stale", OKD_EXIT_REFUSED},
        {"plan_invalid", OKD_EXIT_REFUSED},
        {"candidate_invalid", OKD_EXIT_REFUSED},
        {"refused", OKD_EXIT_REFUSED},
    };
    for (size_t i = 0; i < sizeof map / sizeof map[0]; i++)
        if (!strcmp(map[i].c, code)) return map[i].x;
    return OKD_EXIT_ERROR;
}

/* ---------------- buffers ---------------- */

void buf_init(okd_buf *b) { b->p = NULL; b->len = b->cap = 0; }
void buf_free(okd_buf *b) { free(b->p); buf_init(b); }
void buf_reset(okd_buf *b) { b->len = 0; if (b->p) b->p[0] = 0; }

static void buf_grow(okd_buf *b, size_t need) {
    if (b->len + need + 1 <= b->cap) return;
    size_t cap = b->cap ? b->cap : 256;
    while (cap < b->len + need + 1) cap *= 2;
    char *np = realloc(b->p, cap);
    if (!np) { fputs("okdisk: out of memory\n", stderr); abort(); }
    b->p = np;
    b->cap = cap;
}

void buf_put(okd_buf *b, const void *d, size_t n) {
    buf_grow(b, n);
    if (n) memcpy(b->p + b->len, d, n);
    b->len += n;
    b->p[b->len] = 0;
}
void buf_puts(okd_buf *b, const char *s) { buf_put(b, s, strlen(s)); }
void buf_printf(okd_buf *b, const char *fmt, ...) {
    va_list ap, ap2;
    va_start(ap, fmt);
    va_copy(ap2, ap);
    int n = vsnprintf(NULL, 0, fmt, ap);
    va_end(ap);
    if (n < 0) { va_end(ap2); return; }
    buf_grow(b, (size_t)n);
    vsnprintf(b->p + b->len, (size_t)n + 1, fmt, ap2);
    va_end(ap2);
    b->len += (size_t)n;
}
char *buf_take(okd_buf *b) {
    if (!b->p) buf_grow(b, 0), b->p[0] = 0;
    char *p = b->p;
    buf_init(b);
    return p;
}
const char *buf_cstr(okd_buf *b) {
    if (!b->p) { buf_grow(b, 0); b->p[0] = 0; }
    return b->p;
}

/* ---------------- ids, time ---------------- */

int okd_random_id(char out[OKD_ID_HEX + 1], okd_err *e) {
    unsigned char r[16];
#ifdef __APPLE__
    arc4random_buf(r, sizeof r);
#else
    size_t got = 0;
    while (got < sizeof r) {
        ssize_t n = getrandom(r + got, sizeof r - got, 0);
        if (n < 0) {
            if (errno == EINTR) continue;
            return okd_fail(e, "internal", "getrandom: %s", strerror(errno));
        }
        got += (size_t)n;
    }
#endif
    static const char hx[] = "0123456789abcdef";
    for (int i = 0; i < 16; i++) { out[2 * i] = hx[r[i] >> 4]; out[2 * i + 1] = hx[r[i] & 15]; }
    out[OKD_ID_HEX] = 0;
    return 0;
}

long long okd_now(void) { return (long long)time(NULL); }

int is_hex_id(const char *s, size_t n) {
    if (!s || strlen(s) != n) return 0;
    for (size_t i = 0; i < n; i++)
        if (!((s[i] >= '0' && s[i] <= '9') || (s[i] >= 'a' && s[i] <= 'f'))) return 0;
    return 1;
}

/* Logical path: relative, '/'-separated, no empty/./.. components, no control chars, bounded. */
int valid_logical_path(const char *p) {
    if (!p) return 0;
    size_t len = strlen(p);
    if (len == 0 || len > OKD_MAX_PATH) return 0;
    if (p[0] == '/' || p[len - 1] == '/') return 0;
    const char *seg = p;
    for (const char *q = p;; q++) {
        if (*q == '/' || *q == 0) {
            size_t sl = (size_t)(q - seg);
            if (sl == 0 || sl > 255) return 0;
            if ((sl == 1 && seg[0] == '.') || (sl == 2 && seg[0] == '.' && seg[1] == '.')) return 0;
            if (*q == 0) break;
            seg = q + 1;
        } else if ((unsigned char)*q < 0x20 || *q == 0x7f || *q == '\\') return 0;
    }
    return 1;
}

int valid_name(const char *p) {
    if (!p) return 0;
    size_t len = strlen(p);
    if (len == 0 || len > OKD_MAX_NAME) return 0;
    for (const unsigned char *q = (const unsigned char *)p; *q; q++)
        if (*q < 0x20 || *q == 0x7f) return 0;
    return 1;
}

int valid_idem_key(const char *p) {
    if (!p) return 0;
    size_t len = strlen(p);
    if (len == 0 || len > OKD_MAX_KEY) return 0;
    for (const unsigned char *q = (const unsigned char *)p; *q; q++)
        if (*q < 0x21 || *q == 0x7f) return 0;
    return 1;
}

/* logical paths (no leading '/'): inner == outer or inner lies below outer */
int logical_within(const char *inner, const char *outer) {
    size_t lo = strlen(outer);
    if (!lo || strncmp(inner, outer, lo) != 0) return 0;
    return inner[lo] == 0 || inner[lo] == '/';
}

/* component-wise containment: inner == outer or inner below outer */
int path_is_within(const char *inner, const char *outer) {
    size_t lo = strlen(outer);
    if (lo == 1 && outer[0] == '/') return 1;
    if (strncmp(inner, outer, lo) != 0) return 0;
    return inner[lo] == 0 || inner[lo] == '/';
}

char *okd_realpath(const char *p) { return realpath(p, NULL); }

char *okd_realpath_parent(const char *p) {
    char *r = realpath(p, NULL);
    if (r) return r;
    char *copy = strdup(p);
    if (!copy) return NULL;
    char *slash = strrchr(copy, '/');
    const char *base;
    char *parent;
    if (!slash) { parent = realpath(".", NULL); base = copy; }
    else if (slash == copy) { parent = strdup("/"); base = slash + 1; }
    else { *slash = 0; parent = realpath(copy, NULL); base = slash + 1; }
    char *out = NULL;
    if (parent && *base && strcmp(base, ".") && strcmp(base, "..")) {
        size_t n = strlen(parent) + strlen(base) + 2;
        out = malloc(n);
        if (out) snprintf(out, n, "%s%s%s", parent, strcmp(parent, "/") ? "/" : "", base);
    }
    free(parent);
    free(copy);
    return out;
}

/* ---------------- I/O ---------------- */

int write_all(int fd, const void *d, size_t n) {
    const char *p = d;
    while (n) {
        ssize_t w = write(fd, p, n);
        if (w < 0) {
            if (errno == EINTR) continue;
            return -1;
        }
        if (w == 0) { errno = EIO; return -1; }
        p += w;
        n -= (size_t)w;
    }
    return 0;
}

/* Avoid allocating the all-zero blocks of a logically dense stream (notably PATCH gaps).
 * The caller sets the final length even if the last chunk was all zeros. */
int write_sparse(int fd, const void *d, size_t n) {
    const unsigned char *p = d;
    for (size_t i = 0; i < n; i++)
        if (p[i]) return write_all(fd, d, n);
    return lseek(fd, (off_t)n, SEEK_CUR) < 0 ? -1 : 0;
}

/* Extending with ftruncate can allocate the entire gap on Darwin. Materialize only
 * the last byte when the sequential writer ended with a hole. */
int set_sparse_size(int fd, off_t size) {
#ifdef __APPLE__
    struct stat st;
    if (fstat(fd, &st) != 0) return -1;
    if (st.st_size == size) return 0;
    if (st.st_size < size) {
        if (lseek(fd, size - 1, SEEK_SET) < 0) return -1;
        return write_all(fd, "", 1);
    }
#endif
    return ftruncate(fd, size);
}

int fsync_dirfd_path(int dirfd, const char *rel, okd_err *e) {
    int fd = openat(dirfd, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return okd_fail(e, "io_error", "open dir %s: %s", rel, strerror(errno));
    /* fsync errors are fatal for the store; they are never retried */
    if (fsync(fd) != 0 || okd_failpoint("fsync_dir")) {
        int er = errno ? errno : EIO;
        close(fd);
        return okd_fail(e, okd_errno_code(er), "fsync dir %s: %s", rel, strerror(er));
    }
    close(fd);
    return 0;
}

int read_file_at(int dirfd, const char *rel, size_t max, okd_buf *out, okd_err *e) {
    int fd = openat(dirfd, rel, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) {
        if (errno == ENOENT || errno == ENOTDIR) return 0;
        okd_fail(e, "io_error", "open %s: %s", rel, strerror(errno));
        return -1;
    }
    struct stat st;
    if (fstat(fd, &st) != 0) {
        /* a failed stat proves nothing about the content: an I/O error, never "corrupt" */
        int er = errno;
        close(fd);
        okd_fail(e, "io_error", "stat %s: %s", rel, strerror(er));
        return -1;
    }
    if (!S_ISREG(st.st_mode)) {
        close(fd);
        okd_fail(e, "corrupt", "%s is not a regular file", rel);
        return -1;
    }
    if ((size_t)st.st_size > max) {
        close(fd);
        okd_fail(e, "corrupt", "%s exceeds size bound", rel);
        return -1;
    }
    buf_reset(out);
    char tmp[65536];
    for (;;) {
        ssize_t n = read(fd, tmp, sizeof tmp);
        if (n < 0) {
            if (errno == EINTR) continue;
            int er = errno;
            close(fd);
            okd_fail(e, "io_error", "read %s: %s", rel, strerror(er));
            return -1;
        }
        if (n == 0) break;
        buf_put(out, tmp, (size_t)n);
        if (out->len > max) {
            close(fd);
            okd_fail(e, "corrupt", "%s exceeds size bound", rel);
            return -1;
        }
    }
    close(fd);
    buf_cstr(out);
    return 1;
}

/* mkdir -p relative to dirfd; each newly created directory's parent is fsynced. */
int mkdirs_at(int dirfd, const char *rel, okd_err *e) {
    char path[PATH_MAX];
    if (snprintf(path, sizeof path, "%s", rel) >= (int)sizeof path)
        return okd_fail(e, "invalid_path", "path too long");
    for (char *q = path;; q++) {
        if (*q == '/' || *q == 0) {
            char saved = *q;
            *q = 0;
            if (*path) {
                if (mkdirat(dirfd, path, 0700) == 0) {
                    char *slash = strrchr(path, '/');
                    int rc;
                    if (slash) { *slash = 0; rc = fsync_dirfd_path(dirfd, path, e); *slash = '/'; }
                    else rc = fsync_dirfd_path(dirfd, ".", e);
                    if (rc) return -1;
                } else if (errno != EEXIST) {
                    int er = errno;
                    return okd_fail(e, okd_errno_code(er), "mkdir %s: %s", path, strerror(er));
                } else {
                    struct stat st;
                    if (fstatat(dirfd, path, &st, AT_SYMLINK_NOFOLLOW) != 0 || !S_ISDIR(st.st_mode))
                        return okd_fail(e, "unsafe_path", "%s exists and is not a directory", path);
                }
            }
            *q = saved;
            if (saved == 0) break;
        }
    }
    return 0;
}

/* ---------------- test fault hooks ----------------
 * OKDISK_CRASH=name[:n]  -> _exit(86) at the n-th (default 1st) hit of crash point `name`.
 * OKDISK_FAIL=name[:n]   -> failpoint `name` reports failure from the n-th hit onwards.
 * Disabled unless the variables are set; intended for the test suite only. */

static int hook_match(const char *env, const char *name, int *counter, int once) {
    const char *v = getenv(env);
    if (!v || !*v) return 0;
    size_t nl = strlen(name);
    if (strncmp(v, name, nl) != 0 || (v[nl] != 0 && v[nl] != ':')) return 0;
    int target = v[nl] == ':' ? atoi(v + nl + 1) : 1;
    if (target < 1) target = 1;
    (*counter)++;
    return once ? *counter == target : *counter >= target;
}

void okd_crashpoint(const char *name) {
    static int counter;
    if (hook_match("OKDISK_CRASH", name, &counter, 1)) {
        fprintf(stderr, "okdisk: injected crash at %s\n", name);
        _exit(86);
    }
}

int okd_failpoint(const char *name) {
    static int counter;
    if (hook_match("OKDISK_FAIL", name, &counter, 0)) {
        errno = EIO;
        return 1;
    }
    return 0;
}

void okd_progress(const char *phase, int percent, long long current, long long total, const char *fmt, ...) {
    int saved_errno = errno;
    const char *env = getenv("OKDISK_PROGRESS");
    if (!env || strcmp(env, "1") != 0) {
        errno = saved_errno;
        return;
    }
    static char last_phase[128] = "";
    static long long last_ms = 0;
    struct timespec ts;
    long long now_ms = 0;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) == 0)
        now_ms = (long long)ts.tv_sec * 1000LL + (long long)(ts.tv_nsec / 1000000L);
    int same_phase = phase && !strcmp(last_phase, phase);
    int terminal = percent >= 100 || (total > 0 && current >= total);
    if (same_phase && !terminal && last_ms > 0 && now_ms - last_ms < 80) {
        errno = saved_errno;
        return;
    }
    snprintf(last_phase, sizeof last_phase, "%s", phase ? phase : "");
    last_ms = now_ms;

    char detail[512] = "";
    if (fmt && *fmt) {
        va_list ap;
        va_start(ap, fmt);
        vsnprintf(detail, sizeof detail, fmt, ap);
        va_end(ap);
    }
    if (percent > 100) percent = 100;
    if (percent < -1) percent = -1;

    okd_buf b;
    buf_init(&b);
    buf_puts(&b, "@OKD_PROGRESS {\"phase\":");
    json_escape(&b, phase ? phase : "");
    if (detail[0]) {
        buf_puts(&b, ",\"detail\":");
        json_escape(&b, detail);
    }
    if (percent >= 0) buf_printf(&b, ",\"percent\":%d", percent);
    if (total > 0) buf_printf(&b, ",\"current\":%lld,\"total\":%lld", current, total);
    buf_puts(&b, "}\n");
    (void)write_all(STDERR_FILENO, b.p, b.len);
    buf_free(&b);
    errno = saved_errno;
}
