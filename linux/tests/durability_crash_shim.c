/*
 * durability_crash_shim.c - TEST-ONLY LD_PRELOAD interposer for linux/tests/durability_crash_test.py.
 *
 * It never changes what a call does. It only counts "durability boundary" calls made by the
 * process it is preloaded into (the C core, including libsqlite3) and, when armed, delivers a
 * real SIGKILL at the k-th one, so a crash can be placed deterministically between any two
 * namespace/durability steps without modifying production code.
 *
 * Counted calls: fsync fdatasync link linkat rename renameat renameat2 unlink unlinkat mkdir
 * mkdirat ftruncate, plus write/pwrite/pwrite64 to regular files (stdout/stderr pipes are not
 * counted, so the JSON result line is not an event).
 *
 * Environment (all optional; inert when unset):
 *   OKDCS_LOG=path       append one line per event: "<k> <call> <target>"
 *   OKDCS_AT=k           arm at the k-th event (1-based)
 *   OKDCS_WHEN=before    SIGKILL before the call executes (default)
 *   OKDCS_WHEN=after     execute the call, then SIGKILL
 *   OKDCS_WHEN=pause     before the call: create OKDCS_PAUSE_FILE ("<pid> <k>") and block (at most
 *                        120 s, then SIGKILL itself); the test delivers SIGKILL from outside
 *   OKDCS_WHEN=hold      before the call: create OKDCS_PAUSE_FILE, wait until OKDCS_RELEASE_FILE
 *                        exists (handshake; bounded by 120 s, then SIGKILL itself), then continue
 *                        normally. Lets the test kill a *parent* and confirm its death before
 *                        this child is allowed to run on.
 *   OKDCS_PAUSE_FILE=path
 *   OKDCS_RELEASE_FILE=path
 *
 * Build: cc -shared -fPIC -O1 -o durability_crash_shim.so durability_crash_shim.c -ldl
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <sys/types.h>
#include <time.h>
#include <unistd.h>

static long g_count;
static long g_at = -1;
static int g_when; /* 0 before, 1 after, 2 pause, 3 hold */
static const char *g_release;
static const char *g_log;
static const char *g_pause;
static int g_init;

static void shim_init(void) {
    if (g_init) return;
    g_init = 1;
    const char *a = getenv("OKDCS_AT");
    if (a && *a) g_at = atol(a);
    const char *w = getenv("OKDCS_WHEN");
    if (w && !strcmp(w, "after")) g_when = 1;
    else if (w && !strcmp(w, "pause")) g_when = 2;
    else if (w && !strcmp(w, "hold")) g_when = 3;
    g_release = getenv("OKDCS_RELEASE_FILE");
    g_log = getenv("OKDCS_LOG");
    g_pause = getenv("OKDCS_PAUSE_FILE");
}

/* raw syscalls only: the shim must never re-enter itself */
static void raw_write_all(int fd, const char *p, size_t n) {
    while (n > 0) {
        long r = syscall(SYS_write, fd, p, n);
        if (r <= 0) {
            if (r < 0 && errno == EINTR) continue;
            return;
        }
        p += r;
        n -= (size_t)r;
    }
}

static void fd_target(int fd, char *out, size_t n) {
    char lp[64];
    snprintf(lp, sizeof lp, "/proc/self/fd/%d", fd);
    long r = syscall(SYS_readlinkat, AT_FDCWD, lp, out, n - 1);
    if (r < 0) r = snprintf(out, n, "fd:%d", fd) > 0 ? (long)strlen(out) : 0;
    out[r] = 0;
}

static void at_target(int dfd, const char *path, char *out, size_t n) {
    if (!path) path = "?";
    if (path[0] == '/' || dfd == AT_FDCWD) {
        snprintf(out, n, "%s", path);
        return;
    }
    char base[2048];
    fd_target(dfd, base, sizeof base);
    snprintf(out, n, "%s/%s", base, path);
}

