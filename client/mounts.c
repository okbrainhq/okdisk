#include "client.h"
#include "volume.h"
#include "session.h"

#include <CommonCrypto/CommonDigest.h>
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <spawn.h>
#include <stdlib.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <unistd.h>
#include <uuid/uuid.h>

#define MAX_MOUNTS 16
#define START_MS 35000
#define STOP_MS 12000
#define KEY_LEN 64
#define NAME_SIZE 72
#define NAMESPACE "okdisk-native-fskit-v1-"
#define MAGIC "okdisk-native-mount-v1"


enum phase { UNUSED, STARTING, MOUNTED, STOPPING, STOPPED, FAILED };
enum match { UNKNOWN, ABSENT, OURS, OTHER };
static const char *const phases[] = { "", "starting", "mounted", "stopping", "stopped", "failed" };
struct session {
    char magic[sizeof(MAGIC)], nonce[37], name[NAME_SIZE];
    char host[INET6_ADDRSTRLEN], dir[DIR_LEN + 1], path[REMOTE_MAX + 1];
    unsigned port;
    dev_t dev, source_dev;
    ino_t ino, source_ino;
    struct volume_identity identity;
};
struct mount {
    unsigned id;
    pid_t pid;
    enum phase phase;
    uint64_t deadline;
    int lease, stderr_fd;
    bool inherited, eject_running, timed_out, probing, reprobe, eject_accepted;
    char key[KEY_LEN + 1], point[PATH_MAX], resource[PATH_MAX];
    char message[256], diagnostic[1024];
    struct session session;
};
static pthread_mutex_t lock = PTHREAD_MUTEX_INITIALIZER;
static struct mount records[MAX_MOUNTS];
static unsigned serial;
static char executable[PATH_MAX], root[PATH_MAX];
static int root_fd = -1;

static void digest(char out[KEY_LEN + 1], const char *text) {
    static const char hex[] = "0123456789abcdef";
    unsigned char hash[CC_SHA256_DIGEST_LENGTH];
    CC_SHA256(text, (CC_LONG)strlen(text), hash);
    for (size_t i = 0; i < sizeof(hash); ++i) { out[2*i] = hex[hash[i] >> 4]; out[2*i+1] = hex[hash[i] & 15]; }
    out[KEY_LEN] = 0;
}

static void selection_key(char key[KEY_LEN + 1], const struct session *s) {
    char input[sizeof(s->host) + sizeof(s->dir) + sizeof(s->path) + 32];
    snprintf(input, sizeof(input), "%s\n%u\n%s\n%s", s->host, s->port, s->dir, s->path);
    digest(key, input);
}

static void volume_name(struct mount *m, const char *hint) {
    const char *leaf = strrchr(m->session.path, '/');
    const unsigned char *p = (const unsigned char *)(*hint ? hint : leaf ? leaf + 1 : m->session.path);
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
    snprintf(m->session.name, sizeof(m->session.name), "OKDisk - %s - %.16s", n ? label : "Remote folder", m->key);
}

static bool paths(struct mount *m) {
    return snprintf(m->point, sizeof(m->point), "%s/%s/%s", root, m->key, m->session.name) < (int)sizeof(m->point) &&
        snprintf(m->resource, sizeof(m->resource), "%s/%s/%s" OKDISK_FSKIT_SUFFIX, root, m->key, m->session.nonce) < (int)sizeof(m->resource) &&
        strlen(m->resource) + strlen("file:///") + 1 < MAXPATHLEN;
}

static bool private_fd(int fd, bool dir) {
    struct stat st;
    struct statfs fs;
    return !fstat(fd, &st) && (dir ? S_ISDIR(st.st_mode) : S_ISREG(st.st_mode) && st.st_nlink == 1) &&
        st.st_uid == geteuid() && !(st.st_mode & 077) && !fstatfs(fd, &fs) && (fs.f_flags & MNT_LOCAL);
}

static int private_dir(int parent, const char *name) {
    int fd = openat(parent, name, O_RDONLY | O_NOFOLLOW | O_DIRECTORY | O_CLOEXEC);
    if (fd >= 0 && !private_fd(fd, true)) { close(fd); errno = EACCES; return -1; }
    return fd;
}

