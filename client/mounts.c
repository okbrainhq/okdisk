#include "client.h"

#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <spawn.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mount.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#define MAX_MOUNTS 16
#define START_MS 30000
#define STOP_MS 12000

extern char **environ;
enum phase { UNUSED, STARTING, MOUNTED, STOPPING, STOPPED, FAILED };
static const char *const phases[] = { "", "starting", "mounted", "stopping", "stopped", "failed" };
struct mount {
    unsigned id;
    pid_t pid;
    enum phase phase;
    uint64_t deadline;
    bool requested_stop;
    bool ready;
    bool detach_unconfirmed;
    int out, err;
    size_t ready_read, diagnostic_len;
    struct endpoint endpoint;
    char dir[DIR_LEN + 1], path[REMOTE_MAX + 1], point[PATH_MAX];
    char message[192], diagnostic[2048];
    dev_t dev;
    ino_t ino;
};
static pthread_mutex_t lock = PTHREAD_MUTEX_INITIALIZER;
static struct mount records[MAX_MOUNTS];
static unsigned serial;
static char executable[PATH_MAX];

void mounts_init(const char *worker) { strlcpy(executable, worker, sizeof(executable)); }

/* Only the mount table is consulted once the helper starts. Do not open or walk the
 * resulting remote filesystem (particularly not during cleanup or failure reporting). */
static int mounted_at(const char *point) {
    int n = getfsstat(NULL, 0, MNT_NOWAIT);
    if (n < 0 || n > 8192) return -1;
    int capacity = n + 16;
    struct statfs *table = calloc((size_t)capacity, sizeof(*table));
    if (!table) return -1;
    int got = getfsstat(table, (int)(sizeof(*table) * (size_t)capacity), MNT_NOWAIT);
    int result = got < 0 || got >= capacity ? -1 : 0;
    for (int i = 0; i < got && i < capacity; ++i)
        if (!strcmp(point, table[i].f_mntonname)) { result = 1; break; }
    free(table);
    return result;
}

/* Walk from / using directory descriptors so no component can be a symlink.
 * Non-owner writable ancestors are unsafe except root-owned sticky directories. */
