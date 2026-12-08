#include "client.h"
#include "fuse/volume.h"

#include <CommonCrypto/CommonDigest.h>
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <spawn.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#define MAX_MOUNTS 16
#define START_MS 35000
#define STOP_MS 12000

extern char **environ;
enum phase { UNUSED, STARTING, MOUNTED, STOPPING, STOPPED, FAILED };
static const char *const phases[] = { "", "starting", "mounted", "stopping", "stopped", "failed" };
struct mount {
    unsigned id;
    pid_t pid;
    enum phase phase;
    uint64_t deadline;
    bool requested_stop, ready, orphan, attached;
    uint8_t requested_generation;
    int out, err, lease;
    size_t ready_read, diagnostic_len;
    struct volume_lease v;
    char key[VOLUME_KEY_LEN + 1], point[PATH_MAX];
    char message[192], diagnostic[2048];
};
static pthread_mutex_t lock = PTHREAD_MUTEX_INITIALIZER;
static struct mount records[MAX_MOUNTS];
static unsigned serial;
static char executable[PATH_MAX], root[PATH_MAX];
static int root_fd = -1;

static void hex_digest(char out[VOLUME_KEY_LEN + 1], const char *text) {
    static const char digits[] = "0123456789abcdef";
    unsigned char digest[CC_SHA256_DIGEST_LENGTH];
    CC_SHA256(text, (CC_LONG)strlen(text), digest);
    for (size_t i = 0; i < sizeof(digest); ++i) {
        out[i * 2] = digits[digest[i] >> 4];
        out[i * 2 + 1] = digits[digest[i] & 15];
    }
    out[VOLUME_KEY_LEN] = 0;
}

static void selection_key(char key[VOLUME_KEY_LEN + 1], const struct volume_lease *v) {
    char input[PATH_MAX + sizeof(v->host) + sizeof(v->dir) + sizeof(v->path) + 32];
    snprintf(input, sizeof(input), "%s\n%s\n%u\n%s\n%s", executable, v->host, v->port, v->dir, v->path);
    hex_digest(key, input);
}

static void volume_name(char name[VOLUME_NAME_MAX], const char *hint, const char *path, const char *key) {
    const char *leaf = strrchr(path, '/');
    const unsigned char *p = (const unsigned char *)(*hint ? hint : leaf ? leaf + 1 : path);
    char label[41];
    size_t n = 0;
    bool gap = false;
    for (; *p && n < sizeof(label) - 1; ++p) {
        unsigned char c = *p;
        if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
            if (gap && n && n < sizeof(label) - 2) label[n++] = ' ';
            label[n++] = (char)c;
            gap = false;
        } else gap = true;
    }
    label[n] = 0;
    snprintf(name, VOLUME_NAME_MAX, "OKDisk - %s - %.16s", n ? label : "Remote folder", key);
}

static bool point_path(struct mount *m) {
    return snprintf(m->point, sizeof(m->point), "%s/%s/%s", root, m->key, m->v.name) < (int)sizeof(m->point);
}

static bool private_fd(int fd, bool dir) {
    struct stat st;
    struct statfs fs;
    return !fstat(fd, &st) && (dir ? S_ISDIR(st.st_mode) : S_ISREG(st.st_mode) && st.st_nlink == 1) &&
           st.st_uid == geteuid() && !(st.st_mode & 077) && !fstatfs(fd, &fs) && (fs.f_flags & MNT_LOCAL);
}

static int open_slot(const char *key) {
    int fd = openat(root_fd, key, O_RDONLY | O_NOFOLLOW | O_DIRECTORY | O_CLOEXEC);
    if (fd >= 0 && !private_fd(fd, true)) { close(fd); errno = EACCES; return -1; }
    return fd;
}

