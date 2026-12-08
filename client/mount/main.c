#include "bridge.h"
#include "volume.h"

#include <CoreFoundation/CoreFoundation.h>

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
static bool managed;
static pid_t owner;
static void caught(int sig) { interrupted = sig; }

static void usage(FILE *out)
{
    fputs("Usage: okdisk-mount --host IP --port PORT --dir DIRID --path REMOTE_SUBPATH"
          " (started by okdisk-client)\n", out);
}

static int prepare_path(const char *name, char path[PATH_MAX], struct stat *where)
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
    *where = opened;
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

static int spawn_mount(pid_t *pid, const char *path, const char *source, unsigned port)
{
    char opts[256];
    snprintf(opts, sizeof(opts), "rw,nosync,noasync,nosuid,nodev,noexec,browse,vers=3,tcp,sec=sys,"
        "port=%u,mountport=%u,noresvport,retrycnt=0,soft,timeo=50,retrans=4,nolocks,noquota,deadtimeout=0,"
        "noac,nonegnamecache,readahead=0,nordirplus,rsize=65536,wsize=65536,dsize=16384", port, port);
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
    /* Keep the lease locked until mount_nfs has exited, even if this helper dies
     * in the middle of the syscall. Route both outputs to diagnostics. */
    if (!(err = posix_spawn_file_actions_adddup2(&files, STDERR_FILENO, STDOUT_FILENO)) &&
        !(err = posix_spawn_file_actions_addinherit_np(&files, STDERR_FILENO)) &&
        !(err = managed ? posix_spawn_file_actions_addinherit_np(&files, STDIN_FILENO) : 0) &&
        !(err = posix_spawnattr_setpgroup(&attr, 0)) &&
        !(err = posix_spawnattr_setsigmask(&attr, &mask)) &&
        !(err = posix_spawnattr_setsigdefault(&attr, &defaults)) &&
        !(err = posix_spawnattr_setflags(&attr, POSIX_SPAWN_SETPGROUP | POSIX_SPAWN_SETSIGMASK |
                                               POSIX_SPAWN_SETSIGDEF | POSIX_SPAWN_CLOEXEC_DEFAULT)))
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

static bool parent_gone(void) { return managed && getppid() != owner; }

static int wait_mount(pid_t pid, const struct server *s)
{
    int status;
    double deadline = clock_gettime_nsec_np(CLOCK_MONOTONIC_RAW) / 1e9 + 25.0;
    for (;;) {
        pid_t w = waitpid(pid, &status, WNOHANG);
        if (w == pid) break;
        if (w < 0 && errno != EINTR) { perror("okdisk-mount: waitpid"); return -1; }
        if (interrupted || parent_gone() || server_error(s) || clock_gettime_nsec_np(CLOCK_MONOTONIC_RAW) / 1e9 >= deadline) {
            fprintf(stderr, "okdisk-mount: %s\n", (interrupted || parent_gone()) ? "interrupted while mounting" :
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

static void report_status(uint8_t status, uint8_t ack)
{
    const uint8_t state[] = {status, ack};
    if (managed) (void)pwrite(STDIN_FILENO, state, sizeof(state), offsetof(struct volume_lease, status));
}

static bool discoverable(const char *point, const char *name)
{
    /* Confirm that macOS publishes this as a browsable volume, not just that a
     * directory opens. The Finder sidebar itself follows the user's settings. */
    CFURLEnumeratorRef volumes = CFURLEnumeratorCreateForMountedVolumes(NULL, kCFURLEnumeratorSkipInvisibles, NULL);
    if (!volumes) return false;
    bool found = false;
    CFURLRef url;
    char path[PATH_MAX];
    while (CFURLEnumeratorGetNextURL(volumes, &url, NULL) == kCFURLEnumeratorSuccess) {
        if (!CFURLGetFileSystemRepresentation(url, true, (UInt8 *)path, sizeof(path)) || strcmp(path, point)) continue;
        CFTypeRef value = NULL;
        found = CFURLCopyResourcePropertyForKey(url, kCFURLVolumeIsBrowsableKey, &value, NULL) &&
                value == kCFBooleanTrue;
        if (value) CFRelease(value);
        if (found && name) {
            CFTypeRef label = NULL;
            char actual[VOLUME_NAME_MAX];
            found = CFURLCopyResourcePropertyForKey(url, kCFURLVolumeLocalizedNameKey, &label, NULL) && label &&
                    CFGetTypeID(label) == CFStringGetTypeID() &&
                    CFStringGetCString(label, actual, sizeof(actual), kCFStringEncodingUTF8) && !strcmp(name, actual);
            if (label) CFRelease(label);
        }
        break;
    }
    CFRelease(volumes);
    return found;
}

int main(int argc, char **argv)
{
    if (argc == 2 && !strcmp(argv[1], "--help")) { usage(stderr); return 0; }
    const char *values[6] = {0};
    const char *keys[] = {"--host", "--port", "--dir", "--path", "--mountpoint", "--managed-by"};
    if (argc != 11 && argc != 13) { usage(stderr); return 2; }
    for (int i = 1; i < argc; i += 2) {
        int j = 0;
        while (j < 6 && strcmp(argv[i], keys[j])) j++;
        if (j == 6 || values[j]) { usage(stderr); return 2; }
        values[j] = argv[i + 1];
    }
    struct upstream u;
    if (!values[0] || !values[1] || !values[2] || !values[3] || !values[4] ||
        !upstream_init(&u, values[0], values[1], values[2], values[3])) {
        fputs("okdisk-mount: invalid endpoint or remote folder selection\n", stderr);
        return 2;
    }
    char path[PATH_MAX];
    struct stat where;
    if (volume_at(values[4], "", NULL) != VOLUME_ABSENT || prepare_path(values[4], path, &where) < 0 ||
        volume_at(path, "", NULL) != VOLUME_ABSENT) {
        fputs("okdisk-mount: local volume directory is not available\n", stderr);
        return 1;
    }
    struct volume_lease lease = {0};
    if (values[5]) {
        char *end;
        long pid = strtol(values[5], &end, 10);
        const char *base = strrchr(path, '/');
        struct stat st;
        if (*end || pid < 2 || pid > INT_MAX || pid != getppid() || strcmp(path, values[4]) ||
            fstat(STDIN_FILENO, &st) || !S_ISREG(st.st_mode) || st.st_uid != geteuid() || (st.st_mode & 077) ||
            pread(STDIN_FILENO, &lease, sizeof(lease), 0) != sizeof(lease) ||
            memcmp(lease.magic, VOLUME_LEASE, sizeof(lease.magic)) || !volume_name_valid(lease.name) ||
            !base || strcmp(base + 1, lease.name) || lease.dev != (uint64_t)where.st_dev || lease.ino != where.st_ino) {
            fputs("okdisk-mount: invalid or expired managed volume lease\n", stderr);
            return 1;
        }
        managed = true;
        owner = (pid_t)pid;
    }
    struct sigaction action = {.sa_handler = caught}, ignore = {.sa_handler = SIG_IGN};
    sigemptyset(&action.sa_mask);
    sigemptyset(&ignore.sa_mask);
    if (sigaction(SIGINT, &action, NULL) || sigaction(SIGTERM, &action, NULL) ||
        sigaction(SIGHUP, &action, NULL) || sigaction(SIGPIPE, &ignore, NULL)) {
        perror("okdisk-mount: sigaction"); return 1;
    }
    if (upstream_init_http() < 0) { fputs("okdisk-mount: unable to initialize libcurl\n", stderr); return 1; }
    const char *name = managed ? lease.name : NULL;
    struct server *s = server_start_named(&u, geteuid(), getegid(), name);
    if (!s) { perror("okdisk-mount: start loopback RPC listener"); upstream_cleanup_http(); return 1; }
    char source[sizeof(lease.source)] = {0};
    snprintf(source, sizeof(source), "127.0.0.1:%s", server_export(s));
    int code = 1;
    if (interrupted || parent_gone()) goto done;
    if (!volume_source_valid(source, name) || (managed && (pwrite(STDIN_FILENO, source, sizeof(source),
        offsetof(struct volume_lease, source)) != sizeof(source) || fsync(STDIN_FILENO)))) {
        fputs("okdisk-mount: could not record the native volume identity\n", stderr);
        goto done;
    }
    pid_t pid;
    int spawn_error = spawn_mount(&pid, path, source, server_port(s));
    if (spawn_error) {
        fprintf(stderr, "okdisk-mount: cannot launch /sbin/mount_nfs: %s\n", strerror(spawn_error));
        goto done;
    }
    int mounted = wait_mount(pid, s);
    server_seal_export(s);
    if (mounted < 0) {
        const char *detail;
        switch (server_mount_state(s)) {
        case MNT_DENIED: detail = "macOS NFS credentials or export rejected"; break;
        case MNT_FAILED: detail = "The remote folder is unavailable; check the configured endpoint"; break;
        case MNT_OK: detail = "NFS handshake succeeded, but macOS refused to attach the volume"; break;
        default: detail = "macOS did not attach the NFS volume; try from your signed-in desktop session"; break;
        }
        fprintf(stderr, "okdisk-mount: %s\n", detail);
    } else if (!interrupted && !parent_gone()) {
        int flags = 0;
        /* MNT_OK requires a live upstream browse for the exact export. The
         * checks below confirm OS attachment, not any process's file access. */
        if (server_mount_state(s) != MNT_OK) {
            fputs("okdisk-mount: no successful NFS handshake with a live remote folder\n", stderr);
        } else if (volume_at(path, source, &flags) != VOLUME_OURS || !volume_flags_ok(flags)) {
            fputs("okdisk-mount: macOS did not publish the expected writable, protected NFS mount\n", stderr);
        } else if (server_error(s)) {
            fprintf(stderr, "okdisk-mount: RPC listener failed: %s\n", strerror(server_error(s)));
        } else if (!discoverable(path, name)) {
            fputs("okdisk-mount: macOS did not publish this mount as a browsable volume with the expected name\n", stderr);
        } else if (!interrupted && !parent_gone() && write(STDOUT_FILENO, "READY\n", 6) == 6) {
            code = 0;
            report_status(VOLUME_READY, lease.request);
        }
    }
    /* A busy/blocked eject leaves the listener alive. When the parent goes away
     * we attempt an ordinary eject once, then stay alive if it can't be done. A
     * restarted client can request another attempt through the same lease. */
    bool eject = code != 0, saw_parent_gone = false, failed = false;
    uint8_t seen = lease.request;
    for (;;) {
        enum volume_match match = volume_at(path, source, NULL);
        if (match == VOLUME_ABSENT) break;
        if (match == VOLUME_OTHER) { code = 1; break; }
        if (interrupted) { interrupted = 0; eject = true; }
        if (!saw_parent_gone && parent_gone()) { saw_parent_gone = true; eject = true; }
        uint8_t request;
        if (managed && pread(STDIN_FILENO, &request, 1, offsetof(struct volume_lease, request)) == 1 && request != seen) {
            seen = request;
            eject = true;
        }
        if (!failed && server_error(s)) {
            failed = true;
            code = 1;
            eject = true;
            fputs("okdisk-mount: NFS listener failed\n", stderr);
        }
        if (eject) {
            eject = false;
            /* Let the kernel finish flushing with the listener available, but
             * no WRITE racing this unmount can create a new volatile range. */
            int drain_err = server_drain(s);
            int err = drain_err ? drain_err : volume_eject(path, source);
            if (!err) break;
            server_resume_writes(s);
            report_status(code ? VOLUME_FAILED : err == EBUSY ? VOLUME_BUSY : VOLUME_EJECT_DENIED, seen);
            if (drain_err) {
                fprintf(stderr, "okdisk-mount: eject blocked by uncommitted writes (%s). Resolve the storage error and retry. The helper will keep running.\n", strerror(err));
                continue;
            }
            fprintf(stderr, "okdisk-mount: could not eject (%s). Close files using this volume and retry or eject in Finder. The helper will keep running.\n", strerror(err));
        }
        pause_ms(250);
    }
done:
    /* An external detach is not proof of durability. Don't discard the
     * range or release the lease if the kernel did not drain it. */
    for (bool reported = false; server_stop(s);) {
        if (!reported) {
            fputs("okdisk-mount: volume no longer attached but writes are still uncommitted; retaining the bridge\n", stderr);
            reported = true;
        }
        pause_ms(1000);
    }
    upstream_cleanup_http();
    return code;
}
