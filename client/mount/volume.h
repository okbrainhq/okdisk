#ifndef OKDISK_NATIVE_VOLUME_H
#define OKDISK_NATIVE_VOLUME_H

/* Private wire format between the client and its bundled helper. The helper gets
 * an open, locked lease as stdin; never a lease path obtained from the web. */
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <spawn.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mount.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#define VOLUME_LEASE "okdisk-native-volume-v1"
#define VOLUME_SOURCE_PREFIX "127.0.0.1:/"
#define VOLUME_NAME_MAX 72
#define VOLUME_KEY_LEN 64

enum volume_status { VOLUME_STARTING, VOLUME_READY, VOLUME_BUSY, VOLUME_EJECT_DENIED, VOLUME_FAILED };
struct volume_lease {
    char magic[sizeof(VOLUME_LEASE)];
    char host[46], dir[33], path[1025], name[VOLUME_NAME_MAX];
    char source[sizeof(VOLUME_SOURCE_PREFIX) + 32 + VOLUME_NAME_MAX];
    uint64_t dev, ino;
    unsigned port;
    uint8_t request, status, acknowledged;
};

static inline bool volume_hex(const char *s, size_t n) {
    for (size_t i = 0; i < n; i++)
        if (!((s[i] >= '0' && s[i] <= '9') || (s[i] >= 'a' && s[i] <= 'f'))) return false;
    return s[n] == 0;
}

static inline bool volume_name_valid(const char *name) {
    if (strncmp(name, "OKDisk - ", 9)) return false;
    for (size_t i = 9; i < VOLUME_NAME_MAX; i++) {
        unsigned char c = (unsigned char)name[i];
        if (!c) return i > 9;
        if (!(c == ' ' || c == '-' || c == '_' || (c >= '0' && c <= '9') ||
              (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z'))) return false;
    }
    return false;
}

/* Darwin derives the network volume display name from the last export
 * component. Keep the random capability in its own component. */
static inline bool volume_source_valid(const char *source, const char *name) {
    const size_t prefix = sizeof(VOLUME_SOURCE_PREFIX) - 1;
    if (strncmp(source, VOLUME_SOURCE_PREFIX, prefix) || strspn(source + prefix, "0123456789abcdef") != 32)
        return false;
    const char *tail = source + prefix + 32;
    return name ? *tail == '/' && !strcmp(tail + 1, name) : !*tail;
}

/* Mount-table only: no server round trip or walking remote contents. A stacked
 * mount or an unexpectedly different owner/source is never safe to touch. */
enum volume_match { VOLUME_UNKNOWN = -1, VOLUME_ABSENT, VOLUME_OURS, VOLUME_OTHER };
static inline enum volume_match volume_at(const char *point, const char *source, int *flags) {
    int n = getfsstat(NULL, 0, MNT_NOWAIT);
    if (n <= 0 || n > 8192) return VOLUME_UNKNOWN;
    int cap = n + 16;
    struct statfs *table = calloc((size_t)cap, sizeof(*table));
    if (!table) return VOLUME_UNKNOWN;
    n = getfsstat(table, (int)((size_t)cap * sizeof(*table)), MNT_NOWAIT);
    enum volume_match match = n <= 0 || n >= cap ? VOLUME_UNKNOWN : VOLUME_ABSENT;
    for (int i = 0; i < n && n < cap; i++) {
        const struct statfs *m = &table[i];
        if (strcmp(point, m->f_mntonname)) continue;
        if (match != VOLUME_ABSENT || m->f_owner != geteuid() || strcmp(m->f_fstypename, "nfs") ||
            !*source || strcmp(source, m->f_mntfromname)) { match = VOLUME_OTHER; break; }
        match = VOLUME_OURS;
        if (flags) *flags = m->f_flags;
    }
    free(table);
    return match;
}

static inline bool volume_flags_ok(int flags) {
    /* Queued writes are fine; telling NFS to skip COMMIT (MNT_ASYNC) is not. */
    const int required = MNT_NOSUID | MNT_NODEV | MNT_NOEXEC;
    return (flags & required) == required && !(flags & (MNT_RDONLY | MNT_ASYNC | MNT_DONTBROWSE | MNT_AUTOMOUNTED));
}

/* Disk Arbitration can detach a user-owned NFS volume whose pathname is
 * blocked by Network Volumes privacy in the caller. diskutil is Apple's
 * client for this; use only its ordinary unmount of the exact recorded path. */
static inline void volume_diskutil_eject(const char *point) {
    const char *const argv[] = {"/usr/sbin/diskutil", "unmount", point, NULL};
    char *const env[] = {"PATH=/usr/bin:/bin:/usr/sbin:/sbin", NULL};
    posix_spawn_file_actions_t actions;
    if (posix_spawn_file_actions_init(&actions)) return;
    posix_spawnattr_t attr;
    if (posix_spawnattr_init(&attr)) { posix_spawn_file_actions_destroy(&actions); return; }
    pid_t pid;
    int rc = posix_spawn_file_actions_addopen(&actions, STDIN_FILENO, "/dev/null", O_RDONLY, 0) ||
             posix_spawn_file_actions_addopen(&actions, STDOUT_FILENO, "/dev/null", O_WRONLY, 0) ||
             posix_spawn_file_actions_addopen(&actions, STDERR_FILENO, "/dev/null", O_WRONLY, 0) ||
             posix_spawnattr_setflags(&attr, POSIX_SPAWN_CLOEXEC_DEFAULT) ||
             posix_spawn(&pid, argv[0], &actions, &attr, (char *const *)argv, env);
    posix_spawnattr_destroy(&attr);
    posix_spawn_file_actions_destroy(&actions);
    if (rc) return;
    for (unsigned i = 0; i < 60; ++i) {
        pid_t done = waitpid(pid, NULL, WNOHANG);
        if (done == pid || (done < 0 && errno != EINTR)) return;
        const struct timespec pause = {.tv_nsec = 100000000};
        nanosleep(&pause, NULL);
    }
    /* Only stop waiting on the diskutil child; never kill the bridge. The
     * OS may still finish the already submitted normal eject asynchronously. */
    (void)kill(pid, SIGKILL);
    while (waitpid(pid, NULL, 0) < 0 && errno == EINTR) {}
}

/* Only attempt a normal unmount; in particular, never trade a stuck volume for
 * discarded dirty data. Reconcile an eject racing the syscall. */
static inline int volume_eject(const char *point, const char *source) {
    enum volume_match match = volume_at(point, source, NULL);
    if (match == VOLUME_ABSENT) return 0;
    if (match != VOLUME_OURS) return match == VOLUME_OTHER ? EPERM : EIO;
    if (!unmount(point, MNT_NOBLOCK | MNT_NOFOLLOW)) return 0;
    int err = errno;
    if ((err == EPERM || err == EACCES) && volume_at(point, source, NULL) == VOLUME_OURS)
        volume_diskutil_eject(point);
    return volume_at(point, source, NULL) == VOLUME_ABSENT ? 0 : err;
}
#endif