static bool load_lease(struct mount *m) {
    struct volume_lease v;
    char key[VOLUME_KEY_LEN + 1], check[REMOTE_MAX + 1];
    struct in6_addr addr;
    if (pread(m->lease, &v, sizeof(v), 0) != sizeof(v) || memcmp(v.magic, VOLUME_LEASE, sizeof(v.magic)) ||
        !memchr(v.host, 0, sizeof(v.host)) || !memchr(v.path, 0, sizeof(v.path)) ||
        !volume_hex(v.dir, DIR_LEN) || !volume_name_valid(v.name) || !v.ino || !v.port || v.port > 65535 ||
        !volume_hex(v.token, VOLUME_TOKEN_LEN) || (*m->v.token && strcmp(v.token, m->v.token)) ||
        (*v.identity.source && (!memchr(v.identity.source, 0, sizeof(v.identity.source)) ||
                                !volume_source_valid(v.identity.source)))) return false;
    strlcpy(check, v.path, sizeof(check));
    if ((inet_pton(AF_INET, v.host, &addr) != 1 && inet_pton(AF_INET6, v.host, &addr) != 1) || !remote_path(check, true) || strcmp(check, v.path)) return false;
    selection_key(key, &v);
    if (strcmp(m->key, key)) return false;
    m->v = v;
    return point_path(m);
}

/* Remove only the exact locally created directory and its regular lease. If
 * ownership cannot be established, leave both alone; never recurse. */
static bool cleanup(struct mount *m) {
    if (m->lease < 0 || volume_at(m->point, &m->v.identity, NULL) != VOLUME_ABSENT ||
        flock(m->lease, LOCK_EX | LOCK_NB)) return false;
    int fd = open_slot(m->key);
    if (fd < 0) return false;
    struct stat st, lease_stat, open_stat;
    bool ok = !fstat(m->lease, &open_stat) &&
              !fstatat(fd, "lease", &lease_stat, AT_SYMLINK_NOFOLLOW) &&
              open_stat.st_dev == lease_stat.st_dev && open_stat.st_ino == lease_stat.st_ino;
    if (ok && !fstatat(fd, m->v.name, &st, AT_SYMLINK_NOFOLLOW)) {
        ok = S_ISDIR(st.st_mode) && st.st_uid == geteuid() && (uint64_t)st.st_dev == m->v.dev &&
             st.st_ino == m->v.ino && !unlinkat(fd, m->v.name, AT_REMOVEDIR);
    } else if (ok) ok = errno == ENOENT;
    if (ok) ok = !unlinkat(fd, "lease", 0);
    close(fd);
    if (ok) {
        (void)unlinkat(root_fd, m->key, AT_REMOVEDIR);
        close(m->lease);
        m->lease = -1;
    }
    return ok;
}

static void recover(void) {
    int fd = dup(root_fd);
    if (fd < 0) return;
    DIR *dir = fdopendir(fd);
    if (!dir) { close(fd); return; }
    struct dirent *entry;
    size_t i = 0;
    while ((entry = readdir(dir))) {
        if (strnlen(entry->d_name, VOLUME_KEY_LEN + 1) != VOLUME_KEY_LEN || !volume_hex(entry->d_name, VOLUME_KEY_LEN)) continue;
        int slot = open_slot(entry->d_name);
        if (slot < 0) continue;
        struct mount m = {.lease = openat(slot, "lease", O_RDWR | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC), .out = -1, .err = -1};
        close(slot);
        strlcpy(m.key, entry->d_name, sizeof(m.key));
        if (m.lease < 0) continue;
        if (!private_fd(m.lease, false) || !load_lease(&m)) { close(m.lease); continue; }
        bool live = flock(m.lease, LOCK_EX | LOCK_NB) != 0;
        if (live && errno != EWOULDBLOCK) { close(m.lease); continue; }
        struct statfs fs;
        enum volume_match match = volume_at(m.point, &m.v.identity, &fs);
        /* No adoption, signal, or unmount of a mount without a live FUSE lease. */
        if (!live && match == VOLUME_ABSENT && (m.v.status == VOLUME_CLEAN || m.v.status == VOLUME_RUNTIME ||
                                               m.v.status == VOLUME_STARTING) && cleanup(&m)) continue;
        m.id = ++serial;
        m.orphan = live;
        bool ready = m.v.status == VOLUME_READY || m.v.status == VOLUME_BUSY ||
                     m.v.status == VOLUME_EJECT_DENIED || m.v.status == VOLUME_DIRTY;
        m.attached = live && ready && match == VOLUME_OURS && volume_flags_ok(fs.f_flags);
        m.phase = m.attached ? MOUNTED : FAILED;
        strlcpy(m.message, m.v.status == VOLUME_DIRTY ? "Writes are not confirmed. Restore the server connection and retry eject." :
                m.phase == MOUNTED ? "Volume worker survived restart; eject here or in Finder" :
                "Could not confirm an attachment from the previous client; check Finder before retrying", sizeof(m.message));
        if (i < MAX_MOUNTS) records[i++] = m;
        else close(m.lease);
    }
    closedir(dir);
}

