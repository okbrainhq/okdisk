/*
 * durability_fault_shim.c - subprocess-local I/O fault injection for durability_fault_test.py.
 *
 * Loaded with LD_PRELOAD into ONE okdiskctl subprocess. It never touches the real disk's free
 * space: it makes selected libc calls on selected file descriptors return an error (ENOSPC, EIO,
 * EDQUOT ...) as if the device had run out of space or failed. Nothing outside the process sees it.
 *
 * Selection (all from the environment; the shim is inert when DFAULT_PREFIX is unset):
 *   DFAULT_PREFIX   absolute, canonical path prefix. Only fds whose /proc/self/fd target starts
 *                   with it (or create/link/mkdir targets below it) are eligible.
 *   DFAULT_MATCH    optional substring the resolved path must also contain (e.g. "/tmp/",
 *                   "okdisk.db", "/objects/").
 *   DFAULT_OP       write | fsync | read | fstat | create
 *                   (create = openat(O_CREAT)/mkdirat/linkat/renameat; fstat = fstat on an armed fd)
 *   DFAULT_ERRNO    ENOSPC | EIO | EDQUOT | EFBIG | EROFS   (default ENOSPC)
 *   DFAULT_FDS      "a-b": only the a-th..b-th eligible opens (1-based, counted in open order) are
 *                   armed; default: every eligible fd. Lets a test target e.g. "the 5th tmp file".
 *   DFAULT_SKIP     let the first N matching calls through before failing (default 0).
 *   DFAULT_BYTES    for write: let N bytes through in total, then a short write, then errors
 *                   (models a device filling up mid-stream).
 *   DFAULT_COUNT    max number of injected failures (default unlimited).
 *   DFAULT_DRYRUN   "1": never fail, only log every call that would be eligible (calibration).
 *   DFAULT_LOG      file that receives one line per injected failure ("op errno path"), so the
 *                   test can prove the fault actually fired. Opened O_APPEND outside the prefix.
 *
 * Build: cc -shared -fPIC -O1 -o shim.so durability_fault_shim.c -ldl
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <sys/uio.h>
#include <unistd.h>

#define MAXFD 65536
static unsigned char armed[MAXFD];
static char *fdpath[MAXFD];
static int inited, active, op_kind, err_no = ENOSPC, fd_from = 1, fd_to = INT_MAX;
static long long skip, budget = -1, count = -1;
static long long eligible_opens;
static const char *prefix, *match, *logpath;
static int in_hook, dryrun;

enum { OP_NONE, OP_WRITE, OP_FSYNC, OP_READ, OP_CREATE, OP_FSTAT };

#define REAL(name) static __typeof__(name) *real_##name; if (!real_##name) real_##name = dlsym(RTLD_NEXT, #name)

static void init(void) {
    if (inited) return;
    inited = 1;
    prefix = getenv("DFAULT_PREFIX");
    if (!prefix || !*prefix) return;
    const char *op = getenv("DFAULT_OP");
    if (!op) return;
    if (!strcmp(op, "write")) op_kind = OP_WRITE;
    else if (!strcmp(op, "fsync")) op_kind = OP_FSYNC;
    else if (!strcmp(op, "read")) op_kind = OP_READ;
    else if (!strcmp(op, "create")) op_kind = OP_CREATE;
    else if (!strcmp(op, "fstat")) op_kind = OP_FSTAT;
    else return;
    match = getenv("DFAULT_MATCH");
    if (match && !*match) match = NULL;
    logpath = getenv("DFAULT_LOG");
    const char *e = getenv("DFAULT_ERRNO");
    if (e) {
        if (!strcmp(e, "EIO")) err_no = EIO;
        else if (!strcmp(e, "EDQUOT")) err_no = EDQUOT;
        else if (!strcmp(e, "EFBIG")) err_no = EFBIG;
        else if (!strcmp(e, "EROFS")) err_no = EROFS;
        else err_no = ENOSPC;
    }
    const char *f = getenv("DFAULT_FDS");
    if (f && *f) {
        fd_from = atoi(f);
        const char *dash = strchr(f, '-');
        fd_to = dash ? atoi(dash + 1) : fd_from;
    }
    if (getenv("DFAULT_SKIP")) skip = atoll(getenv("DFAULT_SKIP"));
    if (getenv("DFAULT_BYTES")) budget = atoll(getenv("DFAULT_BYTES"));
    if (getenv("DFAULT_COUNT")) count = atoll(getenv("DFAULT_COUNT"));
    dryrun = getenv("DFAULT_DRYRUN") && *getenv("DFAULT_DRYRUN") == '1';
    active = 1;
}

static int path_eligible(const char *p) {
    size_t n = strlen(prefix);
    if (strncmp(p, prefix, n) != 0 || (p[n] != 0 && p[n] != '/')) return 0;
    return !match || strstr(p, match) != NULL;
}

static void log_fault(const char *op, const char *path) {
    if (!logpath) return;
    REAL(open);
    REAL(write);
    REAL(close);
    int fd = real_open(logpath, O_WRONLY | O_CREAT | O_APPEND | O_CLOEXEC, 0600);
    if (fd < 0) return;
    char line[PATH_MAX + 64];
    int n = snprintf(line, sizeof line, "%s %s %s\n", op, dryrun ? "DRYRUN" : strerrorname_np(err_no), path ? path : "?");
    if (n > 0) real_write(fd, line, (size_t)(n < (int)sizeof line ? n : (int)sizeof line - 1));
    real_close(fd);
}

static int fire(const char *op, const char *path) {
    if (dryrun) { log_fault(op, path); return 0; }
    if (skip > 0) { skip--; return 0; }
    if (count == 0) return 0;
    if (count > 0) count--;
    log_fault(op, path);
    errno = err_no;
    return 1;
}

static void track(int fd) {
    if (!active || fd < 0 || fd >= MAXFD || in_hook) return;
    in_hook = 1;
    char link[64], buf[PATH_MAX];
    snprintf(link, sizeof link, "/proc/self/fd/%d", fd);
    ssize_t n = readlink(link, buf, sizeof buf - 1);
    armed[fd] = 0;
    free(fdpath[fd]);
    fdpath[fd] = NULL;
    if (n > 0) {
        buf[n] = 0;
        if (path_eligible(buf)) {
            eligible_opens++;
            if (dryrun) log_fault("open", buf);
            if (eligible_opens >= fd_from && eligible_opens <= fd_to) {
                armed[fd] = 1;
                fdpath[fd] = strdup(buf);
            }
        }
    }
    in_hook = 0;
}

static int resolve_at(int dirfd, const char *rel, char out[PATH_MAX]) {
    if (!rel) return -1;
    if (rel[0] == '/') { snprintf(out, PATH_MAX, "%s", rel); return 0; }
    char link[64], base[PATH_MAX - 256];
    ssize_t n;
    if (dirfd == AT_FDCWD) {
        if (!getcwd(base, sizeof base)) return -1;
        n = (ssize_t)strlen(base);
    } else {
        snprintf(link, sizeof link, "/proc/self/fd/%d", dirfd);
        n = readlink(link, base, sizeof base - 1);
        if (n <= 0) return -1;
        base[n] = 0;
    }
    snprintf(out, PATH_MAX, "%s/%s", base, rel);
    return 0;
}

static int create_fault(int dirfd, const char *rel) {
    init();
    if (!active || op_kind != OP_CREATE || in_hook) return 0;
    char p[PATH_MAX];
    if (resolve_at(dirfd, rel, p) != 0 || !path_eligible(p)) return 0;
    eligible_opens++;
    if (eligible_opens < fd_from || eligible_opens > fd_to) return 0;
    return fire("create", p);
}

static int fd_fault(int fd, int kind) {
    init();
    if (!active || op_kind != kind || fd < 0 || fd >= MAXFD || !armed[fd]) return 0;
    return fire(kind == OP_WRITE ? "write" : kind == OP_FSYNC ? "fsync" : kind == OP_FSTAT ? "fstat" : "read",
                fdpath[fd]);
}

/* ---- open family ---- */
#define OPEN_MODE(flags, mode) do { mode = 0; if ((flags) & (O_CREAT | __O_TMPFILE)) { va_list ap; va_start(ap, flags); mode = va_arg(ap, mode_t); va_end(ap); } } while (0)

