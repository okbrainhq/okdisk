/* native/existing_init.c - okdisk-native started with okdiskd's command line alone (no --existing):
 * the same state and service directory as okdiskd, and okdiskd's fresh layout when there is none
 * yet. See existing.h and native/EXISTING.md "Same command line as okdiskd". Linux only.
 *
 * Order: classify the state and the service directory, writing nothing (a foreign or damaged one
 * is refused here) -> an existing okdiskd service directory is left to existing_open (strict
 * checks, unchanged) -> otherwise:
 *   - missing: atomic private sibling bootstrap under lock (mkdtemp sibling 0700 -> open+flock
 *     service.lock -> write .okdisk-service -> candidates/, tmp/uploads, tmp/downloads -> fsync
 *     -> renameat2(..., RENAME_NOREPLACE) -> fsync parent). Never replaces an existing path and
 *     never exposes a lock-only service directory on crash, so both okdiskd and okdisk-native can
 *     always restart cleanly.
 *   - empty: in-place without replacement (chmod 0700 -> atomic .okdisk-service -> open+flock
 *     service.lock -> candidates/, tmp/uploads, tmp/downloads), matching okdiskd's order so a
 *     crash never leaves a lock-only directory that blocks okdiskd.
 *   - marker-only (valid .okdisk-service without service.lock, e.g. crash during empty-dir init):
 *     open+flock service.lock first, re-verify under lock, finish fresh layout.
 *   - half-made (service.lock only, e.g. older native crash or held-lock check): open+flock
 *     service.lock first (refuse if held before writing anything), re-classify under lock, finish
 *     fresh layout.
 * Nothing is converted or migrated; no other file is written. A missing state directory is created
 * by existing_init_state only after existing_open accepted everything (okdiskctl creates the
 * catalog itself on the first `register`, as under okdiskd). */
#include "existing.h"
#include "platform.h"

#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <unistd.h>

#define SERVICE_MARKER_LINE "okdiskd service directory\n" /* what okdiskd writes (app.go) */
#define RESERVED_PREFIX ".okdisk-pool/"

enum svc_kind { SVC_MISSING, SVC_EMPTY, SVC_HALF, SVC_MARKED_NOLOCK, SVC_MARKED, SVC_FOREIGN };

static int fail(char *why, size_t cap, const char *fmt, const char *a1, const char *a2)
{
    snprintf(why, cap, fmt, a1 ? a1 : "", a2 ? a2 : "");
    return -1;
}

static int owned_entry(const char *dir, const char *name, struct stat *st)
{
    char p[PATH_MAX];
    return snprintf(p, sizeof p, "%s/%s", dir, name) < (int)sizeof p && lstat(p, st) == 0 && st->st_uid == geteuid();
}

/* The service directory, read only. SVC_MARKED: it has okdiskd's marker and either service.lock
 * or other entries (or a non-matching marker: existing_open checks the rest strictly);
 * SVC_MARKED_NOLOCK: valid marker only (plus optional ".tmp-*"), no service.lock (crash between
 * marker and lock); SVC_HALF: only service.lock (and ".tmp-*"), legacy interrupted start or held
 * lock check; SVC_FOREIGN: anything else that is not empty (okdiskd refuses it too). */