static int safe_point(const char *point, struct stat *result, char *canonical) {
    size_t len = strlen(point);
    if (len < 2 || len >= PATH_MAX || point[0] != '/' || point[len - 1] == '/' || !valid_utf8(point)) return -1;
    for (size_t i = 0; i < len; ++i)
        if ((unsigned char)point[i] < 32 || (unsigned char)point[i] == 127) return -1;
    if (mounted_at(point) != 0) return -1;
    int fd = open("/", O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    if (fd < 0) return -1;
    char path[PATH_MAX];
    strlcpy(path, point + 1, sizeof(path));
    char *part = path;
    for (;;) {
        char *slash = strchr(part, '/');
        if (slash) *slash = '\0';
        if (!*part || !strcmp(part, ".") || !strcmp(part, "..")) { close(fd); return -1; }
        int next = openat(fd, part, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC | O_NONBLOCK);
        close(fd);
        if (next < 0) return -1;
        fd = next;
        struct stat s;
        if (fstat(fd, &s) != 0 || (s.st_uid != 0 && s.st_uid != geteuid()) ||
            ((s.st_mode & 022) && !(slash && s.st_uid == 0 && (s.st_mode & S_ISVTX)))) {
            close(fd);
            return -1;
        }
        if (!slash) { *result = s; break; }
        part = slash + 1;
    }
    struct statfs fs;
    if (result->st_uid != geteuid() || fstatfs(fd, &fs) != 0 || !(fs.f_flags & MNT_LOCAL) ||
        (fs.f_flags & MNT_RDONLY) || fcntl(fd, F_GETPATH, canonical) != 0 ||
        (strcmp(point, canonical) && mounted_at(canonical) != 0)) { close(fd); return -1; }
    DIR *dir = fdopendir(fd);
    if (!dir) { close(fd); return -1; }
    bool empty = true;
    for (;;) {
        errno = 0;
        struct dirent *ent = readdir(dir);
        if (!ent) { if (errno) empty = false; break; }
        if (strcmp(ent->d_name, ".") && strcmp(ent->d_name, "..")) { empty = false; break; }
    }
    if (!empty) { closedir(dir); return -1; }
    /* Keep the directory open through spawn and compare it with the canonical name. */
    int checked = dup(dirfd(dir));
    closedir(dir);
    if (checked < 0) return -1;
    if (fcntl(checked, F_SETFD, FD_CLOEXEC) != 0) { close(checked); return -1; }
    return checked;
}

static bool nested(const char *a, const char *b) {
    size_t n = strlen(a);
    return !strncmp(a, b, n) && (b[n] == '\0' || b[n] == '/');
}

static void stop_process(struct mount *m, const char *why, bool requested) {
    if (m->phase == STOPPING || m->pid <= 0) return;
    m->requested_stop = requested;
    strlcpy(m->message, why, sizeof(m->message));
    m->phase = STOPPING;
    m->deadline = now_ms() + STOP_MS;
    /* Only a direct, unreaped child is ever signaled; no saved PIDs or process groups. */
    if (kill(m->pid, SIGTERM) != 0 && errno != ESRCH)
        snprintf(m->message, sizeof(m->message), "Could not stop helper: %s", strerror(errno));
}

static void drain(struct mount *m, int *src, bool stdout_pipe) {
    static const char ready[] = "READY\n";
    char buf[512];
    for (int i = 0; *src >= 0 && i < 8; ++i) {
        ssize_t n = read(*src, buf, sizeof(buf));
        if (n == -1 && (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR)) return;
        if (n <= 0) {
            close(*src);
            *src = -1;
            if (stdout_pipe && !m->ready) stop_process(m, "Helper closed stdout before reporting readiness", false);
            return;
        }
        if (stdout_pipe) {
            if ((size_t)n > sizeof(ready) - 1 - m->ready_read || memcmp(ready + m->ready_read, buf, (size_t)n)) {
                stop_process(m, "Unexpected helper stdout; expected only READY followed by a newline", false);
                close(*src);
                *src = -1;
                return;
            }
            m->ready_read += (size_t)n;
            m->ready = m->ready_read == sizeof(ready) - 1;
        } else {
            size_t add = (size_t)n;
            if (m->diagnostic_len + add >= sizeof(m->diagnostic)) {
                size_t drop = m->diagnostic_len + add + 1 - sizeof(m->diagnostic);
                m->diagnostic_len -= drop;
                memmove(m->diagnostic, m->diagnostic + drop, m->diagnostic_len);
            }
            for (size_t j = 0; j < add; ++j) if (!buf[j]) buf[j] = '?';
            memcpy(m->diagnostic + m->diagnostic_len, buf, add);
            m->diagnostic_len += add;
            m->diagnostic[m->diagnostic_len] = '\0';
        }
    }
}

static void tick_locked(void) {
    uint64_t now = now_ms();
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        struct mount *m = &records[i];
        if (m->pid <= 0) continue;
        drain(m, &m->out, true);
        drain(m, &m->err, false);
        int status;
        pid_t result = waitpid(m->pid, &status, WNOHANG);
        if (result > 0 || (result < 0 && errno == ECHILD)) {
            m->pid = 0;
            drain(m, &m->err, false);
            if (m->out >= 0) { close(m->out); m->out = -1; }
            if (m->err >= 0) { close(m->err); m->err = -1; }
            int attached = mounted_at(m->point);
            m->detach_unconfirmed = attached != 0;
            if (m->requested_stop && result > 0 && WIFEXITED(status) && WEXITSTATUS(status) == 0 && attached == 0) {
                m->phase = STOPPED;
                strlcpy(m->message, "Helper exited and mountpoint is detached", sizeof(m->message));
            } else {
                m->phase = FAILED;
                if (attached != 0)
                    strlcpy(m->message, "Helper exited; mountpoint may still be attached. Check it in macOS.", sizeof(m->message));
                else if (result < 0) strlcpy(m->message, "Lost track of the helper process", sizeof(m->message));
                else if (WIFEXITED(status)) {
                    unsigned code = (unsigned)WEXITSTATUS(status);
                    if (*m->message && !m->requested_stop) {
                        char tail[32];
                        snprintf(tail, sizeof(tail), " (exit %u)", code);
                        strlcat(m->message, tail, sizeof(m->message));
                    } else snprintf(m->message, sizeof(m->message), "Helper exited with status %u%s", code,
                                    m->ready ? "" : " before confirming readiness");
                } else if (!*m->message || m->requested_stop)
                    snprintf(m->message, sizeof(m->message), "Helper terminated by signal %d", WTERMSIG(status));
            }
            continue;
        }
        if (m->phase == STARTING && m->ready) {
            m->phase = MOUNTED;
        } else if (m->phase == STARTING && now >= m->deadline) {
            stop_process(m, "Timed out waiting for the helper to confirm a real mount", false);
        } else if (m->phase == STOPPING && m->deadline && now >= m->deadline) {
            strlcat(m->message, "; helper has not exited (manual check may be needed)", sizeof(m->message));
            m->deadline = 0;
        }
    }
}