int open(const char *path, int flags, ...) {
    mode_t mode; OPEN_MODE(flags, mode);
    REAL(open);
    if ((flags & O_CREAT) && create_fault(AT_FDCWD, path)) return -1;
    int fd = real_open(path, flags, mode);
    init(); track(fd);
    return fd;
}
int open64(const char *path, int flags, ...) {
    mode_t mode; OPEN_MODE(flags, mode);
    REAL(open64);
    if ((flags & O_CREAT) && create_fault(AT_FDCWD, path)) return -1;
    int fd = real_open64(path, flags, mode);
    init(); track(fd);
    return fd;
}
int openat(int dirfd, const char *path, int flags, ...) {
    mode_t mode; OPEN_MODE(flags, mode);
    REAL(openat);
    if ((flags & O_CREAT) && create_fault(dirfd, path)) return -1;
    int fd = real_openat(dirfd, path, flags, mode);
    init(); track(fd);
    return fd;
}
int openat64(int dirfd, const char *path, int flags, ...) {
    mode_t mode; OPEN_MODE(flags, mode);
    REAL(openat64);
    if ((flags & O_CREAT) && create_fault(dirfd, path)) return -1;
    int fd = real_openat64(dirfd, path, flags, mode);
    init(); track(fd);
    return fd;
}
int __open_2(const char *path, int flags) { return open(path, flags); }
int __open64_2(const char *path, int flags) { return open64(path, flags); }
int __openat_2(int dirfd, const char *path, int flags) { return openat(dirfd, path, flags); }
int __openat64_2(int dirfd, const char *path, int flags) { return openat64(dirfd, path, flags); }