static int classify(const char *svc, enum svc_kind *kind, int *has_other, char *why, size_t cap)
{
    struct stat st;
    if (has_other) *has_other = 0;
    if (lstat(svc, &st) != 0) {
        if (errno == ENOENT) return *kind = SVC_MISSING, 0;
        return fail(why, cap, "cannot inspect the service directory %s: %s", svc, strerror(errno));
    }
    if (!S_ISDIR(st.st_mode) || st.st_uid != geteuid())
        return fail(why, cap, "%s is not a directory owned by this user: not usable as a service directory (nothing was changed)",
                    svc, NULL);
    DIR *d = opendir(svc);
    if (!d) return fail(why, cap, "cannot list the service directory %s: %s", svc, strerror(errno));
    int entries = 0, lock = 0, other = 0, marker = 0;
    struct dirent *e;
    while ((e = readdir(d))) {
        const char *n = e->d_name;
        if (!strcmp(n, ".") || !strcmp(n, "..")) continue;
        entries++;
        if (!strcmp(n, EXISTING_SERVICE_MARKER)) marker = 1;
        else if (!strcmp(n, "service.lock") && owned_entry(svc, n, &st) && S_ISREG(st.st_mode) && st.st_size == 0) lock = 1;
        else if (!strncmp(n, ".tmp-", 5) && owned_entry(svc, n, &st) && S_ISREG(st.st_mode)) continue;
        else other = 1;
    }
    closedir(d);
    if (has_other) *has_other = other;
    if (marker) *kind = (!lock && !other && existing_marker_ok(svc)) ? SVC_MARKED_NOLOCK : SVC_MARKED;
    else if (!entries) *kind = SVC_EMPTY;
    else if (lock && !other) *kind = SVC_HALF;
    else *kind = SVC_FOREIGN;
    return 0;
}

/* The state directory, read only: missing (c->state_missing), or a directory owned by this user
 * that holds a catalog (okdisk.db), or one without a catalog that holds nothing but okdiskctl's
 * okdisk.lock (an uninitialised state, as okdiskctl status leaves it). Anything else is not an
 * OKDisk state directory. *catalog = 1 when okdisk.db is there. */
static int check_state(const existing_cfg *c, int *catalog, char *why, size_t cap)
{
    struct stat st;
    *catalog = 0;
    if (c->state_missing) {
        if (lstat(c->state, &st) == 0 || errno != ENOENT)
            return fail(why, cap, "the state directory %s appeared during startup; start again", c->state, NULL);
        return 0;
    }
    if (lstat(c->state, &st) != 0 || !S_ISDIR(st.st_mode) || st.st_uid != geteuid())
        return fail(why, cap, "the state directory is not a directory owned by this user: %s", c->state, NULL);
    DIR *d = opendir(c->state);
    if (!d) return fail(why, cap, "cannot list the state directory %s: %s", c->state, strerror(errno));
    int foreign = 0;
    struct dirent *e;
    while ((e = readdir(d))) {
        const char *n = e->d_name;
        if (!strcmp(n, ".") || !strcmp(n, "..")) continue;
        if (!strcmp(n, "okdisk.db")) *catalog = 1;
        else if (!(strcmp(n, "okdisk.lock") == 0 && owned_entry(c->state, n, &st) && S_ISREG(st.st_mode))) foreign = 1;
    }
    closedir(d);
    if (!*catalog && foreign)
        return fail(why, cap,
                    "%s holds files but no OKDisk catalog (okdisk.db): not an OKDisk state directory; choose an empty "
                    "or new --state (nothing was changed)",
                    c->state, NULL);
    return 0;
}

/* A catalog that gets a brand new service directory: every store acceptable (as existing_open
 * checks), and no member directory of a shared directory (their registry, pools.json, lives in the
 * service directory they were made with: a new one would not know them). Read only. */
static int check_catalog_for_new_layout(app *a, char *why, size_t cap)
{
    app_cli_res r;
    int rc = app_catalog_check(a, &r, why, cap);
    if (rc == 0) {
        static const char *const lists[] = { "dirs", "trashed_dirs" };
        for (int k = 0; k < 2 && !rc; k++) {
            const app_jv *arr = app_json_get(r.doc, lists[k]);
            for (const app_jv *d = arr && arr->type == 'a' ? arr->child : NULL; d && !rc; d = d->next) {
                const app_jv *name = app_json_get(d, "name");
                if (name && name->type == 's' && !strncmp(name->str, RESERVED_PREFIX, strlen(RESERVED_PREFIX))) rc = 1;
            }
        }
        if (rc)
            snprintf(why, cap,
                     "the catalog in %s holds shared directories whose registry is in another service directory: pass "
                     "the --service-dir it was used with (nothing was changed)",
                     a->state);
    }
    app_cli_free(&r);
    return rc ? -1 : 0;
}

