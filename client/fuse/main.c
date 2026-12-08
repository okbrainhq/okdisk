/* Foreground macFUSE worker. The controller owns paths and process accounting;
 * this process alone may drain and eject its own live session. */
#include "engine/engine.h"
#include "driver/driver.h"
#include "volume.h"

#include <arpa/inet.h>
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <pthread.h>
#include <signal.h>
#include <stdatomic.h>
#include <sys/stat.h>
#include <time.h>

struct session {
    okfs *engine;
    struct volume_lease lease;
    struct volume_identity identity;
    const char *point;
    int readiness_fd;
    sigset_t stop_signals;
    atomic_bool initialized, finished;
    bool managed, ready, ejected, unprotected, output_failed;
    uint8_t generation;
};

static void usage(FILE *out) {
    fputs("Usage: okdisk-mount --host IP --port PORT --dir DIRID --path REMOTE_SUBPATH"
          " --mountpoint DIRECTORY [--managed-by PID]\n"
          "       okdisk-mount --check-runtime\n", out);
}

static unsigned decimal(const char *s, unsigned max) {
    if (!s || !*s || strspn(s, "0123456789") != strlen(s)) return 0;
    errno = 0;
    unsigned long n = strtoul(s, NULL, 10);
    return errno || n > max ? 0 : (unsigned)n;
}

static bool normalize_path(char path[1025], const char *s) {
    if (*s == '/') ++s;
    size_t n = strlen(s);
    if (n && s[n - 1] == '/') --n;
    if (n > 1024 || (*s && !n) || *s == '-') return false;
    memcpy(path, s, n);
    path[n] = 0;
    if (!n) return true;
    for (const char *p = path;;) {
        size_t len = strcspn(p, "/");
        if (!len || len > 255 || (len == 1 && p[0] == '.') || (len == 2 && !memcmp(p, "..", 2))) return false;
        for (size_t i = 0; i < len; ++i) {
            unsigned char c = (unsigned char)p[i];
            if (c < 32 || c == 127 || c == '\\') return false;
        }
        if (!p[len]) return true;
        p += len + 1;
    }
}

static bool prepare_point(const char *arg, char point[PATH_MAX], struct stat *st) {
    const struct volume_identity absent = {0};
    struct stat lst;
    if (*arg != '/' || volume_at(arg, &absent, NULL) != VOLUME_ABSENT || lstat(arg, &lst) ||
        !S_ISDIR(lst.st_mode) || lst.st_uid != geteuid() || (lst.st_mode & 0777) != 0700 ||
        !realpath(arg, point) || volume_at(point, &absent, NULL) != VOLUME_ABSENT) return false;
    int fd = open(point, O_RDONLY | O_DIRECTORY | O_NOFOLLOW_ANY | O_CLOEXEC);
    if (fd < 0) return false;
    struct statfs fs;
    if (fstat(fd, st) || st->st_dev != lst.st_dev || st->st_ino != lst.st_ino ||
        st->st_mode != lst.st_mode || st->st_uid != lst.st_uid || fstatfs(fd, &fs) || !(fs.f_flags & MNT_LOCAL)) {
        close(fd);
        return false;
    }
    DIR *dir = fdopendir(fd);
    if (!dir) { close(fd); return false; }
    errno = 0;
    struct dirent *entry;
    while ((entry = readdir(dir))) if (strcmp(entry->d_name, ".") && strcmp(entry->d_name, "..")) break;
    bool empty = !entry && !errno;
    closedir(dir);
    return empty;
}