int close(int fd) {
    REAL(close);
    if (fd >= 0 && fd < MAXFD) { armed[fd] = 0; free(fdpath[fd]); fdpath[fd] = NULL; }
    return real_close(fd);
}

/* ---- namespace operations (metadata ENOSPC) ---- */
int mkdirat(int dirfd, const char *path, mode_t mode) {
    REAL(mkdirat);
    if (create_fault(dirfd, path)) return -1;
    return real_mkdirat(dirfd, path, mode);
}
int mkdir(const char *path, mode_t mode) {
    REAL(mkdir);
    if (create_fault(AT_FDCWD, path)) return -1;
    return real_mkdir(path, mode);
}
int link(const char *op, const char *np) {
    REAL(link);
    if (create_fault(AT_FDCWD, np)) return -1;
    return real_link(op, np);
}
int linkat(int od, const char *op, int nd, const char *np, int flags) {
    REAL(linkat);
    if (create_fault(nd, np)) return -1;
    return real_linkat(od, op, nd, np, flags);
}
int renameat(int od, const char *op, int nd, const char *np) {
    REAL(renameat);
    if (create_fault(nd, np)) return -1;
    return real_renameat(od, op, nd, np);
}
int rename(const char *op, const char *np) {
    REAL(rename);
    if (create_fault(AT_FDCWD, np)) return -1;
    return real_rename(op, np);
}

/* ---- data path ---- */
static ssize_t budget_cut(size_t n) {
    if (dryrun) return -1; /* let fire() log it; dry runs never fail */
    /* returns how many bytes may pass (n = all), or -1 to fail */
    if (budget < 0 || budget == 0) return -1; /* no budget: every write fails */
    if ((long long)n <= budget) { budget -= (long long)n; return (ssize_t)n; }
    ssize_t allow = (ssize_t)budget;
    budget = 0;
    return allow;
}