static bool same_inode(int dir, const char *name, dev_t dev, ino_t ino, bool isdir) {
    struct stat st;
    return !fstatat(dir, name, &st, AT_SYMLINK_NOFOLLOW) && st.st_dev == dev && st.st_ino == ino &&
        st.st_uid == geteuid() && !(st.st_mode & 077) && (isdir ? S_ISDIR(st.st_mode) : S_ISREG(st.st_mode));
}

static enum match mounted_at(const struct mount *m, struct statfs *found) {
    int n = getfsstat(NULL, 0, MNT_NOWAIT);
    if (n <= 0 || n > 8192) return UNKNOWN;
    int cap = n + 16;
    struct statfs *table = calloc((size_t)cap, sizeof(*table));
    if (!table) return UNKNOWN;
    n = getfsstat(table, (int)((size_t)cap * sizeof(*table)), MNT_NOWAIT);
    enum match result = n <= 0 || n >= cap ? UNKNOWN : ABSENT;
    for (int i = 0; i < n && n < cap; ++i) {
        const struct statfs *fs = &table[i];
        if (strcmp(fs->f_mntonname, m->point)) continue;
        if (result != ABSENT || !volume_identity_matches(fs, m->point, m->resource, &m->session.identity)) { result = OTHER; break; }
        result = OURS;
        if (found) *found = *fs;
    }
    free(table);
    return result;
}

/* Not recursive. An unexpected file, replacement inode or unknown mount is left alone. */
static bool cleanup(struct mount *m) {
    const struct session *s = &m->session;
    if (m->lease < 0 || mounted_at(m, NULL) != ABSENT || flock(m->lease, LOCK_EX | LOCK_NB)) return false;
    int dir = private_dir(root_fd, m->key);
    if (dir < 0) return false;
    struct stat lease;
    const char *source = strrchr(m->resource, '/') + 1;
    bool ok = !fstat(m->lease, &lease) && same_inode(dir, "lease", lease.st_dev, lease.st_ino, false) &&
        same_inode(dir, s->name, s->dev, s->ino, true) && same_inode(dir, source, s->source_dev, s->source_ino, false);
    int fd = ok ? openat(dir, source, O_RDONLY | O_CLOEXEC | O_NONBLOCK | O_NOFOLLOW) : -1;
    ok = fd >= 0 && private_fd(fd, false) && !flock(fd, LOCK_EX | LOCK_NB);
    if (ok) ok = !unlinkat(dir, s->name, AT_REMOVEDIR) && !unlinkat(dir, source, 0) && !unlinkat(dir, "lease", 0);
    if (fd >= 0) close(fd);
    close(dir);
    if (ok) { (void)unlinkat(root_fd, m->key, AT_REMOVEDIR); close(m->lease); m->lease = -1; }
    return ok;
}