static bool managed_lease(struct session *s, const char *const args[], unsigned port, const char *path,
                          const struct stat *point) {
    struct stat st;
    struct volume_lease *v = &s->lease;
    const char *name = strrchr(s->point, '/') + 1;
    unsigned parent = decimal(args[5], INT_MAX);
    if (parent < 2 || (pid_t)parent != getppid() || strcmp(args[4], s->point) || fstat(STDIN_FILENO, &st) ||
        !S_ISREG(st.st_mode) || st.st_uid != geteuid() || st.st_nlink != 1 || (st.st_mode & 077) ||
        pread(STDIN_FILENO, v, sizeof(*v), 0) != sizeof(*v) || memcmp(v->magic, VOLUME_LEASE, sizeof(v->magic)) ||
        !volume_name_valid(v->name) || !volume_hex(v->token, VOLUME_TOKEN_LEN) || strcmp(v->name, name) ||
        !memchr(v->host, 0, sizeof(v->host)) || !memchr(v->dir, 0, sizeof(v->dir)) || !memchr(v->path, 0, sizeof(v->path)) ||
        strcmp(v->host, args[0]) || v->port != port || strcmp(v->dir, args[2]) || strcmp(v->path, path) ||
        v->dev != (uint64_t)point->st_dev || v->ino != point->st_ino || *v->identity.source || v->status != VOLUME_STARTING)
        return false;
    /* The parent and child share the original flock; do not unlock it. Prevent
     * later execs from inheriting either the lease or the readiness pipe. */
    if (fcntl(STDIN_FILENO, F_SETFD, FD_CLOEXEC) == -1) return false;
    s->readiness_fd = fcntl(STDOUT_FILENO, F_DUPFD_CLOEXEC, STDERR_FILENO + 1);
    return s->readiness_fd >= 0 && dup2(STDERR_FILENO, STDOUT_FILENO) != -1;
}

static void status(struct session *s, enum volume_status value) {
    if (!s->managed) return;
    const uint8_t fields[] = {(uint8_t)value, s->generation};
    ssize_t n;
    do { n = pwrite(STDIN_FILENO, fields, sizeof(fields), offsetof(struct volume_lease, status)); } while (n < 0 && errno == EINTR);
    if (n != sizeof(fields)) fputs("okdisk-mount: could not update the controller lease\n", stderr);
}

static bool stop_requested(struct session *s) {
    sigset_t pending;
    int caught;
    if (!sigpending(&pending) && (sigismember(&pending, SIGINT) || sigismember(&pending, SIGTERM) || sigismember(&pending, SIGHUP))) {
        if (!sigwait(&s->stop_signals, &caught)) return true;
    }
    uint8_t next;
    if (s->managed && pread(STDIN_FILENO, &next, sizeof(next), offsetof(struct volume_lease, request)) == sizeof(next) &&
        next != s->generation) {
        s->generation = next;
        return true;
    }
    return false;
}

static void pause_poll(void) { nanosleep(&(struct timespec){.tv_nsec = 100000000}, NULL); }

static void initialized(void *arg) { atomic_store(&((struct session *)arg)->initialized, true); }

static void publish_ready(struct session *s) {
    if (s->managed && (pwrite(STDIN_FILENO, &s->identity, sizeof(s->identity),
                             offsetof(struct volume_lease, identity)) != sizeof(s->identity) || fsync(STDIN_FILENO))) {
        s->output_failed = true;
        return;
    }
    char line[VOLUME_READY_SIZE + 1] = "READY\n";
    if (s->managed) volume_ready_line(line, s->lease.token);
    size_t len = strlen(line);
    ssize_t n;
    do { n = write(s->readiness_fd, line, len); } while (n < 0 && errno == EINTR);
    /* An interrupted/restarted controller can recover READY from its locked
     * lease. An EPIPE is not a reason to tear down a filesystem. */
    if (n != (ssize_t)len && !(s->managed && n < 0 && errno == EPIPE)) { s->output_failed = true; return; }
    status(s, VOLUME_READY);
    s->ready = true;
}

static void eject(struct session *s) {
    /* Pin and verify the actual volume; never eject by pathname (a pathname can
     * be reused) or force. O_EVTONLY avoids keeping a file open for data I/O. */
    enum volume_match match = volume_at(s->point, &s->identity, NULL);
    if (match == VOLUME_ABSENT) return; /* observe the driver exit */
    if (match != VOLUME_OURS) { status(s, VOLUME_EJECT_DENIED); return; }
    int fd = open(s->point, O_EVTONLY | O_DIRECTORY | O_NOFOLLOW_ANY | O_CLOEXEC);
    struct statfs fs;
    if (fd < 0 || fstatfs(fd, &fs) || !volume_fs_matches(&fs, s->point, &s->identity)) {
        if (fd >= 0) close(fd);
        status(s, VOLUME_EJECT_DENIED);
        return;
    }
    if (okfs_drain(s->engine)) {
        close(fd);
        (void)okfs_resume(s->engine);
        status(s, VOLUME_DIRTY);
        fputs("okdisk-mount: eject refused; writes are not confirmed on the server\n", stderr);
        return;
    }
    int err = ENOTSUP;
    if (__builtin_available(macOS 16.0, *)) err = funmount(fd, MNT_NOBLOCK) ? errno : 0;
    close(fd);
    if (!err || volume_at(s->point, &s->identity, NULL) == VOLUME_ABSENT) {
        s->ejected = true;
        return;
    }
    (void)okfs_resume(s->engine);
    status(s, err == EBUSY ? VOLUME_BUSY : VOLUME_EJECT_DENIED);
    fprintf(stderr, "okdisk-mount: macOS refused normal eject: %s\n", strerror(err));
}