#define WRITE_GUARD(fd, n, call_full, call_part)                                  \
    init();                                                                       \
    if (active && op_kind == OP_WRITE && fd >= 0 && fd < MAXFD && armed[fd]) {    \
        ssize_t allow = budget_cut(n);                                            \
        if (allow < 0) { if (fire("write", fdpath[fd])) return -1; else allow = (ssize_t)(n); }              \
        else if ((size_t)allow < (n)) return call_part;                           \
    }                                                                             \
    return call_full;

ssize_t write(int fd, const void *buf, size_t n) {
    REAL(write);
    WRITE_GUARD(fd, n, real_write(fd, buf, n), real_write(fd, buf, (size_t)allow))
}
ssize_t pwrite(int fd, const void *buf, size_t n, off_t off) {
    REAL(pwrite);
    WRITE_GUARD(fd, n, real_pwrite(fd, buf, n, off), real_pwrite(fd, buf, (size_t)allow, off))
}
ssize_t pwrite64(int fd, const void *buf, size_t n, off_t off) {
    REAL(pwrite64);
    WRITE_GUARD(fd, n, real_pwrite64(fd, buf, n, off), real_pwrite64(fd, buf, (size_t)allow, off))
}
ssize_t writev(int fd, const struct iovec *iov, int cnt) {
    REAL(writev);
    if (fd_fault(fd, OP_WRITE)) return -1;
    return real_writev(fd, iov, cnt);
}
int ftruncate(int fd, off_t len) {
    REAL(ftruncate);
    if (fd_fault(fd, OP_WRITE)) return -1;
    return real_ftruncate(fd, len);
}
int ftruncate64(int fd, off_t len) {
    REAL(ftruncate64);
    if (fd_fault(fd, OP_WRITE)) return -1;
    return real_ftruncate64(fd, len);
}
int fallocate(int fd, int mode, off_t off, off_t len) {
    REAL(fallocate);
    if (fd_fault(fd, OP_WRITE)) return -1;
    return real_fallocate(fd, mode, off, len);
}
int posix_fallocate(int fd, off_t off, off_t len) {
    REAL(posix_fallocate);
    init();
    if (active && op_kind == OP_WRITE && fd >= 0 && fd < MAXFD && armed[fd] && fire("write", fdpath[fd])) return err_no;
    return real_posix_fallocate(fd, off, len);
}
int fsync(int fd) {
    REAL(fsync);
    if (fd_fault(fd, OP_FSYNC)) return -1;
    return real_fsync(fd);
}
int fdatasync(int fd) {
    REAL(fdatasync);
    if (fd_fault(fd, OP_FSYNC)) return -1;
    return real_fdatasync(fd);
}
ssize_t read(int fd, void *buf, size_t n) {
    REAL(read);
    if (fd_fault(fd, OP_READ)) return -1;
    return real_read(fd, buf, n);
}
ssize_t pread(int fd, void *buf, size_t n, off_t off) {
    REAL(pread);
    if (fd_fault(fd, OP_READ)) return -1;
    return real_pread(fd, buf, n, off);
}
ssize_t pread64(int fd, void *buf, size_t n, off_t off) {
    REAL(pread64);
    if (fd_fault(fd, OP_READ)) return -1;
    return real_pread64(fd, buf, n, off);
}

/* ---- fstat (a stat failure on an open fd: says nothing about the file's content) ---- */
int fstat(int fd, struct stat *st) {
    REAL(fstat);
    if (fd_fault(fd, OP_FSTAT)) return -1;
    return real_fstat(fd, st);
}
int fstat64(int fd, struct stat64 *st) {
    REAL(fstat64);
    if (fd_fault(fd, OP_FSTAT)) return -1;
    return real_fstat64(fd, st);
}
