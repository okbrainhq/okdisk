#if defined(__APPLE__) && !defined(_DARWIN_C_SOURCE)
#define _DARWIN_C_SOURCE
#endif
#include "platform.h"

#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>
#if defined(__linux__)
#include <sys/syscall.h>
#endif

int okd_rename_noreplace(const char *from, const char *to) {
#if defined(__APPLE__)
    return renameatx_np(AT_FDCWD, from, AT_FDCWD, to, RENAME_EXCL) == 0 ? 0 : errno;
#elif defined(SYS_renameat2)
    return syscall(SYS_renameat2, AT_FDCWD, from, AT_FDCWD, to, 1u /* RENAME_NOREPLACE */) == 0 ? 0 : errno;
#else
    (void)from, (void)to;
    return ENOSYS;
#endif
}

static int fill(int fd, const void *data, size_t len) {
    const char *p = data;
    if (fchmod(fd, 0600) != 0) return errno;
    while (len) {
        ssize_t n = write(fd, p, len);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) return n < 0 ? errno : EIO;
        p += n;
        len -= (size_t)n;
    }
    return fsync(fd) == 0 ? 0 : errno;
}

int okd_publish_new_file(const char *dir, const char *name, const void *data, size_t len) {
    char dst[PATH_MAX], tmp[PATH_MAX];
    int e;
    if (snprintf(dst, sizeof dst, "%s/%s", dir, name) >= (int)sizeof dst) return ENAMETOOLONG;
#ifdef O_TMPFILE
    int fd = open(dir, O_WRONLY | O_TMPFILE | O_CLOEXEC, 0600);
    if (fd >= 0) {
        char proc[64];
        e = fill(fd, data, len);
        snprintf(proc, sizeof proc, "/proc/self/fd/%d", fd);
        if (!e && linkat(AT_FDCWD, proc, AT_FDCWD, dst, AT_SYMLINK_FOLLOW) != 0) e = errno;
        close(fd);
        return e;
    }
    if (errno != EOPNOTSUPP && errno != EISDIR && errno != EINVAL && errno != ENOENT) return errno;
#endif
    /* No unnamed files here: write next to dir and rename into it. */
    const char *slash = strrchr(dir, '/');
    if (!slash) return EINVAL;
    if (snprintf(tmp, sizeof tmp, "%.*s/.okdisk-marker-XXXXXX", (int)(slash - dir), dir) >= (int)sizeof tmp)
        return ENAMETOOLONG;
    int tfd = mkstemp(tmp);
    if (tfd < 0) return errno;
    (void)fcntl(tfd, F_SETFD, FD_CLOEXEC);
    e = fill(tfd, data, len);
    if (close(tfd) != 0 && !e) e = errno;
    if (!e) e = okd_rename_noreplace(tmp, dst);
    if (e) (void)unlink(tmp);
    return e;
}