static void *monitor(void *arg) {
    struct session *s = arg;
    bool requested = false, tried_bad_attach = false;
    while (!atomic_load(&s->finished)) {
        requested |= stop_requested(s);
        if (atomic_load(&s->initialized) && !*s->identity.source) {
            struct statfs fs;
            if (volume_at(s->point, NULL, &fs) == VOLUME_OURS) {
                strlcpy(s->identity.source, fs.f_mntfromname, sizeof(s->identity.source));
                s->identity.fsid = fs.f_fsid;
                s->unprotected = !volume_flags_ok(fs.f_flags);
                if (!requested && !s->unprotected) publish_ready(s);
                if (s->unprotected || s->output_failed) {
                    fputs("okdisk-mount: the expected writable, browsable FSKit volume could not be confirmed\n", stderr);
                    status(s, VOLUME_FAILED);
                }
            }
        }
        if (!s->ejected && *s->identity.source && (requested || (!tried_bad_attach && (s->unprotected || s->output_failed)))) {
            requested = false;
            tried_bad_attach = true;
            eject(s);
        }
        pause_poll();
    }
    return NULL;
}

static int first_entry(void *arg, const char *name, const struct stat *st, off_t offset) {
    (void)arg; (void)name; (void)st; (void)offset;
    return 1;
}

static int runtime_check(void) {
    char err[512] = {0};
    if (!okfuse_driver_probe(err, sizeof(err))) return 0;
    fprintf(stderr, "okdisk-mount: compatible macFUSE with FSKit is required. See https://macfuse.github.io/ and enable the macFUSE file system extension yourself.%s%s\n",
            *err ? " " : "", err);
    return VOLUME_EXIT_RUNTIME;
}