static bool read_session(struct mount *m) {
    struct session *s = &m->session;
    uuid_t uuid;
    struct in6_addr addr;
    char key[KEY_LEN + 1], path[sizeof(s->path)];
    if (pread(m->lease, s, sizeof(*s), 0) != (ssize_t)sizeof(*s) || memcmp(s->magic, MAGIC, sizeof(s->magic)) ||
        !memchr(s->host, 0, sizeof(s->host)) || !memchr(s->dir, 0, sizeof(s->dir)) || !dir_id(s->dir) ||
        !memchr(s->path, 0, sizeof(s->path)) || !memchr(s->name, 0, sizeof(s->name)) ||
        strncmp(s->name, "OKDisk - ", 9) || strspn(s->name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 -") != strlen(s->name) ||
        s->nonce[36] || uuid_parse(s->nonce, uuid) || !s->port || s->port > 65535 ||
        !memchr(s->identity.type, 0, sizeof(s->identity.type)) || !*s->identity.type || !s->ino || !s->source_ino ||
        (inet_pton(AF_INET, s->host, &addr) != 1 && inet_pton(AF_INET6, s->host, &addr) != 1)) return false;
    strlcpy(path, s->path, sizeof(path));
    if (!remote_path(path, true) || strcmp(path, s->path)) return false;
    selection_key(key, s);
    return !strcmp(key, m->key) && paths(m);
}

static void recover(void) {
    int fd = dup(root_fd);
    if (fd < 0) return;
    DIR *dir = fdopendir(fd);
    if (!dir) { close(fd); return; }
    size_t i = 0;
    struct dirent *entry;
    while (i < MAX_MOUNTS && (entry = readdir(dir))) {
        if (strlen(entry->d_name) != KEY_LEN || strspn(entry->d_name, "0123456789abcdef") != KEY_LEN) continue;
        int slot = private_dir(root_fd, entry->d_name);
        if (slot < 0) continue;
        struct mount m = {.lease = openat(slot, "lease", O_RDWR | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC), .stderr_fd = -1};
        close(slot);
        if (m.lease < 0) continue;
        strlcpy(m.key, entry->d_name, sizeof(m.key));
        if (!private_fd(m.lease, false) || !read_session(&m)) { close(m.lease); continue; }
        if (flock(m.lease, LOCK_EX | LOCK_NB)) {
            if (errno != EWOULDBLOCK) { close(m.lease); continue; }
            m.inherited = true;
        }
        struct statfs fs;
        enum match match = mounted_at(&m, &fs);
        if (!m.inherited && match == ABSENT && cleanup(&m)) continue;
        m.id = ++serial;
        m.reprobe = !m.inherited && m.session.identity.pinned && match == OURS && volume_flags_ok(fs.f_flags);
        m.phase = FAILED;
        strlcpy(m.message, "Previous attachment could not be confirmed. Check Finder; OKDisk will not eject an unidentified volume.", sizeof(m.message));
        records[i++] = m;
    }
    closedir(dir);
}

void mounts_init(const char *client) {
    strlcpy(executable, client, sizeof(executable));
    char temp[PATH_MAX], canonical[PATH_MAX], hash[KEY_LEN + 1];
    size_t n = confstr(_CS_DARWIN_USER_TEMP_DIR, temp, sizeof(temp));
    if (!n || n > sizeof(temp) || !realpath(temp, canonical)) return;
    digest(hash, executable);
    if (snprintf(root, sizeof(root), "%s/" NAMESPACE "%s", canonical, hash) >= (int)sizeof(root) ||
        (mkdir(root, 0700) && errno != EEXIST)) return;
    int fd = private_dir(AT_FDCWD, root);
    if (fd < 0) return;
    if (flock(fd, LOCK_EX | LOCK_NB)) { close(fd); return; }
    root_fd = fd;
    recover();
}

static void status(struct mount *m, enum phase phase, const char *message) {
    m->phase = phase;
    strlcpy(m->message, message, sizeof(m->message));
}

static void drain(struct mount *m) {
    const size_t cap = sizeof(m->diagnostic) - 1;
    char data[256];
    for (int i = 0; m->stderr_fd >= 0 && i < 8; ++i) {
        ssize_t n = read(m->stderr_fd, data, sizeof(data));
        if (n < 0 && (errno == EINTR || errno == EAGAIN)) return;
        if (n <= 0) { close(m->stderr_fd); m->stderr_fd = -1; return; }
        size_t len = strlen(m->diagnostic);
        if (len + (size_t)n > cap) { size_t drop = len + (size_t)n - cap; len -= drop; memmove(m->diagnostic, m->diagnostic + drop, len); }
        for (ssize_t j = 0; j < n; ++j) m->diagnostic[len++] = data[j] >= 32 && data[j] < 127 ? data[j] : ' ';
        m->diagnostic[len] = 0;
    }
}

static bool pin(struct mount *m, const struct statfs *fs) {
    struct volume_identity *identity = &m->session.identity;
    identity->fsid = fs->f_fsid;
    identity->pinned = true;
    if (pwrite(m->lease, identity, sizeof(*identity), offsetof(struct session, identity)) != (ssize_t)sizeof(*identity) || fsync(m->lease)) {
        identity->pinned = false;
        return false;
    }
    return true;
}

/* Root I/O is separate from mount(8) success and must never block the controller. */
static void *probe_volume(void *arg) {
    struct mount *m = arg;
    bool ready = false;
    int fd = open(m->point, O_RDONLY | O_DIRECTORY | O_NOFOLLOW_ANY | O_CLOEXEC);
    if (fd >= 0) {
        struct statfs fs;
        if (!fstatfs(fd, &fs) && volume_identity_matches(&fs, m->point, m->resource, &m->session.identity)) {
            DIR *dir = fdopendir(fd);
            if (dir) {
                fd = -1;
                errno = 0;
                struct dirent *entry;
                do { entry = readdir(dir); } while (entry && (!strcmp(entry->d_name, ".") || !strcmp(entry->d_name, "..")));
                ready = entry != NULL || errno == 0;
                closedir(dir);
            }
        }
        if (fd >= 0) close(fd);
    }
    pthread_mutex_lock(&lock);
    struct statfs fs;
    if (ready && !m->timed_out && mounted_at(m, &fs) == OURS && volume_flags_ok(fs.f_flags))
        status(m, MOUNTED, "Volume mounted");
    else
        status(m, FAILED, "Filesystem attachment or root access could not be verified. Check Finder before retrying.");
    m->probing = false;
    pthread_mutex_unlock(&lock);
    return NULL;
}

static bool start_probe(struct mount *m) {
    pthread_t thread;
    m->probing = true;
    if (pthread_create(&thread, NULL, probe_volume, m)) { m->probing = false; return false; }
    (void)pthread_detach(thread);
    return true;
}

static void tick_locked(void) {
    uint64_t now = now_ms();
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        struct mount *m = &records[i];
        if (m->lease < 0 || !m->id || m->eject_running) continue;
        if (m->probing) {
            if (now >= m->deadline && !m->timed_out) {
                m->timed_out = true;
                status(m, FAILED, "macOS did not complete the volume readiness check; check Finder.");
            }
            continue;
        }
        struct statfs fs;
        if (m->pid > 0) {
            drain(m);
            int wait_status = 0;
            pid_t waited = waitpid(m->pid, &wait_status, WNOHANG);
            if (!waited || (waited < 0 && errno == EINTR)) {
                if (now >= m->deadline && !m->timed_out) {
                    m->timed_out = true;
                    status(m, FAILED, "macOS has not completed the mount. OKDisk is still tracking this request; check Finder.");
                }
                continue;
            }
            m->pid = 0;
            drain(m);
            if (m->stderr_fd >= 0) { close(m->stderr_fd); m->stderr_fd = -1; }
            enum match match = mounted_at(m, &fs);
            bool success = waited > 0 && WIFEXITED(wait_status) && WEXITSTATUS(wait_status) == 0;
            if (success && match == OURS && pin(m, &fs)) {
                if (!m->timed_out && volume_flags_ok(fs.f_flags) && start_probe(m)) continue;
                status(m, FAILED, "Volume appeared late, lacks required mount protections, or could not be verified. Eject it before retrying.");
            } else {
                status(m, FAILED, success ? "macOS did not expose the expected OKDisk FSKit volume." :
                    strstr(m->diagnostic, "is disabled!") ? "macOS reports the filesystem extension is disabled. Check File System Extensions." :
                    "macOS rejected the OKDisk filesystem mount. Check diagnostics and File System Extensions.");
            }
            if (match == ABSENT && !success) (void)cleanup(m);
            continue;
        }
        if (m->inherited) {
            if (flock(m->lease, LOCK_EX | LOCK_NB)) continue;
            m->inherited = false;
        }
        enum match match = mounted_at(m, &fs);
        if (m->reprobe) {
            m->reprobe = false;
            if (match == OURS && volume_flags_ok(fs.f_flags) && start_probe(m)) {
                m->deadline = now + START_MS;
                status(m, STARTING, "Verifying the previous OKDisk attachment");
                continue;
            }
        }
        if (match == ABSENT && m->session.identity.pinned) {
            status(m, STOPPED, m->eject_accepted ? "Volume ejected" : "Volume detached outside OKDisk");
            if (!cleanup(m)) strlcpy(m->message, "Volume detached; private session cleanup could not be confirmed.", sizeof(m->message));
        } else if (m->phase == STOPPING && now >= m->deadline) {
            m->eject_accepted = false;
            status(m, match == OURS && volume_flags_ok(fs.f_flags) ? MOUNTED : FAILED,
                   "macOS did not confirm detach. Check Finder and retry if still attached.");
        } else if (match == ABSENT && !m->session.identity.pinned && m->phase == FAILED) {
            (void)cleanup(m);
        } else if (m->phase == MOUNTED && (match != OURS || !volume_flags_ok(fs.f_flags))) {
            status(m, FAILED, "The expected OKDisk FSKit volume is no longer confirmed attached.");
        }
    }
}