static int is_regular_fd(int fd) {
    struct stat st;
    if (syscall(SYS_fstat, fd, &st) != 0) return 0;
    return S_ISREG(st.st_mode);
}

static void die_now(void) {
    syscall(SYS_kill, (long)getpid(), (long)SIGKILL);
    for (;;) pause();
}

/* returns 1 when the caller must SIGKILL after performing the call */
static int event(const char *call, const char *target) {
    int saved = errno;
    shim_init();
    long k = ++g_count;
    if (g_log) {
        int fd = (int)syscall(SYS_openat, AT_FDCWD, g_log, O_WRONLY | O_CREAT | O_APPEND | O_CLOEXEC, 0600);
        if (fd >= 0) {
            char line[4300];
            int len = snprintf(line, sizeof line, "%ld %s %s\n", k, call, target);
            if (len > (int)sizeof line - 1) len = (int)sizeof line - 1;
            raw_write_all(fd, line, (size_t)len);
            syscall(SYS_close, fd);
        }
    }
    if (k == g_at) {
        if (g_when == 0) die_now();
        if (g_when == 2 || g_when == 3) {
            if (g_pause) {
                char tmp[4200];
                snprintf(tmp, sizeof tmp, "%s.tmp", g_pause);
                int fd = (int)syscall(SYS_openat, AT_FDCWD, tmp, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, 0600);
                if (fd >= 0) {
                    char pid[64];
                    int len = snprintf(pid, sizeof pid, "%ld %ld\n", (long)getpid(), k);
                    raw_write_all(fd, pid, (size_t)len);
                    syscall(SYS_close, fd);
                    syscall(SYS_renameat, AT_FDCWD, tmp, AT_FDCWD, g_pause);
                }
            }
            if (g_when == 3) {
                struct stat rst;
                for (int i = 0; i < 12000; i++) { /* 120 s */
                    if (g_release && syscall(SYS_newfstatat, AT_FDCWD, g_release, &rst, 0) == 0) {
                        errno = saved;
                        return 0;
                    }
                    struct timespec ts = {0, 10 * 1000000L};
                    syscall(SYS_nanosleep, &ts, NULL);
                }
                die_now();
            }
            for (int i = 0; i < 120; i++) { /* bounded: never outlive a broken test */
                struct timespec ts = {1, 0};
                syscall(SYS_nanosleep, &ts, NULL);
            }
            die_now();
        }
        errno = saved;
        return 1;
    }
    errno = saved;
    return 0;
}