static int sync_dir(const char *dir)
{
    int fd = open(dir, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return -1;
    int rc = fsync(fd);
    close(fd);
    return rc;
}

/* okdiskd's AtomicWrite of the marker: SVC/.tmp-XXXXXX (0600), fsync, rename. */
static int write_marker(const char *svc, char *why, size_t cap)
{
    char tmp[PATH_MAX], dst[PATH_MAX];
    const size_t len = sizeof SERVICE_MARKER_LINE - 1;
    if (snprintf(tmp, sizeof tmp, "%s/.tmp-XXXXXX", svc) >= (int)sizeof tmp ||
        snprintf(dst, sizeof dst, "%s/" EXISTING_SERVICE_MARKER, svc) >= (int)sizeof dst)
        return fail(why, cap, "service directory path too long: %s", svc, NULL);
    int fd = mkostemp(tmp, O_CLOEXEC);
    if (fd < 0) return fail(why, cap, "cannot write the service marker in %s: %s", svc, strerror(errno));
    int ok = fchmod(fd, 0600) == 0 && write(fd, SERVICE_MARKER_LINE, len) == (ssize_t)len && fsync(fd) == 0;
    ok = close(fd) == 0 && ok;
    if (!ok || rename(tmp, dst) != 0) {
        int e = errno;
        unlink(tmp);
        return fail(why, cap, "cannot write the service marker in %s: %s", svc, strerror(e));
    }
    return 0;
}

/* Empty directory marker publish: NEVER create a temp name inside svc (a SIGKILL before rename
 * would leave svc non-empty without .okdisk-service and block okdiskd). Use an unnamed O_TMPFILE
 * fsynced then linked in one step (or, if O_TMPFILE is unsupported, a temp file in parent renamed
 * into svc with RENAME_NOREPLACE). Returns 0 if written or if an identical valid marker already
 * appeared concurrently; -1 on error. */
static int write_marker_empty(const char *svc, int dfd, char *why, size_t cap)
{
    const size_t len = sizeof SERVICE_MARKER_LINE - 1;
#ifdef O_TMPFILE
    int fd = open(svc, O_WRONLY | O_TMPFILE | O_CLOEXEC, 0600);
    if (fd >= 0) {
        int ok = fchmod(fd, 0600) == 0 && write(fd, SERVICE_MARKER_LINE, len) == (ssize_t)len && fsync(fd) == 0;
        int e = errno;
        if (ok) {
            char proc[64];
            snprintf(proc, sizeof proc, "/proc/self/fd/%d", fd);
            if (linkat(AT_FDCWD, proc, dfd, EXISTING_SERVICE_MARKER, AT_SYMLINK_FOLLOW) != 0) {
                e = errno;
                ok = 0;
            }
        }
        close(fd);
        if (ok) return 0;
        if (e == EEXIST && existing_marker_ok(svc)) return 0;
        return fail(why, cap, "cannot write the service marker in %s: %s", svc, strerror(e));
    }
    if (errno != EOPNOTSUPP && errno != EISDIR && errno != EINVAL && errno != ENOENT)
        return fail(why, cap, "cannot write the service marker in %s: %s", svc, strerror(errno));
#endif
    /* Fallback when O_TMPFILE is unsupported: stage in parent and rename into svc without
     * replacement so svc stays empty until .okdisk-service appears atomically. */
    char parent[PATH_MAX], tmp[PATH_MAX];
    const char *slash = strrchr(svc, '/');
    if (!slash) return fail(why, cap, "service directory path is not absolute: %s", svc, NULL);
    if (slash == svc) snprintf(parent, sizeof parent, "/");
    else if ((size_t)(slash - svc) >= sizeof parent)
        return fail(why, cap, "service directory path too long: %s", svc, NULL);
    else snprintf(parent, sizeof parent, "%.*s", (int)(slash - svc), svc);
    if (snprintf(tmp, sizeof tmp, "%s/.okdisk-marker-XXXXXX", strcmp(parent, "/") ? parent : "") >= (int)sizeof tmp)
        return fail(why, cap, "service directory path too long: %s", svc, NULL);
    int tfd = mkostemp(tmp, O_CLOEXEC);
    if (tfd < 0) return fail(why, cap, "cannot write the service marker in %s: %s", svc, strerror(errno));
    int ok = fchmod(tfd, 0600) == 0 && write(tfd, SERVICE_MARKER_LINE, len) == (ssize_t)len && fsync(tfd) == 0;
    int e = errno;
    if (close(tfd) != 0 && ok) ok = 0, e = errno;
    if (ok && nat_rename_noreplace(AT_FDCWD, tmp, dfd, EXISTING_SERVICE_MARKER) != 0) {
        e = errno;
        ok = 0;
    }
    if (!ok) {
        unlink(tmp);
        if (e == EEXIST && existing_marker_ok(svc)) return 0;
        return fail(why, cap, "cannot write the service marker in %s: %s", svc, strerror(e));
    }
    return 0;
}

/* Direct exclusive marker write inside a brand new private staging directory (not visible yet). */
static int write_marker_direct(const char *stage, char *why, size_t cap)
{
    char dst[PATH_MAX];
    const size_t len = sizeof SERVICE_MARKER_LINE - 1;
    if (snprintf(dst, sizeof dst, "%s/" EXISTING_SERVICE_MARKER, stage) >= (int)sizeof dst)
        return fail(why, cap, "service directory path too long: %s", stage, NULL);
    int fd = open(dst, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC | O_NOCTTY, 0600);
    if (fd < 0) return fail(why, cap, "cannot write the service marker in %s: %s", stage, strerror(errno));
    int ok = fchmod(fd, 0600) == 0 && write(fd, SERVICE_MARKER_LINE, len) == (ssize_t)len && fsync(fd) == 0;
    int e = errno;
    if (close(fd) != 0 && ok) ok = 0, e = errno;
    if (!ok) {
        unlink(dst);
        return fail(why, cap, "cannot write the service marker in %s: %s", stage, strerror(e));
    }
    return 0;
}

/* mkdir DIR/NAME 0700, or accept an existing private directory owned by this user. */
static int private_dir(const char *dir, const char *name, char *why, size_t cap)
{
    char p[PATH_MAX];
    struct stat st;
    if (snprintf(p, sizeof p, "%s/%s", dir, name) >= (int)sizeof p) return fail(why, cap, "path too long: %s/%s", dir, name);
    if (mkdir(p, 0700) != 0 && errno != EEXIST) return fail(why, cap, "cannot create %s: %s", p, strerror(errno));
    if (lstat(p, &st) != 0 || !S_ISDIR(st.st_mode) || st.st_uid != geteuid() || (st.st_mode & 077))
        return fail(why, cap, "%s is not a private (0700) directory owned by this user", p, NULL);
    return 0;
}

/* Remove only the exact files and directories created inside our own private staging directory. */
static void remove_stage(const char *stage)
{
    static const char *const files[] = { EXISTING_SERVICE_MARKER, "service.lock" };
    static const char *const dirs[] = { "tmp/uploads", "tmp/downloads", "tmp", "candidates" };
    char p[PATH_MAX];
    for (size_t i = 0; i < sizeof files / sizeof files[0]; i++)
        if (snprintf(p, sizeof p, "%s/%s", stage, files[i]) < (int)sizeof p) (void)unlink(p);
    for (size_t i = 0; i < sizeof dirs / sizeof dirs[0]; i++)
        if (snprintf(p, sizeof p, "%s/%s", stage, dirs[i]) < (int)sizeof p) (void)rmdir(p);
    (void)rmdir(stage);
}

static int make_subdirs_and_sync(const char *svc, char *why, size_t cap)
{
    char tmpdir[PATH_MAX];
    if (snprintf(tmpdir, sizeof tmpdir, "%s/tmp", svc) >= (int)sizeof tmpdir)
        return fail(why, cap, "service directory path too long: %s", svc, NULL);
    if (private_dir(svc, "candidates", why, cap) != 0 || private_dir(svc, "tmp", why, cap) != 0 ||
        private_dir(svc, "tmp/uploads", why, cap) != 0 || private_dir(svc, "tmp/downloads", why, cap) != 0)
        return -1;
    if (sync_dir(tmpdir) != 0 || sync_dir(svc) != 0)
        return fail(why, cap, "cannot sync the service directory %s: %s", svc, strerror(errno));
    return 0;
}

/* Open and exclusively lock DIR/service.lock. create=1 uses O_CREAT, create=0 returns 1 on ENOENT.
 * 0 = locked (*out_fd set), 1 = vanished (create=0 only), -1 = error (why). */
static int lock_service(const char *svc, int create, int *out_fd, char *why, size_t cap)
{
    char p[PATH_MAX];
    struct stat st;
    if (snprintf(p, sizeof p, "%s/service.lock", svc) >= (int)sizeof p)
        return fail(why, cap, "service directory path too long: %s", svc, NULL);
    int flags = O_RDWR | O_NOFOLLOW | O_CLOEXEC | O_NOCTTY | (create ? O_CREAT : 0);
    int fd = open(p, flags, 0600);
    if (fd < 0) {
        if (!create && errno == ENOENT) return 1;
        return fail(why, cap, "cannot open the service lock %s: %s", p, strerror(errno));
    }
    if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) || st.st_uid != geteuid()) {
        close(fd);
        return fail(why, cap, "%s is not a regular file owned by this user", p, NULL);
    }
    if (flock(fd, LOCK_EX | LOCK_NB) != 0) {
        int e = errno;
        close(fd);
        return e == EWOULDBLOCK ? fail(why, cap, "another okdiskd or okdisk-native is already using %s", svc, NULL)
                                : fail(why, cap, "cannot lock %s: %s", p, strerror(e));
    }
    *out_fd = fd;
    return 0;
}