void mounts_tick(void) {
    pthread_mutex_lock(&lock); tick_locked(); pthread_mutex_unlock(&lock);
}

void mounts_json(FILE *f) {
    pthread_mutex_lock(&lock);
    tick_locked();
    fputs("{\"mounts\":[", f);
    bool comma = false;
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        const struct mount *m = &records[i];
        if (!m->id) continue;
        const struct session *s = &m->session;
        fprintf(f, "%s{\"id\":%u,\"port\":%u,\"status\":", comma ? "," : "", m->id, s->port);
        json_string(f, phases[m->phase]);
        fputs(",\"host\":", f); json_string(f, s->host);
        fputs(",\"dir\":", f); json_string(f, s->dir);
        fputs(",\"path\":", f); json_string(f, s->path);
        fputs(",\"mountpoint\":", f); json_string(f, m->point);
        fputs(",\"volume_name\":", f); json_string(f, s->name);
        fputs(",\"message\":", f); json_string(f, m->message);
        fputs(",\"diagnostic\":", f);
        char diagnostic[sizeof(m->diagnostic)];
        strlcpy(diagnostic, m->diagnostic, sizeof(diagnostic));
        char *secret = diagnostic;
        while (*s->nonce && (secret = strstr(secret, s->nonce))) { memset(secret, '*', 36); secret += 36; }
        json_string(f, m->phase == STARTING ? "" : diagnostic);
        fprintf(f, ",\"can_eject\":%s}", m->lease >= 0 && !m->pid && !m->inherited && !m->eject_running && !m->probing && m->phase != STOPPING &&
           s->identity.pinned && mounted_at(m, NULL) == OURS ? "true" : "false");
        comma = true;
    }
    fputs("]}\n", f);
    pthread_mutex_unlock(&lock);
}