#define REAL(ret, name, ...)                                                   \
    static ret (*real_##name)(__VA_ARGS__);                                    \
    if (!real_##name) real_##name = (ret(*)(__VA_ARGS__))dlsym(RTLD_NEXT, #name)

#define AFTER(rv)                                                              \
    do {                                                                       \
        if (kill_after) die_now();                                             \
        return rv;                                                             \
    } while (0)

int fsync(int fd) {
    REAL(int, fsync, int);
    char t[2048];
    fd_target(fd, t, sizeof t);
    int kill_after = event("fsync", t);
    int r = real_fsync(fd);
    AFTER(r);
}

int fdatasync(int fd) {
    REAL(int, fdatasync, int);
    char t[2048];
    fd_target(fd, t, sizeof t);
    int kill_after = event("fdatasync", t);
    int r = real_fdatasync(fd);
    AFTER(r);
}

int link(const char *a, const char *b) {
    REAL(int, link, const char *, const char *);
    char t[4200];
    snprintf(t, sizeof t, "%s -> %s", a, b);
    int kill_after = event("link", t);
    int r = real_link(a, b);
    AFTER(r);
}

int linkat(int d1, const char *a, int d2, const char *b, int flags) {
    REAL(int, linkat, int, const char *, int, const char *, int);
    char x[2048], y[2048], t[4200];
    at_target(d1, a, x, sizeof x);
    at_target(d2, b, y, sizeof y);
    snprintf(t, sizeof t, "%s -> %s", x, y);
    int kill_after = event("linkat", t);
    int r = real_linkat(d1, a, d2, b, flags);
    AFTER(r);
}

int rename(const char *a, const char *b) {
    REAL(int, rename, const char *, const char *);
    char t[4200];
    snprintf(t, sizeof t, "%s -> %s", a, b);
    int kill_after = event("rename", t);
    int r = real_rename(a, b);
    AFTER(r);
}

int renameat(int d1, const char *a, int d2, const char *b) {
    REAL(int, renameat, int, const char *, int, const char *);
    char x[2048], y[2048], t[4200];
    at_target(d1, a, x, sizeof x);
    at_target(d2, b, y, sizeof y);
    snprintf(t, sizeof t, "%s -> %s", x, y);
    int kill_after = event("renameat", t);
    int r = real_renameat(d1, a, d2, b);
    AFTER(r);
}

int renameat2(int d1, const char *a, int d2, const char *b, unsigned int flags) {
    REAL(int, renameat2, int, const char *, int, const char *, unsigned int);
    char x[2048], y[2048], t[4200];
    at_target(d1, a, x, sizeof x);
    at_target(d2, b, y, sizeof y);
    snprintf(t, sizeof t, "%s -> %s", x, y);
    int kill_after = event("renameat2", t);
    int r = real_renameat2(d1, a, d2, b, flags);
    AFTER(r);
}

int unlink(const char *a) {
    REAL(int, unlink, const char *);
    int kill_after = event("unlink", a);
    int r = real_unlink(a);
    AFTER(r);
}

int unlinkat(int d, const char *a, int flags) {
    REAL(int, unlinkat, int, const char *, int);
    char t[2048];
    at_target(d, a, t, sizeof t);
    int kill_after = event("unlinkat", t);
    int r = real_unlinkat(d, a, flags);
    AFTER(r);
}

int mkdir(const char *a, mode_t m) {
    REAL(int, mkdir, const char *, mode_t);
    int kill_after = event("mkdir", a);
    int r = real_mkdir(a, m);
    AFTER(r);
}

int mkdirat(int d, const char *a, mode_t m) {
    REAL(int, mkdirat, int, const char *, mode_t);
    char t[2048];
    at_target(d, a, t, sizeof t);
    int kill_after = event("mkdirat", t);
    int r = real_mkdirat(d, a, m);
    AFTER(r);
}

int ftruncate(int fd, off_t len) {
    REAL(int, ftruncate, int, off_t);
    char t[2048];
    fd_target(fd, t, sizeof t);
    int kill_after = event("ftruncate", t);
    int r = real_ftruncate(fd, len);
    AFTER(r);
}

ssize_t write(int fd, const void *buf, size_t n) {
    REAL(ssize_t, write, int, const void *, size_t);
    int kill_after = 0;
    if (is_regular_fd(fd)) {
        char t[2048];
        fd_target(fd, t, sizeof t);
        kill_after = event("write", t);
    }
    ssize_t r = real_write(fd, buf, n);
    AFTER(r);
}

ssize_t pwrite(int fd, const void *buf, size_t n, off_t off) {
    REAL(ssize_t, pwrite, int, const void *, size_t, off_t);
    char t[2048];
    fd_target(fd, t, sizeof t);
    int kill_after = event("pwrite", t);
    ssize_t r = real_pwrite(fd, buf, n, off);
    AFTER(r);
}

ssize_t pwrite64(int fd, const void *buf, size_t n, off_t off) {
    REAL(ssize_t, pwrite64, int, const void *, size_t, off_t);
    char t[2048];
    fd_target(fd, t, sizeof t);
    int kill_after = event("pwrite", t);
    ssize_t r = real_pwrite64(fd, buf, n, off);
    AFTER(r);
}