void mounts_init(const char *worker) {
    strlcpy(executable, worker, sizeof(executable));
    char temp[PATH_MAX], canonical[PATH_MAX], digest[VOLUME_KEY_LEN + 1];
    size_t n = confstr(_CS_DARWIN_USER_TEMP_DIR, temp, sizeof(temp));
    if (!n || n > sizeof(temp) || !realpath(temp, canonical)) return;
    hex_digest(digest, executable);
    /* Deliberately ignore older releases' lease roots, helpers and mounts. */
    if (snprintf(root, sizeof(root), "%s/" VOLUME_NAMESPACE "%s", canonical, digest) >= (int)sizeof(root) ||
        (mkdir(root, 0700) && errno != EEXIST)) return;
    int fd = open(root, O_RDONLY | O_NOFOLLOW | O_DIRECTORY | O_CLOEXEC);
    if (fd < 0) return;
    /* Only one client for this installation manages the native volume namespace.
     * This is distinct from the settings directory lock. */
    if (!private_fd(fd, true) || flock(fd, LOCK_EX | LOCK_NB)) { close(fd); return; }
    root_fd = fd;
    recover();
}

static bool request_stop(struct mount *m, const char *why, bool requested) {
    if (m->phase == STOPPING) return true;
    if (!m->pid && !m->orphan) return false;
    /* Only the live lease can receive an eject request. Do not send process
     * signals or try to eject mounts from this process. */
    uint8_t counter;
    if (pread(m->lease, &counter, 1, offsetof(struct volume_lease, request)) != 1) return false;
    counter++;
    if (pwrite(m->lease, &counter, 1, offsetof(struct volume_lease, request)) != 1) {
        strlcpy(m->message, "Could not request eject; try Finder", sizeof(m->message));
        return false;
    }
    m->requested_generation = counter;
    m->requested_stop = requested;
    strlcpy(m->message, why, sizeof(m->message));
    m->phase = STOPPING;
    m->deadline = now_ms() + STOP_MS;
    return true;
}

static void drain(struct mount *m, int *src, bool stdout_pipe) {
    char ready[VOLUME_READY_SIZE + 1];
    if (stdout_pipe) volume_ready_line(ready, m->v.token);
    char buf[512];
    for (int i = 0; *src >= 0 && i < 8; ++i) {
        ssize_t n = read(*src, buf, sizeof(buf));
        if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR)) return;
        if (n <= 0) { close(*src); *src = -1; return; }
        if (stdout_pipe) {
            if ((size_t)n > sizeof(ready) - 1 - m->ready_read || memcmp(ready + m->ready_read, buf, (size_t)n)) {
                request_stop(m, "Unexpected native helper response", false);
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
            m->diagnostic[m->diagnostic_len] = 0;
        }
    }
}