static bool write_spec(int fd, const struct session *s) {
    struct okdisk_fskit_record record = {0};
    strlcpy(record.magic, OKDISK_FSKIT_MAGIC, sizeof(record.magic));
    if (strlcpy(record.host, s->host, sizeof(record.host)) >= sizeof(record.host) ||
        snprintf(record.port, sizeof(record.port), "%u", s->port) >= (int)sizeof(record.port) ||
        strlcpy(record.directory_id, s->dir, sizeof(record.directory_id)) >= sizeof(record.directory_id) ||
        strlcpy(record.remote_root, s->path, sizeof(record.remote_root)) >= sizeof(record.remote_root) ||
        strlcpy(record.volume_name, s->name, sizeof(record.volume_name)) >= sizeof(record.volume_name)) return false;
    return write(fd, &record, sizeof(record)) == (ssize_t)sizeof(record) && !fsync(fd);
}

static bool create_session(struct mount *m) {
    if (!paths(m) || mkdirat(root_fd, m->key, 0700)) return false;
    struct session *s = &m->session;
    const char *filename = strrchr(m->resource, '/') + 1;
    int dir = private_dir(root_fd, m->key), source = -1;
    bool made_point = false;
    struct stat st;
    if (dir < 0) goto bad;
    if (mkdirat(dir, s->name, 0700)) goto bad;
    made_point = true;
    if (fstatat(dir, s->name, &st, AT_SYMLINK_NOFOLLOW)) goto bad;
    s->dev = st.st_dev; s->ino = st.st_ino;
    source = openat(dir, filename, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0600);
    if (source < 0 || fstat(source, &st) || !write_spec(source, s)) goto bad;
    s->source_dev = st.st_dev; s->source_ino = st.st_ino;
    m->lease = openat(dir, "lease", O_RDWR | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0600);
    if (m->lease < 0 || pwrite(m->lease, s, sizeof(*s), 0) != (ssize_t)sizeof(*s) || fsync(m->lease)) goto bad;
    close(source); close(dir); return true;
bad:
    if (m->lease >= 0) { close(m->lease); m->lease = -1; (void)unlinkat(dir, "lease", 0); }
    if (source >= 0) { close(source); (void)unlinkat(dir, filename, 0); }
    if (made_point) (void)unlinkat(dir, s->name, AT_REMOVEDIR);
    if (dir >= 0) close(dir);
    (void)unlinkat(root_fd, m->key, AT_REMOVEDIR);
    return false;
}