void mounts_tick(void) {
    pthread_mutex_lock(&lock);
    tick_locked();
    pthread_mutex_unlock(&lock);
}

void mounts_json(FILE *f) {
    pthread_mutex_lock(&lock);
    tick_locked();
    fputs("{\"mounts\":[", f);
    bool comma = false;
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        const struct mount *m = &records[i];
        if (m->phase == UNUSED) continue;
        fprintf(f, "%s{\"id\":%u,\"port\":%u,\"status\":", comma ? "," : "", m->id, m->endpoint.port);
        json_string(f, phases[m->phase]);
        fputs(",\"host\":", f); json_string(f, m->endpoint.ip);
        fputs(",\"dir\":", f); json_string(f, m->dir);
        fputs(",\"path\":", f); json_string(f, m->path);
        fputs(",\"mountpoint\":", f); json_string(f, m->point);
        fputs(",\"message\":", f); json_string(f, m->message);
        fputs(",\"diagnostic\":", f); json_string(f, m->diagnostic);
        fputc('}', f);
        comma = true;
    }
    fputs("]}\n", f);
    pthread_mutex_unlock(&lock);
}

static int spawn_helper(struct mount *m) {
    int out[2] = {-1, -1}, err[2] = {-1, -1};
    int rc;
    if (pipe(out) != 0 || pipe(err) != 0 || nonblocking(out[0]) != 0 || nonblocking(err[0]) != 0) {
        rc = errno;
        goto done;
    }
    /* Ensure action source FDs cannot alias stdin/out/err, even if the client was
     * launched with a standard FD closed. CLOEXEC_DEFAULT prevents other handles leaking. */
    if (out[1] <= STDERR_FILENO || err[1] <= STDERR_FILENO) { rc = EBADF; goto done; }
    posix_spawn_file_actions_t actions;
    posix_spawnattr_t attr;
    rc = posix_spawn_file_actions_init(&actions);
    if (rc) goto done;
    rc = posix_spawnattr_init(&attr);
    if (!rc) {
        sigset_t empty, defaults;
        sigemptyset(&empty);
        sigemptyset(&defaults);
        sigaddset(&defaults, SIGINT);
        sigaddset(&defaults, SIGTERM);
        sigaddset(&defaults, SIGPIPE);
        char port[8];
        snprintf(port, sizeof(port), "%u", m->endpoint.port);
        char *args[] = {executable, "--host", m->endpoint.ip, "--port", port, "--dir", m->dir,
                        "--path", m->path, "--mountpoint", m->point, NULL};
        if (!(rc = posix_spawn_file_actions_addopen(&actions, STDIN_FILENO, "/dev/null", O_RDONLY, 0)) &&
            !(rc = posix_spawn_file_actions_adddup2(&actions, out[1], STDOUT_FILENO)) &&
            !(rc = posix_spawn_file_actions_adddup2(&actions, err[1], STDERR_FILENO)) &&
            !(rc = posix_spawnattr_setflags(&attr, POSIX_SPAWN_CLOEXEC_DEFAULT | POSIX_SPAWN_SETSIGMASK | POSIX_SPAWN_SETSIGDEF)) &&
            !(rc = posix_spawnattr_setsigmask(&attr, &empty)) && !(rc = posix_spawnattr_setsigdefault(&attr, &defaults))) {
            pid_t pid;
            rc = posix_spawn(&pid, executable, &actions, &attr, args, environ);
            if (!rc) {
                m->pid = pid;
                m->out = out[0]; out[0] = -1;
                m->err = err[0]; err[0] = -1;
            }
        }
        posix_spawnattr_destroy(&attr);
    }
    posix_spawn_file_actions_destroy(&actions);
done:
    for (size_t i = 0; i < 2; ++i) {
        if (out[i] >= 0) close(out[i]);
        if (err[i] >= 0) close(err[i]);
    }
    return rc;
}