static void tick_locked(void) {
    uint64_t now = now_ms();
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        struct mount *m = &records[i];
        if (!m->id || m->lease < 0) continue;
        struct statfs fs;
        if (m->pid > 0) {
            drain(m, &m->out, true);
            drain(m, &m->err, false);
        }
        /* Do not read a filesystem path after attach. Only lease + mount table. */
        bool known = load_lease(m);
        enum volume_match match = known ? volume_at(m->point, &m->v.identity, &fs) : VOLUME_UNKNOWN;
        if (m->pid > 0) {
            pid_t result = waitpid(m->pid, NULL, WNOHANG);
            if (result > 0 || (result < 0 && errno == ECHILD)) {
                m->pid = 0;
                drain(m, &m->err, false);
                if (m->out >= 0) { close(m->out); m->out = -1; }
                if (m->err >= 0) { close(m->err); m->err = -1; }
                /* Read the final lease report after waitpid, not before it. */
                known = load_lease(m);
                match = known ? volume_at(m->point, &m->v.identity, &fs) : VOLUME_UNKNOWN;
            }
        }
        if (m->orphan && !flock(m->lease, LOCK_EX | LOCK_NB)) {
            m->orphan = false;
            known = load_lease(m);
            match = known ? volume_at(m->point, &m->v.identity, &fs) : VOLUME_UNKNOWN;
        }
        if (!m->pid && !m->orphan) {
            bool detached = m->v.status != VOLUME_DIRTY && match == VOLUME_ABSENT && cleanup(m);
            if (detached && m->v.status == VOLUME_CLEAN && (m->requested_stop || m->attached || m->phase == STOPPING)) {
                if (m->requested_stop || m->phase != STOPPING) {
                    m->phase = STOPPED;
                    strlcpy(m->message, m->requested_stop ? "Volume ejected" : "Volume ejected outside OKDisk", sizeof(m->message));
                } else m->phase = FAILED; /* an invalid/timed-out startup never becomes success */
            } else {
                m->phase = FAILED;
                if (m->v.status == VOLUME_RUNTIME)
                    strlcpy(m->message, "Install compatible macFUSE from macfuse.github.io and enable its FSKit extension, then retry.", sizeof(m->message));
                else if (m->v.status == VOLUME_DIRTY)
                    strlcpy(m->message, "The worker ended with unconfirmed writes. Check the server before retrying.", sizeof(m->message));
                else if (!detached)
                    strlcpy(m->message, "Volume could not be confirmed detached; check Finder before retrying", sizeof(m->message));
                else if (!*m->message || m->requested_stop)
                    strlcpy(m->message, "Filesystem helper failed; see diagnostics for next steps", sizeof(m->message));
            }
        } else if (m->phase == STARTING) {
            if (m->ready && known && m->v.status == VOLUME_READY && match == VOLUME_OURS && volume_flags_ok(fs.f_flags)) {
                m->phase = MOUNTED;
                m->attached = true;
            }
            else if (m->out < 0 || now >= m->deadline)
                request_stop(m, "Helper did not confirm a writable, browsable FSKit volume", false);
        } else if ((m->phase == MOUNTED || m->phase == STOPPING || m->phase == FAILED) && known &&
                   (m->phase != STOPPING || m->v.acknowledged == m->requested_generation) &&
                   (m->v.status == VOLUME_BUSY || m->v.status == VOLUME_EJECT_DENIED || m->v.status == VOLUME_DIRTY)) {
            m->phase = m->attached && match == VOLUME_OURS && volume_flags_ok(fs.f_flags) ? MOUNTED : FAILED;
            const char *message = m->v.status == VOLUME_BUSY ? "Volume is busy. Close open files and retry eject." :
                m->v.status == VOLUME_DIRTY ? "Writes are not confirmed. Restore the server connection and retry eject." :
                "macOS did not eject the volume. Check Finder; OKDisk will not force eject.";
            strlcpy(m->message, message, sizeof(m->message));
        } else if (m->phase == FAILED && m->attached && m->v.status == VOLUME_READY && match == VOLUME_OURS && volume_flags_ok(fs.f_flags)) {
            m->phase = MOUNTED;
            *m->message = 0;
        } else if (m->phase == MOUNTED && (match != VOLUME_OURS || !volume_flags_ok(fs.f_flags))) {
            m->phase = FAILED;
            strlcpy(m->message, "The filesystem is no longer confirmed attached; waiting for the helper", sizeof(m->message));
        } else if (m->phase == STOPPING && m->deadline && now >= m->deadline) {
            strlcpy(m->message, "Still waiting for macOS to eject; the volume worker will not be killed", sizeof(m->message));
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
        fprintf(f, "%s{\"id\":%u,\"port\":%u,\"status\":", comma ? "," : "", m->id, m->v.port);
        json_string(f, phases[m->phase]);
        fputs(",\"host\":", f); json_string(f, m->v.host);
        fputs(",\"dir\":", f); json_string(f, m->v.dir);
        fputs(",\"path\":", f); json_string(f, m->v.path);
        fputs(",\"mountpoint\":", f); json_string(f, m->point);
        fputs(",\"volume_name\":", f); json_string(f, m->v.name);
        fputs(",\"message\":", f); json_string(f, m->message);
        fputs(",\"diagnostic\":", f);
        char diagnostic[sizeof(m->diagnostic)];
        strlcpy(diagnostic, m->diagnostic, sizeof(diagnostic));
        if (*m->v.token) {
            char *secret = diagnostic;
            while ((secret = strstr(secret, m->v.token))) { memset(secret, '*', VOLUME_TOKEN_LEN); secret += VOLUME_TOKEN_LEN; }
        }
        json_string(f, m->phase == STARTING ? "" : diagnostic);
        fprintf(f, ",\"can_eject\":%s", (m->pid > 0 || m->orphan) && m->phase != STOPPING ? "true" : "false");
        fputc('}', f);
        comma = true;
    }
    fputs("]}\n", f);
    pthread_mutex_unlock(&lock);
}