static int spawn_mount(struct mount *m) {
    int rc = 0, err[2] = {-1, -1}, dir = private_dir(root_fd, m->key);
    if (dir < 0) return errno;
    /* A separate open file description follows the OS command across a crash. */
    int held = openat(dir, "lease", O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
    close(dir);
    struct stat a, b;
    if (held < 0 || !private_fd(held, false) || fstat(held, &a) || fstat(m->lease, &b) || a.st_dev != b.st_dev || a.st_ino != b.st_ino ||
        flock(held, LOCK_EX | LOCK_NB)) { if (held >= 0) close(held); return EACCES; }
    if (pipe(err) || nonblocking(err[0])) { rc = errno; goto done; }
    posix_spawn_file_actions_t actions;
    posix_spawnattr_t attr;
    if ((rc = posix_spawn_file_actions_init(&actions))) goto done;
    if (!(rc = posix_spawnattr_init(&attr))) {
        char *argv[] = {"/sbin/mount", "-F", "-t", m->session.identity.type, "-o", "rw,nosuid,nodev,noexec", m->resource, m->point, NULL};
        char *env[] = {"PATH=/usr/bin:/bin:/sbin", "LC_ALL=C", NULL};
        if (!(rc = posix_spawn_file_actions_adddup2(&actions, held, STDIN_FILENO)) &&
            !(rc = posix_spawn_file_actions_adddup2(&actions, err[1], STDERR_FILENO)) &&
            !(rc = posix_spawn_file_actions_addopen(&actions, STDOUT_FILENO, "/dev/null", O_WRONLY, 0)) &&
            !(rc = posix_spawnattr_setflags(&attr, POSIX_SPAWN_CLOEXEC_DEFAULT))) {
            pid_t pid;
            rc = posix_spawn(&pid, argv[0], &actions, &attr, argv, env);
            if (!rc) { m->pid = pid; m->stderr_fd = err[0]; err[0] = -1; }
        }
        posix_spawnattr_destroy(&attr);
    }
    posix_spawn_file_actions_destroy(&actions);
done:
    if (err[0] >= 0) close(err[0]);
    if (err[1] >= 0) close(err[1]);
    close(held);
    return rc;
}

int mount_start(const struct endpoint *ep, const char *dir, const char *path, const char *name, unsigned *id, const char **error) {
    struct mount next = {.lease = -1, .stderr_fd = -1, .phase = STARTING};
    if (stopping || !ep->port) { *error = "Configure a remote API endpoint first"; return 503; }
    const char *preflight = filesystem_preflight(executable, next.session.identity.type);
    if (preflight) { *error = preflight; return 503; }
    struct session *s = &next.session;
    strlcpy(s->magic, MAGIC, sizeof(s->magic));
    strlcpy(s->host, ep->ip, sizeof(s->host)); strlcpy(s->dir, dir, sizeof(s->dir)); strlcpy(s->path, path, sizeof(s->path));
    s->port = ep->port;
    uuid_t uuid;
    uuid_generate_random(uuid); uuid_unparse_lower(uuid, s->nonce);
    selection_key(next.key, s);
    volume_name(&next, name);
    int result = 503;
    pthread_mutex_lock(&lock);
    tick_locked();
    if (stopping || root_fd < 0) { *error = "Cannot manage this private volume namespace; check for another running Client"; goto done; }
    struct mount *slot = NULL;
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        struct mount *m = &records[i];
        if (m->id && m->lease >= 0 && !strcmp(m->key, next.key)) {
            result = 409; *error = "This remote folder already has a managed volume or an unfinished attachment"; goto done;
        }
        if ((!m->id || m->lease < 0) && (!slot || m->id < slot->id)) slot = m;
    }
    if (!slot) { *error = "Too many active volumes"; goto done; }
    if (!create_session(&next)) { *error = "Could not reserve a private session; check for a previous attachment in Finder"; goto done; }
    next.id = ++serial;
    int rc = spawn_mount(&next);
    if (rc) {
        next.phase = FAILED;
        snprintf(next.message, sizeof(next.message), "Could not run the macOS mount command: %s", strerror(rc));
        (void)cleanup(&next);
        result = 502; *error = "Could not run macOS mount; see the Mounts tab";
    } else { next.deadline = now_ms() + START_MS; result = 202; }
    *slot = next;
    *id = next.id;
done:
    pthread_mutex_unlock(&lock);
    return result;
}