/* Missing service directory: build okdiskd's complete fresh layout in a private 0700 sibling under
 * the exclusive lock on its service.lock, sync it, then publish atomically without replacement
 * (RENAME_NOREPLACE). A crash before publish leaves c->service missing; after publish it is a
 * complete marked directory; a concurrent creator gets EEXIST and triggers re-classification. */
static int make_layout_missing(existing_cfg *c, int *lock_fd, char *why, size_t cap)
{
    char parent[PATH_MAX], stage[PATH_MAX], lockp[PATH_MAX];
    const char *slash = strrchr(c->service, '/');
    if (!slash) return fail(why, cap, "service directory path is not absolute: %s", c->service, NULL);
    if (slash == c->service) snprintf(parent, sizeof parent, "/");
    else if ((size_t)(slash - c->service) >= sizeof parent)
        return fail(why, cap, "service directory path too long: %s", c->service, NULL);
    else snprintf(parent, sizeof parent, "%.*s", (int)(slash - c->service), c->service);
    if (snprintf(stage, sizeof stage, "%s/.okdisk-init-XXXXXX", strcmp(parent, "/") ? parent : "") >= (int)sizeof stage ||
        strlen(stage) + 32 >= PATH_MAX)
        return fail(why, cap, "service directory path too long: %s", c->service, NULL);
    if (!mkdtemp(stage))
        return fail(why, cap, "cannot create the service directory %s: %s", c->service, strerror(errno));
    int fd = -1;
    if (snprintf(lockp, sizeof lockp, "%s/service.lock", stage) >= (int)sizeof lockp) {
        fail(why, cap, "service directory path too long: %s", c->service, NULL);
        goto fail_stage;
    }
    fd = open(lockp, O_RDWR | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC | O_NOCTTY, 0600);
    if (fd < 0) {
        fail(why, cap, "cannot open the service lock %s: %s", lockp, strerror(errno));
        goto fail_stage;
    }
    if (flock(fd, LOCK_EX | LOCK_NB) != 0) {
        fail(why, cap, "cannot lock %s: %s", lockp, strerror(errno));
        goto fail_stage;
    }
    if (write_marker_direct(stage, why, cap) != 0 || make_subdirs_and_sync(stage, why, cap) != 0) goto fail_stage;
    if (nat_rename_noreplace(AT_FDCWD, stage, AT_FDCWD, c->service) != 0) {
        int e = errno;
        close(fd);
        remove_stage(stage);
        if (e == EEXIST) return 1;
        return fail(why, cap, "cannot create the service directory %s: %s", c->service, strerror(e));
    }
    if (sync_dir(parent) != 0) {
        close(fd);
        return fail(why, cap, "cannot sync the parent of %s: %s", c->service, strerror(errno));
    }
    c->created = 1;
    *lock_fd = fd;
    return 0;
fail_stage:
    if (fd >= 0) close(fd);
    remove_stage(stage);
    return -1;
}