static int spawn_helper(struct mount *m) {
    int out[2] = {-1, -1}, err[2] = {-1, -1};
    int rc;
    if (pipe(out) || pipe(err) || nonblocking(out[0]) || nonblocking(err[0])) { rc = errno; goto done; }
    if (out[1] <= STDERR_FILENO || err[1] <= STDERR_FILENO || m->lease <= STDERR_FILENO) { rc = EBADF; goto done; }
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
        char port[8], parent[24];
        snprintf(port, sizeof(port), "%u", m->v.port);
        snprintf(parent, sizeof(parent), "%d", getpid());
        char *args[] = {executable, "--host", m->v.host, "--port", port, "--dir", m->v.dir,
                        "--path", m->v.path, "--mountpoint", m->point, "--managed-by", parent, NULL};
        if (!(rc = posix_spawn_file_actions_adddup2(&actions, m->lease, STDIN_FILENO)) &&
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

static bool create_lease(struct mount *m) {
    if (!point_path(m) || mkdirat(root_fd, m->key, 0700)) return false;
    int dir = open_slot(m->key);
    if (dir < 0) return false;
    bool made = !mkdirat(dir, m->v.name, 0700);
    struct stat st;
    if (!made || fstatat(dir, m->v.name, &st, AT_SYMLINK_NOFOLLOW) || !S_ISDIR(st.st_mode) || st.st_uid != geteuid()) goto bad;
    m->v.dev = (uint64_t)st.st_dev;
    m->v.ino = st.st_ino;
    m->lease = openat(dir, "lease", O_RDWR | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0600);
    if (m->lease < 0 || flock(m->lease, LOCK_EX | LOCK_NB) ||
        pwrite(m->lease, &m->v, sizeof(m->v), 0) != sizeof(m->v) || fsync(m->lease)) goto bad;
    close(dir);
    return true;
bad:
    if (m->lease >= 0) { close(m->lease); m->lease = -1; (void)unlinkat(dir, "lease", 0); }
    if (made) (void)unlinkat(dir, m->v.name, AT_REMOVEDIR);
    close(dir);
    (void)unlinkat(root_fd, m->key, AT_REMOVEDIR);
    return false;
}

int mount_start(const struct endpoint *ep, const char *dir, const char *path,
                const char *name, unsigned *id, const char **error) {
    struct mount next = {.lease = -1, .out = -1, .err = -1, .phase = STARTING};
    strlcpy(next.v.magic, VOLUME_LEASE, sizeof(next.v.magic));
    strlcpy(next.v.host, ep->ip, sizeof(next.v.host));
    strlcpy(next.v.dir, dir, sizeof(next.v.dir));
    strlcpy(next.v.path, path, sizeof(next.v.path));
    next.v.port = ep->port;
    volume_token(next.v.token);
    selection_key(next.key, &next.v);
    volume_name(next.v.name, name, path, next.key);
    int status = 503;
    pthread_mutex_lock(&lock);
    tick_locked();
    if (stopping || !ep->port) { *error = "Configure a remote API endpoint first"; goto done; }
    if (root_fd < 0) { *error = "Cannot manage the private volume directory. Check for another OKDisk client from this installation."; goto done; }
    struct mount *slot = NULL;
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        struct mount *m = &records[i];
        if (m->id && m->lease >= 0 && !strcmp(m->key, next.key)) {
            status = 409; *error = "This remote folder already has a volume or is waiting to be ejected"; goto done;
        }
        if ((!m->id || m->lease < 0) && (!slot || m->id < slot->id)) slot = m;
    }
    if (!slot) { *error = "Too many active volumes"; goto done; }
    if (!create_lease(&next)) { *error = "Could not reserve a private volume for this folder; check for a previous attachment in Finder"; goto done; }
    next.id = ++serial;
    int dir_fd = open_slot(next.key);
    int lease = dir_fd < 0 ? -1 : openat(dir_fd, "lease", O_RDWR | O_NONBLOCK | O_NOFOLLOW | O_CLOEXEC);
    int rc = lease < 0 ? errno : 0;
    if (dir_fd >= 0) close(dir_fd);
    struct stat held, reopened;
    if (!rc && (fstat(next.lease, &held) || fstat(lease, &reopened) || held.st_dev != reopened.st_dev || held.st_ino != reopened.st_ino))
        rc = EACCES;
    if (!rc) rc = spawn_helper(&next);
    *id = next.id;
    if (rc) {
        if (lease >= 0) close(lease);
        next.phase = FAILED;
        snprintf(next.message, sizeof(next.message), "Could not start sibling okdisk-mount: %s", strerror(rc));
        (void)cleanup(&next);
        status = 502; *error = "Could not start sibling okdisk-mount; see the Mounts tab";
    } else {
        /* Only the helper owns the lock after spawn. No stored or inferred PID
         * is used to stop a worker. */
        close(next.lease);
        next.lease = lease;
        status = 202;
        next.deadline = now_ms() + START_MS;
    }
    *slot = next;
done:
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
        if (m->pid > 0 || m->orphan) {
            if (request_stop(m, "Waiting for macOS to eject the volume", true)) status = 202;
            else { status = 409; *error = "Could not request a safe eject from the volume worker"; }
        } else if (m->phase == STOPPED) {
            m->phase = STOPPED;
            strlcpy(m->message, "Volume ejected", sizeof(m->message));
            status = 200;
        } else { status = 409; *error = "No live helper owns this volume; if it is still attached, try ejecting in Finder"; }
        break;
    }
    pthread_mutex_unlock(&lock);
    return status;
}

int mounts_shutdown(void) {
    pthread_mutex_lock(&lock);
    tick_locked();
    for (size_t i = 0; i < MAX_MOUNTS; ++i)
        if (records[i].pid > 0) request_stop(&records[i], "Client shutting down; waiting for eject", true);
    uint64_t deadline = now_ms() + STOP_MS;
    for (;;) {
        tick_locked();
        bool waiting = false;
        for (size_t i = 0; i < MAX_MOUNTS; ++i)
            waiting |= records[i].pid > 0 && records[i].phase == STOPPING;
        if (!waiting || now_ms() >= deadline) break;
        struct timespec t = {.tv_nsec = 100000000};
        nanosleep(&t, NULL);
    }
    int failed = 0;
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        struct mount *m = &records[i];
        if (m->id && (m->pid > 0 || (m->lease >= 0 && (m->orphan || m->v.status == VOLUME_DIRTY ||
                        volume_at(m->point, &m->v.identity, NULL) != VOLUME_ABSENT)))) {
            failed = 1;
            fprintf(stderr, "okdisk-client: %s is not confirmed ejected. A live worker is left running; check Finder.\n", m->v.name);
        }
    }
    pthread_mutex_unlock(&lock);
    return failed;
}