int main(int argc, char **argv) {
    static const char *const keys[] = {"--host", "--port", "--dir", "--path", "--mountpoint", "--managed-by"};
    const char *args[6] = {0};
    if (argc == 2 && !strcmp(argv[1], "--help")) { usage(stdout); return 0; }
    if (argc == 2 && !strcmp(argv[1], "--check-runtime")) return runtime_check();
    if (argc != 11 && argc != 13) { usage(stderr); return 2; }
    for (int i = 1; i < argc; i += 2) {
        size_t j = 0;
        while (j < 6 && strcmp(argv[i], keys[j])) ++j;
        if (j == 6 || args[j]) { usage(stderr); return 2; }
        args[j] = argv[i+1];
    }
    struct in6_addr ip;
    unsigned port = decimal(args[1], 65535);
    char remote[1025], point[PATH_MAX];
    if (!args[0] || !port || !args[2] || !volume_hex(args[2], 32) || !args[3] || !normalize_path(remote, args[3]) || !args[4] ||
        (inet_pton(AF_INET, args[0], &ip) != 1 && inet_pton(AF_INET6, args[0], &ip) != 1)) {
        fputs("okdisk-mount: invalid endpoint or remote folder selection\n", stderr);
        return 2;
    }
    struct session s = {.managed = args[5] != NULL, .point = point, .readiness_fd = STDOUT_FILENO};
    struct stat where;
    if (!prepare_point(args[4], point, &where)) {
        fputs("okdisk-mount: local volume directory is not available (requires an empty private directory)\n", stderr);
        return 1;
    }
    if (s.managed && !managed_lease(&s, args, port, remote, &where)) {
        fputs("okdisk-mount: invalid or expired managed volume lease\n", stderr);
        return 1;
    }
    /* Block these for all FUSE/HTTP threads; only the monitor consumes soft
     * signals. In particular a SIGTERM must not retire a dirty session. */
    sigemptyset(&s.stop_signals);
    sigaddset(&s.stop_signals, SIGTERM);
    sigaddset(&s.stop_signals, SIGINT);
    sigaddset(&s.stop_signals, SIGHUP);
    if (signal(SIGPIPE, SIG_IGN) == SIG_ERR || pthread_sigmask(SIG_BLOCK, &s.stop_signals, NULL)) return 1;
    int rc = runtime_check();
    if (rc) { status(&s, VOLUME_RUNTIME); return rc; }
    if (stop_requested(&s)) { status(&s, VOLUME_CLEAN); return 0; }

    const struct okfs_config engine = {.host = args[0], .port = args[1], .directory_id = args[2],
                                       .remote_root = remote, .uid = geteuid(), .gid = getegid()};
    rc = okfs_init(&engine, &s.engine);
    if (!rc) {
        /* Verify a live listing for the exact upstream folder. This is plain
         * HTTP, not server authentication. Never fetch file contents here. */
        okfs_handle h;
        rc = okfs_opendir(s.engine, "/", &h);
        if (!rc) {
            rc = okfs_readdir(s.engine, h, 0, first_entry, NULL);
            int close_rc = okfs_releasedir(s.engine, h);
            if (!rc) rc = close_rc;
        }
    }
    if (rc) {
        fprintf(stderr, "okdisk-mount: could not list the selected server folder: %s\n", strerror(-rc));
        status(&s, VOLUME_FAILED);
        if (s.engine && !okfs_drain(s.engine)) (void)okfs_destroy(s.engine);
        return 1;
    }
    if (stop_requested(&s)) {
        rc = okfs_drain(s.engine);
        if (!rc) rc = okfs_destroy(s.engine);
        status(&s, rc ? VOLUME_DIRTY : VOLUME_CLEAN);
        return rc ? 1 : 0;
    }
    char rechecked[PATH_MAX];
    struct stat again;
    if (!prepare_point(point, rechecked, &again) || strcmp(rechecked, point) ||
        where.st_dev != again.st_dev || where.st_ino != again.st_ino) {
        fputs("okdisk-mount: the volume directory changed before attachment\n", stderr);
        status(&s, VOLUME_FAILED);
        if (!okfs_drain(s.engine)) (void)okfs_destroy(s.engine);
        return 1;
    }
    pthread_t thread;
    rc = pthread_create(&thread, NULL, monitor, &s);
    if (rc) {
        fprintf(stderr, "okdisk-mount: could not start the volume monitor: %s\n", strerror(rc));
        status(&s, VOLUME_FAILED);
        if (!okfs_drain(s.engine)) (void)okfs_destroy(s.engine);
        return 1;
    }
    const struct okfuse_driver_config mount = {
        .engine = s.engine, .mountpoint = point, .volume_name = s.managed ? s.lease.name : "OKDisk",
        .initialized = initialized, .initialized_arg = &s
    };
    char err[512] = {0};
    rc = okfuse_driver_run(&mount, err, sizeof(err));
    atomic_store(&s.finished, true);
    pthread_join(thread, NULL);
    if (rc) fprintf(stderr, "okdisk-mount: FSKit session failed: %s\n", *err ? err : strerror(rc));

    /* An external eject can end the OS session without going through our
     * drain. Preserve pending writes in the worker and report failure rather
     * than discard them. A new request retries the drain without remounting. */
    while (okfs_drain(s.engine) || okfs_destroy(s.engine)) {
        status(&s, VOLUME_DIRTY);
        fputs("okdisk-mount: writes remain unconfirmed; keep the worker running and retry after restoring the server connection\n", stderr);
        while (!stop_requested(&s)) pause_poll();
    }
    enum volume_match match = volume_at(point, &s.identity, NULL);
    for (unsigned i = 0; i < 10 && match == VOLUME_OURS; ++i) {
        pause_poll();
        match = volume_at(point, &s.identity, NULL);
    }
    bool clean = match == VOLUME_ABSENT && !rc && !s.unprotected && !s.output_failed && (s.ready || s.ejected);
    status(&s, clean ? VOLUME_CLEAN : VOLUME_FAILED);
    return clean ? 0 : 1;
}