/* Lock and make okdiskd's fresh layout. 1 = the directory changed meanwhile (classify again),
 * 0 = done (*lock_fd holds the lock), -1 = refused (why). */
static int make_layout(existing_cfg *c, enum svc_kind kind, int *lock_fd, char *why, size_t cap)
{
    struct stat st;
    int fd = -1;
    if (kind == SVC_MISSING) return make_layout_missing(c, lock_fd, why, cap);
    if (kind == SVC_EMPTY) {
        /* Existing empty directory: do not replace it (preserves inode/mountpoint and avoids
         * racing with okdiskd on a replaced dir). Write the marker first (same order as okdiskd)
         * so a crash never leaves a lock-only directory that blocks okdiskd, then take the lock. */
        int dfd = open(c->service, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
        if (dfd < 0) return errno == ENOENT ? 1 : fail(why, cap, "cannot open %s: %s", c->service, strerror(errno));
        enum svc_kind recheck;
        if (fstat(dfd, &st) != 0 || !S_ISDIR(st.st_mode) || st.st_uid != geteuid()) {
            close(dfd);
            return fail(why, cap, "%s is not a directory owned by this user", c->service, NULL);
        }
        if (classify(c->service, &recheck, NULL, why, cap) != 0) {
            close(dfd);
            return -1;
        }
        if (recheck != SVC_EMPTY) {
            close(dfd);
            return 1;
        }
        if ((st.st_mode & 07777) != 0700 && fchmod(dfd, 0700) != 0) {
            int e = errno;
            close(dfd);
            return fail(why, cap, "cannot make %s private (0700): %s", c->service, strerror(e));
        }
        if (write_marker_empty(c->service, dfd, why, cap) != 0) {
            close(dfd);
            return -1;
        }
        if (fsync(dfd) != 0) {
            int e = errno;
            close(dfd);
            return fail(why, cap, "cannot sync the service directory %s: %s", c->service, strerror(e));
        }
        close(dfd);
        int lrc = lock_service(c->service, 1, &fd, why, cap);
        if (lrc != 0) return lrc;
        enum svc_kind now;
        int other = 0;
        if (classify(c->service, &now, &other, why, cap) != 0) goto refuse;
        if (now != SVC_MARKED) {
            fail(why, cap, "%s changed during startup and is not an okdiskd service directory (nothing more was changed)",
                 c->service, NULL);
            goto refuse;
        }
        if (!other && existing_marker_ok(c->service)) {
            if (make_subdirs_and_sync(c->service, why, cap) != 0) goto refuse;
            c->created = 1;
        }
        *lock_fd = fd;
        return 0;
    }
    if (kind == SVC_MARKED_NOLOCK) {
        /* Marker-only crash leftover (between .okdisk-service and service.lock): take the lock
         * first, re-verify under the lock, then complete the fresh layout. */
        int lrc = lock_service(c->service, 1, &fd, why, cap);
        if (lrc != 0) return lrc;
        enum svc_kind now;
        int other = 0;
        if (classify(c->service, &now, &other, why, cap) != 0) goto refuse;
        if (now != SVC_MARKED) {
            fail(why, cap, "%s changed during startup and is not an okdiskd service directory (nothing more was changed)",
                 c->service, NULL);
            goto refuse;
        }
        if (!other && existing_marker_ok(c->service)) {
            if (lstat(c->service, &st) != 0 || ((st.st_mode & 07777) != 0700 && chmod(c->service, 0700) != 0)) {
                fail(why, cap, "cannot make %s private (0700): %s", c->service, strerror(errno));
                goto refuse;
            }
            if (make_subdirs_and_sync(c->service, why, cap) != 0) goto refuse;
            c->created = 1;
        }
        *lock_fd = fd;
        return 0;
    }
    /* SVC_HALF (service.lock only): take the existing lock first so a held lock refuses before
     * any marker is written. */
    int lrc = lock_service(c->service, 0, &fd, why, cap);
    if (lrc != 0) return lrc;
    enum svc_kind now;
    if (classify(c->service, &now, NULL, why, cap) != 0) goto refuse;
    if (now == SVC_MARKED) {
        *lock_fd = fd;
        return 0;
    }
    if (now != SVC_HALF) {
        fail(why, cap, "%s changed during startup and is not an okdiskd service directory (nothing more was changed)",
             c->service, NULL);
        goto refuse;
    }
    if (lstat(c->service, &st) != 0 || ((st.st_mode & 07777) != 0700 && chmod(c->service, 0700) != 0)) {
        fail(why, cap, "cannot make %s private (0700): %s", c->service, strerror(errno));
        goto refuse;
    }
    if (write_marker(c->service, why, cap) != 0 || make_subdirs_and_sync(c->service, why, cap) != 0) goto refuse;
    c->created = 1;
    *lock_fd = fd;
    return 0;
refuse:
    if (fd >= 0) close(fd);
    return -1;
}

int existing_init(app *a, existing_cfg *c, int *lock_fd, char *why, size_t cap)
{
    int catalog;
    *lock_fd = -1;
    if (existing_overlap(c->state, c->service))
        return snprintf(why, cap, "--service-dir and --state must not contain one another (state=%s, service-dir=%s)",
                        c->state, c->service),
               -1;
    if (strlen(c->service) + 64 >= PATH_MAX || strlen(c->state) + 64 >= PATH_MAX)
        return fail(why, cap, "state or service directory path too long: %s", c->service, NULL);
    a->existing = 1;
    a->xcfg = c;
    a->state = c->state;
    a->service = c->service;
    a->work = c->service;
    a->cli = c->cli;
    a->stores = "/";
    a->root = NULL;
    if (check_state(c, &catalog, why, cap) != 0) return -1;
    c->state_pending = c->state_missing;
    for (int round = 0; round < 3; round++) {
        enum svc_kind kind;
        if (classify(c->service, &kind, NULL, why, cap) != 0) return -1;
        if (kind == SVC_FOREIGN)
            return fail(why, cap,
                        "%s is not empty and is not an okdiskd service directory (no " EXISTING_SERVICE_MARKER
                        "); choose an empty or new --service-dir (nothing was changed)",
                        c->service, NULL);
        if (kind == SVC_MARKED) return 0; /* okdiskd's (or an earlier) layout: existing_open, strict */
        if (round == 0 && catalog && check_catalog_for_new_layout(a, why, cap) != 0) return -1;
        int rc = make_layout(c, kind, lock_fd, why, cap);
        if (rc <= 0) return rc;
    }
    return fail(why, cap, "the service directory %s keeps changing during startup", c->service, NULL);
}

int existing_init_state(app *a, existing_cfg *c, char *why, size_t cap)
{
    if (!c->state_pending) return 0;
    if (mkdir(c->state, 0700) != 0 && errno != EEXIST)
        return fail(why, cap, "cannot create the state directory %s: %s", c->state, strerror(errno));
    c->state_pending = 0;
    return existing_check(a, 1, why, cap);
}