static void *eject(void *argument) {
    struct mount *m = argument; /* Tick and slot reuse are blocked until this thread finishes. */
    int error = ESTALE;
    if (mounted_at(m, NULL) == OURS) {
        int fd = open(m->point, O_EVTONLY | O_DIRECTORY | O_NOFOLLOW_ANY | O_CLOEXEC);
        struct statfs fs;
        if (fd >= 0) {
            if (!fstatfs(fd, &fs) && volume_identity_matches(&fs, m->point, m->resource, &m->session.identity)) {
                if (__builtin_available(macOS 16.0, *)) error = funmount(fd, MNT_NOBLOCK) ? errno : 0;
                else error = ENOTSUP;
            }
            close(fd);
        } else error = errno;
    }
    pthread_mutex_lock(&lock);
    struct statfs fs;
    enum match observed = mounted_at(m, &fs);
    m->eject_accepted = error == 0;
    if (observed == ABSENT) {
        status(m, STOPPED, error ? "Volume detached outside OKDisk" : "Volume ejected");
        if (!cleanup(m)) strlcpy(m->message, "Volume detached; private session cleanup could not be confirmed.", sizeof(m->message));
    } else if (!error && (observed == OURS || observed == UNKNOWN)) {
        m->deadline = now_ms() + STOP_MS;
    } else {
        status(m, observed == OURS && volume_flags_ok(fs.f_flags) ? MOUNTED : FAILED,
            error == EBUSY ? "Volume is busy. Close open files and retry eject." :
            "macOS did not confirm a normal eject. Check for open files or unconfirmed writes; OKDisk will not force eject.");
        snprintf(m->diagnostic, sizeof(m->diagnostic), "%s", error ? strerror(error) : "Mount still present or mount table unavailable");
    }
    m->eject_running = false;
    pthread_mutex_unlock(&lock);
    return NULL;
}

static bool request_eject(struct mount *m) {
    if (m->eject_running || m->phase == STOPPING) return true;
    if (m->pid || m->inherited || m->probing || !m->session.identity.pinned || mounted_at(m, NULL) != OURS) return false;
    pthread_t thread;
    m->eject_running = true;
    m->eject_accepted = false;
    if (pthread_create(&thread, NULL, eject, m)) { m->eject_running = false; return false; }
    (void)pthread_detach(thread);
    status(m, STOPPING, "Waiting for macOS to eject the volume");
    return true;
}

int mount_stop(unsigned id, const char **error) {
    pthread_mutex_lock(&lock);
    tick_locked();
    int result = 404;
    *error = "Mount record was not found";
    for (size_t i = 0; i < MAX_MOUNTS; ++i) {
        struct mount *m = &records[i];
        if (m->id != id) continue;
        if (m->phase == STOPPED) result = 200;
        else if (request_eject(m)) result = 202;
        else { result = 409; *error = "Could not identify a volume safe to eject. Check Finder for any remaining attachment."; }
        break;
    }
    pthread_mutex_unlock(&lock);
    return result;
}

int mounts_shutdown(void) {
    pthread_mutex_lock(&lock);
    tick_locked();
    for (size_t i = 0; i < MAX_MOUNTS; ++i) if (records[i].id && records[i].lease >= 0) (void)request_eject(&records[i]);
    uint64_t deadline = now_ms() + STOP_MS;
    int failed;
    for (;;) {
        bool pending = false;
        failed = 0;
        tick_locked();
        for (size_t i = 0; i < MAX_MOUNTS; ++i) {
            struct mount *m = &records[i];
            if (m->id && m->lease >= 0) {
                pending |= m->pid > 0 || m->eject_running || m->probing || m->phase == STOPPING;
                failed |= m->pid > 0 || m->inherited || m->eject_running || m->probing || mounted_at(m, NULL) != ABSENT;
            }
        }
        if (!pending || now_ms() >= deadline) break;
        pthread_mutex_unlock(&lock);
        struct timespec delay = {.tv_nsec = 100000000};
        nanosleep(&delay, NULL);
        pthread_mutex_lock(&lock);
    }
    if (failed) fputs("okdisk-client: one or more volumes were not confirmed ejected. OKDisk did not force detach; check Finder.\n", stderr);
    pthread_mutex_unlock(&lock);
    return failed;
}
