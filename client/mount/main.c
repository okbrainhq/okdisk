#include "bridge.h"

#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <signal.h>
#include <spawn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mount.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

extern char **environ;
static volatile sig_atomic_t interrupted;
static void caught(int sig) { interrupted = sig; }

static void usage(FILE *out)
{
    fputs("Usage: okdisk-mount --host IP --port PORT --dir DIRID --path REMOTE_SUBPATH"
          " --mountpoint LOCAL_EXISTING_EMPTY_DIR\n", out);
}

static int prepare_path(const char *name, char path[PATH_MAX])
{
    struct stat st, opened;
    if (lstat(name, &st) || !realpath(name, path)) return -1;
    if (!S_ISDIR(st.st_mode) || st.st_uid != geteuid() || (st.st_mode & 077) ||
        (st.st_mode & 0700) != 0700) { errno = EACCES; return -1; }
    int fd = open(path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return -1;
    if (fstat(fd, &opened) || opened.st_ino != st.st_ino || opened.st_dev != st.st_dev ||
        opened.st_uid != st.st_uid || opened.st_mode != st.st_mode) {
        close(fd); errno = EACCES; return -1;
    }
    DIR *dp = fdopendir(fd);
    if (!dp) { int err = errno; close(fd); errno = err; return -1; }
    errno = 0;
    struct dirent *de;
    while ((de = readdir(dp))) if (strcmp(de->d_name, ".") && strcmp(de->d_name, "..")) break;
    int err = de ? ENOTEMPTY : errno;
    closedir(dp);
    errno = err;
    return err ? -1 : 0;
}

enum mount_state { CHECK_ERROR = -1, ABSENT, OUR_MOUNT, OTHER_MOUNT };
static enum mount_state check_mount(const char *path, const char *source, int *flags)
{
    struct statfs *entries;
    int n = getmntinfo(&entries, MNT_NOWAIT);
    if (n <= 0) return CHECK_ERROR;
    for (int i = n - 1; i >= 0; i--) {
        const struct statfs *m = &entries[i];
        if (strcmp(m->f_mntonname, path)) continue;
        if (strcmp(m->f_fstypename, "nfs") || strcmp(m->f_mntfromname, source)) return OTHER_MOUNT;
        if (flags) *flags = m->f_flags;
        return OUR_MOUNT;
    }
    return ABSENT;
}

static int spawn_mount(pid_t *pid, const char *path, const char *source, unsigned port)
{
    char opts[256];
    snprintf(opts, sizeof(opts), "ro,nosuid,nodev,noexec,nobrowse,vers=3,tcp,sec=sys,"
        "port=%u,mountport=%u,noresvport,retrycnt=0,soft,timeo=10,retrans=3,nolocks,noquota,deadtimeout=15,"
        "noac,nonegnamecache,readahead=0,nordirplus,rsize=65536,dsize=16384", port, port);
    const char *const argv[] = {"/sbin/mount_nfs", "-o", opts, source, path, NULL};
    posix_spawn_file_actions_t files;
    int err = posix_spawn_file_actions_init(&files);
    if (err) return err;
    posix_spawnattr_t attr;
    err = posix_spawnattr_init(&attr);
    if (err) { posix_spawn_file_actions_destroy(&files); return err; }
    sigset_t mask, defaults;
    sigemptyset(&mask);
    sigemptyset(&defaults);
    sigaddset(&defaults, SIGINT);
    sigaddset(&defaults, SIGTERM);
    sigaddset(&defaults, SIGHUP);
    sigaddset(&defaults, SIGPIPE);
    if (!(err = posix_spawn_file_actions_adddup2(&files, STDERR_FILENO, STDOUT_FILENO)) &&
        !(err = posix_spawnattr_setpgroup(&attr, 0)) &&
        !(err = posix_spawnattr_setsigmask(&attr, &mask)) &&
        !(err = posix_spawnattr_setsigdefault(&attr, &defaults)) &&
        !(err = posix_spawnattr_setflags(&attr, POSIX_SPAWN_SETPGROUP | POSIX_SPAWN_SETSIGMASK |
                                               POSIX_SPAWN_SETSIGDEF)))
        err = posix_spawn(pid, argv[0], &files, &attr, (char *const *)argv, environ);
    posix_spawnattr_destroy(&attr);
    posix_spawn_file_actions_destroy(&files);
    return err;
}

static void pause_ms(long ms)
{
    struct timespec t = {ms / 1000, (ms % 1000) * 1000000};
    nanosleep(&t, NULL);
}

static int wait_mount(pid_t pid, const struct server *s)
{
    int status;
    double deadline = clock_gettime_nsec_np(CLOCK_MONOTONIC_RAW) / 1e9 + 25.0;
    for (;;) {
        pid_t w = waitpid(pid, &status, WNOHANG);
        if (w == pid) break;
        if (w < 0 && errno != EINTR) { perror("okdisk-mount: waitpid"); return -1; }
        if (interrupted || server_error(s) || clock_gettime_nsec_np(CLOCK_MONOTONIC_RAW) / 1e9 >= deadline) {
            fprintf(stderr, "okdisk-mount: %s\n", interrupted ? "interrupted while mounting" :
                    server_error(s) ? "RPC listener failed while mounting" : "mount_nfs timed out");
            kill(pid, SIGTERM);
            for (int i = 0; i < 20; i++) {
                pid_t done = waitpid(pid, &status, WNOHANG);
                if (done == pid || (done < 0 && errno != EINTR)) return -1;
                pause_ms(100);
            }
            kill(pid, SIGKILL);
            while (waitpid(pid, &status, 0) < 0 && errno == EINTR) {}
            return -1;
        }
        pause_ms(50);
    }
    if (WIFEXITED(status) && WEXITSTATUS(status) == 0) return 0;
    if (WIFEXITED(status)) fprintf(stderr, "okdisk-mount: mount_nfs exited %d; no elevation attempted\n", WEXITSTATUS(status));
    else fprintf(stderr, "okdisk-mount: mount_nfs terminated by signal %d\n", WTERMSIG(status));
    return -1;
}

static int check_access(const char *path)
{
    /* Open just the root, not a directory listing. A mount can be attached
     * even though the caller's session is not allowed to open the volume. */
    int fd = open(path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return -1;
    close(fd);
    return 0;
}

static int detach(const char *path, const char *source)
{
    enum mount_state state = check_mount(path, source, NULL);
    if (state == ABSENT || state == OTHER_MOUNT) return 0;
    if (state == CHECK_ERROR) { perror("okdisk-mount: cannot check mount for cleanup"); return -1; }
    if (unmount(path, MNT_NOBLOCK | MNT_NOFOLLOW) == 0) return 0;
    int err = errno;
    if (err == EBUSY && check_mount(path, source, NULL) == OUR_MOUNT) {
        fprintf(stderr, "okdisk-mount: mount busy; forcing unmount of the managed read-only volume\n");
        if (unmount(path, MNT_FORCE | MNT_NOFOLLOW) == 0) return 0;
        err = errno;
    }
    state = check_mount(path, source, NULL);
    if (state == ABSENT || state == OTHER_MOUNT) return 0;
    fprintf(stderr, "okdisk-mount: unable to unmount %s: %s\n", path, strerror(err));
    return -1;
}

int main(int argc, char **argv)
{
    if (argc == 2 && !strcmp(argv[1], "--help")) { usage(stderr); return 0; }
    const char *values[5] = {0};
    const char *keys[] = {"--host", "--port", "--dir", "--path", "--mountpoint"};
    if (argc != 11) { usage(stderr); return 2; }
    for (int i = 1; i < argc; i += 2) {
        int j = 0;
        while (j < 5 && strcmp(argv[i], keys[j])) j++;
        if (j == 5 || values[j]) { usage(stderr); return 2; }
        values[j] = argv[i + 1];
    }
    struct upstream u;
    if (!upstream_init(&u, values[0], values[1], values[2], values[3])) {
        fputs("okdisk-mount: expected a numeric IPv4/IPv6 address, port 1–65535,"
              " 32-character lowercase hex directory ID, and valid remote subpath\n", stderr);
        return 2;
    }
    char path[PATH_MAX];
    if (prepare_path(values[4], path) < 0) {
        fprintf(stderr, "okdisk-mount: mountpoint must be an existing empty private directory"
                        " (mode 0700) owned by the caller: %s\n", strerror(errno));
        return 1;
    }
    if (check_mount(path, "", NULL) != ABSENT) {
        fputs("okdisk-mount: mountpoint already mounted or mount table unavailable\n", stderr);
        return 1;
    }

    struct sigaction action = {.sa_handler = caught}, ignore = {.sa_handler = SIG_IGN};
    sigemptyset(&action.sa_mask);
    sigemptyset(&ignore.sa_mask);
    if (sigaction(SIGINT, &action, NULL) || sigaction(SIGTERM, &action, NULL) ||
        sigaction(SIGHUP, &action, NULL) || sigaction(SIGPIPE, &ignore, NULL)) {
        perror("okdisk-mount: sigaction"); return 1;
    }
    if (upstream_init_http() < 0) { fputs("okdisk-mount: unable to initialize libcurl\n", stderr); return 1; }
    struct server *s = server_start(&u, geteuid(), getegid());
    if (!s) { perror("okdisk-mount: start loopback RPC listener"); upstream_cleanup_http(); return 1; }
    char source[64];
    snprintf(source, sizeof(source), "127.0.0.1:%s", server_export(s));
    int code = 1;
    if (interrupted) goto done;
    pid_t pid;
    int spawn_error = spawn_mount(&pid, path, source, server_port(s));
    if (spawn_error) {
        fprintf(stderr, "okdisk-mount: cannot launch /sbin/mount_nfs: %s\n", strerror(spawn_error));
        goto done;
    }
    if (wait_mount(pid, s) < 0) {
        static const char *const details[] = {
            "no RPC reached the loopback listener", "RPC received, but no MOUNT request completed",
            "MOUNT credential or export path denied", "upstream browse failed during MOUNT",
            "MOUNT handshake succeeded but the native helper failed",
        };
        fprintf(stderr, "okdisk-mount: %s\n", details[server_mount_state(s)]);
    } else if (!interrupted) {
        server_seal_export(s);
        int flags = 0, required = MNT_RDONLY | MNT_NOSUID | MNT_NODEV | MNT_NOEXEC;
        if (check_mount(path, source, &flags) != OUR_MOUNT || (flags & required) != required) {
            fputs("okdisk-mount: mount_nfs returned success but the expected protected NFS mount was not found\n", stderr);
        } else if (server_error(s)) {
            fprintf(stderr, "okdisk-mount: RPC listener failed: %s\n", strerror(server_error(s)));
        } else if (check_access(path) < 0) {
            fprintf(stderr, "okdisk-mount: NFS attached but opening its root failed: %s\n", strerror(errno));
        } else if (!interrupted && write(STDOUT_FILENO, "READY\n", 6) != 6) {
            perror("okdisk-mount: write readiness notification");
        } else if (!interrupted) {
            code = 0;
            while (!interrupted) {
                pause_ms(250);
                int err = server_error(s);
                if (err) fprintf(stderr, "okdisk-mount: RPC listener failed: %s\n", strerror(err));
                if (err || (!interrupted && check_mount(path, source, NULL) != OUR_MOUNT)) {
                    if (!err) fputs("okdisk-mount: managed NFS mount disappeared or is no longer verifiable\n", stderr);
                    code = 1;
                    break;
                }
            }
        }
    }
    if (detach(path, source) < 0) code = 1;
done:
    server_stop(s);
    upstream_cleanup_http();
    return code;
}