int mount_start(const struct endpoint *ep, const char *dir, const char *path,
                const char *point, unsigned *id, const char **error) {
    char canonical[PATH_MAX];
    struct stat s, confirm;
    int status = 400, fd = -1;
    pthread_mutex_lock(&lock);
    tick_locked();
    if (stopping || !ep->port) { status = 503; *error = "Configure a remote API endpoint first"; goto done; }
    struct mount *slot = NULL;
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        struct mount *m = &records[i];
        if (m->pid > 0 && (nested(point, m->point) || nested(m->point, point))) {
            status = 409; *error = "Overlaps another managed mountpoint"; goto done;
        }
        if (!m->pid && m->detach_unconfirmed && mounted_at(m->point) == 0) m->detach_unconfirmed = false;
        if (!m->pid && !m->detach_unconfirmed && (!slot || m->id < slot->id)) slot = m;
    }
    if (!slot) { status = 503; *error = "Too many active mounts"; goto done; }
    fd = safe_point(point, &s, canonical);
    if (fd < 0) { *error = "Use an absolute, existing, empty, user-owned local directory with no symlinks or unsafe permissions"; goto done; }
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        struct mount *m = &records[i];
        if (m->pid > 0 && (nested(canonical, m->point) || nested(m->point, canonical) ||
            (s.st_dev == m->dev && s.st_ino == m->ino))) {
            status = 409; *error = "Overlaps another managed mountpoint"; goto done;
        }
    }
    if (lstat(canonical, &confirm) != 0 || confirm.st_dev != s.st_dev || confirm.st_ino != s.st_ino ||
        !S_ISDIR(confirm.st_mode) || mounted_at(canonical) != 0) {
        status = 409; *error = "Mountpoint changed during validation"; goto done;
    }
    *slot = (struct mount){ .id = ++serial, .phase = STARTING };
    slot->endpoint = *ep;
    slot->out = slot->err = -1;
    slot->dev = s.st_dev; slot->ino = s.st_ino;
    strlcpy(slot->dir, dir, sizeof(slot->dir));
    strlcpy(slot->path, path, sizeof(slot->path));
    strlcpy(slot->point, canonical, sizeof(slot->point));
    int rc = spawn_helper(slot);
    if (rc) {
        slot->phase = FAILED;
        snprintf(slot->message, sizeof(slot->message), "Could not start sibling okdisk-mount: %s", strerror(rc));
        status = 502; *error = "Could not start sibling okdisk-mount; see the Mounts tab";
    } else {
        status = 202;
        slot->deadline = now_ms() + START_MS;
    }
    *id = slot->id;
done:
    if (fd >= 0) close(fd);
    pthread_mutex_unlock(&lock);
    return status;
}

int mount_stop(unsigned id, const char **error) {
    pthread_mutex_lock(&lock);
    tick_locked();
    int status = 404;
    *error = "Mount record was not found";
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        struct mount *m = &records[i];
        if (m->id != id) continue;
        if (m->pid > 0) {
            stop_process(m, "Waiting for the helper to unmount", true);
            status = 202;
        } else if (m->phase == STOPPED) status = 200;
        else { status = 409; *error = "No live helper owns this mount"; }
        break;
    }
    pthread_mutex_unlock(&lock);
    return status;
}

int mounts_shutdown(void) {
    pthread_mutex_lock(&lock);
    tick_locked();
    for (size_t i = 0; i < MAX_MOUNTS; ++i)
        if (records[i].pid > 0) stop_process(&records[i], "Client shutting down; waiting for detach", true);
    uint64_t deadline = now_ms() + STOP_MS;
    bool remaining;
    do {
        tick_locked();
        remaining = false;
        for (size_t i = 0; i < MAX_MOUNTS; ++i) remaining |= records[i].pid > 0;
        if (!remaining || now_ms() >= deadline) break;
        struct timespec t = { .tv_nsec = 100000000 };
        nanosleep(&t, NULL);
    } while (true);
    int failed = 0;
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        struct mount *m = &records[i];
        if (m->pid > 0 || (m->phase == FAILED && mounted_at(m->point) != 0)) {
            failed = 1;
            fprintf(stderr, "okdisk-client: cannot confirm detach of %s (helper PID %d); check in macOS\n", m->point, m->pid);
        }
    }
    pthread_mutex_unlock(&lock);
    /* No SIGKILL or blanket unmount: a stuck worker may still be serving a real mount. */
    return failed;
}
