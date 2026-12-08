#include "driver.h"
#include "../engine/engine.h"

/* Pin the *vanilla operation signatures* of the Darwin libfuse3 ABI. This is
 * still the macFUSE fork, not upstream Linux libfuse or macFUSE libfuse2. */
#define FUSE_USE_VERSION 318
#define FUSE_DARWIN_ENABLE_EXTENSIONS 0
#pragma clang diagnostic push
#pragma clang diagnostic ignored "-Wdollar-in-identifier-extension"
#include "vendor/macfuse-5.5.0/include/fuse.h"
#pragma clang diagnostic pop

#include <CommonCrypto/CommonDigest.h>
#include <CoreFoundation/CoreFoundation.h>
#include <dlfcn.h>
#include <errno.h>
#include <limits.h>
#include <pthread.h>
#include <spawn.h>
#include <stdarg.h>
#include <stdatomic.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <unistd.h>

#define FUSE_RELEASE "5.5.0"
#define FUSE_BUNDLE "/Library/Filesystems/macfuse.fs"
#define FUSE_LIB "/usr/local/lib/libfuse3.4.dylib"
#define FUSE_FRAMEWORK FUSE_BUNDLE "/Contents/Frameworks/MFMount.framework/Versions/A/MFMount"
#define FUSE_APP FUSE_BUNDLE "/Contents/Resources/macfuse.app/Contents"
#define FUSE_MODULE_BASE "io.macfuse.app.fsmodule.macfuse"
#define FUSE_MODULE(id) FUSE_APP "/Extensions/" id ".appex/Contents/Info.plist"
#define FUSE_DAEMON "io.macfuse.app.launchservice.daemon"
#define FUSE_DAEMON_EXE "/Library/PrivilegedHelperTools/" FUSE_DAEMON
#define FUSE_DAEMON_PLIST "/Library/LaunchDaemons/" FUSE_DAEMON ".plist"
#define FUSE_DAEMON_SHA256 "d0c2a453bde4d7c883e963537cfa29df8bfe2efd040eacb85e0219ae49d93ea3"
#define FUSE_FRAMEWORK_SHA256 "9ef6daccc11d3dff7a60f8689586ef01e57106f34395b5df58ff10e88ec7f735"
#define FUSE_LIB_SHA256 "44bcecb9bfb4a4c6eeea3eceb873177d65b5071f0263eee4e208dad21b0de39f"

_Static_assert(FUSE_VERSION == 318 && FUSE_HOTFIX_VERSION == 3,
               "recheck the runtime allowlist when updating the SDK");
_Static_assert(sizeof(off_t) == 8, "macFUSE requires 64-bit file offsets");

struct fuse_binding {
    void *image;
    __typeof__(&_fuse_new_31) new_versioned;
    __typeof__(&fuse_mount) mount_fs;
    __typeof__(&fuse_loop_mt_312) loop;
    __typeof__(&fuse_destroy) destroy;
    __typeof__(&fuse_opt_free_args) free_args;
    __typeof__(&fuse_loop_cfg_create) loop_create;
    __typeof__(&fuse_loop_cfg_set_max_threads) loop_set_threads;
    __typeof__(&fuse_loop_cfg_destroy) loop_destroy;
    __typeof__(&fuse_get_context) get_context;
    __typeof__(&fuse_unset_feature_flag) unset_feature;
};

struct session {
    const struct okfuse_driver_config *config;
    const struct fuse_binding *binding;
    atomic_bool initialized;
    atomic_int release_error;
};

/* libfuse's session and signal handlers are process-wide. A helper serves one
 * volume. Callback private_data is still obtained from libfuse's thread-local
 * context, not from an ambient engine pointer. */
static pthread_mutex_t session_lock = PTHREAD_MUTEX_INITIALIZER;
static __typeof__(&fuse_get_context) context_fn;

static int failure(char *err, size_t size, int code, const char *fmt, ...)
{
    if (err && size) {
        va_list ap;
        va_start(ap, fmt);
        vsnprintf(err, size, fmt, ap);
        va_end(ap);
    }
    return code;
}

static int trusted_file(const char *path)
{
    struct stat st;
    if (stat(path, &st) != 0)
        return errno;
    if (!S_ISREG(st.st_mode) || st.st_uid != 0 || (st.st_mode & (S_IWGRP | S_IWOTH)))
        return EACCES;
    return 0;
}

static bool file_digest_matches(const char *path, const char *expected)
{
    char hex[CC_SHA256_DIGEST_LENGTH * 2 + 1];
    unsigned char digest[CC_SHA256_DIGEST_LENGTH], data[16384];
    CC_SHA256_CTX sha;
    FILE *f = fopen(path, "rb");
    if (!f)
        return false;
    CC_SHA256_Init(&sha);
    size_t n;
    while ((n = fread(data, 1, sizeof(data), f)) != 0)
        CC_SHA256_Update(&sha, data, (CC_LONG)n);
    bool ok = !ferror(f);
    fclose(f);
    CC_SHA256_Final(digest, &sha);
    for (size_t i = 0; i < sizeof(digest); i++)
        snprintf(hex + 2 * i, 3, "%02x", (unsigned)digest[i]);
    return ok && strcmp(hex, expected) == 0;
}

static bool pinned_bundle(void)
{
    CFURLRef url = CFURLCreateFromFileSystemRepresentation(kCFAllocatorDefault,
                                      (const UInt8 *)FUSE_BUNDLE, strlen(FUSE_BUNDLE), true);
    if (!url)
        return false;
    CFDictionaryRef info = CFBundleCopyInfoDictionaryForURL(url);
    CFRelease(url);
    if (!info)
        return false;
    CFTypeRef version = CFDictionaryGetValue(info, CFSTR("CFBundleVersion"));
    bool ok = version && CFGetTypeID(version) == CFStringGetTypeID() &&
              CFEqual(version, CFSTR(FUSE_RELEASE));
    CFRelease(info);
    return ok;
}

/* Read-only PlugInKit match. Never register, enable, or modify a plug-in. */
static bool plugin_registered(const char *id)
{
    posix_spawn_file_actions_t actions;
    int fd[2];
    if (pipe(fd) < 0)
        return false;
    if (posix_spawn_file_actions_init(&actions) != 0) {
        close(fd[0]);
        close(fd[1]);
        return false;
    }
    int rc = posix_spawn_file_actions_addclose(&actions, fd[0]);
    if (!rc && fd[1] != STDOUT_FILENO) {
        rc = posix_spawn_file_actions_adddup2(&actions, fd[1], STDOUT_FILENO);
        if (!rc)
            rc = posix_spawn_file_actions_addclose(&actions, fd[1]);
    }
    pid_t pid;
    char *argv[] = { "/usr/bin/pluginkit", "-m", "-i", (char *)id, NULL };
    /* No DYLD or other caller-controlled overrides for the status command. */
    char *env[] = { "PATH=/usr/bin:/bin", NULL };
    if (!rc)
        rc = posix_spawn(&pid, argv[0], &actions, NULL, argv, env);
    posix_spawn_file_actions_destroy(&actions);
    close(fd[1]);
    bool found = false;
    FILE *output = rc ? NULL : fdopen(fd[0], "r");
    if (output) {
        char line[1024];
        size_t len = strlen(id);
        while (fgets(line, sizeof(line), output)) {
            const char *name = strpbrk(line, "abcdefghijklmnopqrstuvwxyz");
            if (line[0] != '-' && name && strncmp(name, id, len) == 0 &&
                (name[len] == ' ' || name[len] == '\t' || name[len] == '(' || name[len] == '\n'))
                found = true;
        }
        fclose(output);
    } else {
        close(fd[0]);
    }
    if (rc)
        return false;
    int status = 0;
    pid_t waited;
    do {
        waited = waitpid(pid, &status, 0);
    } while (waited < 0 && errno == EINTR);
    return found && waited == pid && WIFEXITED(status) && WEXITSTATUS(status) == 0;
}

static void *image_symbol(void *image, const char *image_path, const char *name)
{
    void *symbol = dlsym(image, name);
    Dl_info info;
    char actual_path[PATH_MAX];
    if (!symbol || !dladdr(symbol, &info) || !info.dli_fname ||
        !realpath(info.dli_fname, actual_path) || strcmp(actual_path, image_path) != 0)
        return NULL;
    return symbol;
}

static int bind_image(struct fuse_binding *out, const char *canonical,
                      char *err, size_t size)
{
    /* dyld selects the current process's architecture (including under
     * Rosetta); incompatible/missing slices must fail, not fall back. Retain
     * code mappings: upstream installs atfork handlers and uses mount workers. */
    void *image = dlopen(canonical, RTLD_NOW | RTLD_LOCAL | RTLD_FIRST | RTLD_NODELETE);
    if (!image) {
        const char *detail = dlerror();
        return failure(err, size, ENOEXEC,
                       "Cannot load macFUSE " FUSE_RELEASE " for this process: %s",
                       detail ? detail : "unknown loader error");
    }

    /* POSIX dlsym permits this explicit conversion to a function pointer. */
#define BIND(symbol) ((__typeof__(&symbol))image_symbol(image, canonical, #symbol))
    __typeof__(&fuse_version) version = BIND(fuse_version);
    __typeof__(&fuse_pkgversion) pkgversion = BIND(fuse_pkgversion);
    struct fuse_binding candidate = {
        .image = image,
        .new_versioned = BIND(_fuse_new_31),
        .mount_fs = BIND(fuse_mount),
        .loop = BIND(fuse_loop_mt_312),
        .destroy = BIND(fuse_destroy),
        .free_args = BIND(fuse_opt_free_args),
        .loop_create = BIND(fuse_loop_cfg_create),
        .loop_set_threads = BIND(fuse_loop_cfg_set_max_threads),
        .loop_destroy = BIND(fuse_loop_cfg_destroy),
        .get_context = BIND(fuse_get_context),
        .unset_feature = BIND(fuse_unset_feature_flag),
    };
#undef BIND
    if (!version || !pkgversion || !candidate.new_versioned || !candidate.mount_fs ||
        !candidate.loop || !candidate.destroy || !candidate.free_args || !candidate.loop_create ||
        !candidate.loop_set_threads || !candidate.loop_destroy || !candidate.get_context ||
        !candidate.unset_feature ||
        !image_symbol(image, canonical, "fuse_fs_getattr$DARWIN") ||
        version() != FUSE_VERSION || !pkgversion() || strcmp(pkgversion(), "3.18.3") != 0) {
        dlclose(image);
        return failure(err, size, ENOEXEC,
                       "macFUSE " FUSE_RELEASE " Darwin libfuse3 3.18.3 ABI is required.");
    }
    *out = candidate;
    return 0;
}

static int runtime_open(struct fuse_binding *out, char *err, size_t size)
{
    if (err && size)
        *err = '\0';
    /* Use the OS series where upstream advertises synthetic FSKit volumes.
     * The macFUSE installer also supports older macOS releases for its kext. */
    if (!__builtin_available(macOS 26.0, *))
        return failure(err, size, ENOTSUP, "OKDisk requires macOS 26 or later for FSKit.");

    int rc = trusted_file(FUSE_BUNDLE "/Contents/Info.plist");
    if (rc == ENOENT)
        return failure(err, size, ENOENT,
                       "macFUSE " FUSE_RELEASE " with FSKit is not installed (https://macfuse.io/).");
    if (rc)
        return failure(err, size, rc, "Cannot verify the installed macFUSE bundle: %s", strerror(rc));
    if (!pinned_bundle())
        return failure(err, size, ENOEXEC, "Expected official macFUSE " FUSE_RELEASE " with FSKit.");

    if ((rc = trusted_file(FUSE_FRAMEWORK)) || (rc = trusted_file(FUSE_MODULE(FUSE_MODULE_BASE))) ||
        (rc = trusted_file(FUSE_MODULE(FUSE_MODULE_BASE "-local"))))
        return failure(err, size, rc, "macFUSE " FUSE_RELEASE " FSKit components are missing or unreadable: %s",
                       strerror(rc));

    /* Upstream MFMount checks/install-plans its helpers even in quiet mode.
     * Never call it with a missing or stale blessed daemon or unregistered
     * modules. The separate official installation must already be complete. */
    if (trusted_file(FUSE_DAEMON_PLIST) || trusted_file(FUSE_DAEMON_EXE) ||
        !file_digest_matches(FUSE_DAEMON_EXE, FUSE_DAEMON_SHA256) ||
        !file_digest_matches(FUSE_FRAMEWORK, FUSE_FRAMEWORK_SHA256))
        return failure(err, size, ENODEV,
                       "The official macFUSE " FUSE_RELEASE " FSKit mount service is not fully installed.");
    if (!plugin_registered(FUSE_MODULE_BASE) || !plugin_registered(FUSE_MODULE_BASE "-local"))
        return failure(err, size, ENODEV,
                       "Cannot verify both macFUSE FSKit extensions are registered for this user.");

    char canonical[PATH_MAX];
    if (!realpath(FUSE_LIB, canonical)) {
        rc = errno;
        return failure(err, size, rc, "macFUSE " FUSE_RELEASE " libfuse3 is unavailable: %s", strerror(rc));
    }
    if ((rc = trusted_file(canonical)))
        return failure(err, size, rc, "Cannot verify the installed macFUSE libfuse3: %s", strerror(rc));
    if (!file_digest_matches(canonical, FUSE_LIB_SHA256))
        return failure(err, size, ENOEXEC, "The installed libfuse3 is not the official macFUSE " FUSE_RELEASE " library.");
    return bind_image(out, canonical, err, size);
}

int okfuse_driver_probe(char *err, size_t size)
{
    struct fuse_binding binding = {0};
    int rc = runtime_open(&binding, err, size);
    if (!rc)
        dlclose(binding.image);
    return rc;
}

static struct session *active_session(void)
{
    struct fuse_context *context = context_fn();
    return context->private_data;
}

static okfs *engine(void)
{
    return active_session()->config->engine;
}

static okfs_handle handle(const struct fuse_file_info *fi)
{
    return fi ? fi->fh : 0;
}

static void *fs_init(struct fuse_conn_info *conn, struct fuse_config *cfg)
{
    struct session *session = active_session();
    cfg->nullpath_ok = 1; /* all handle-based callbacks accept a NULL path */
    cfg->entry_timeout = 0;
    cfg->attr_timeout = 0;
    cfg->negative_timeout = 0;
    cfg->kernel_cache = 0;
    cfg->auto_cache = 1;
    /* Engine owns staging; do not advertise writeback or killpriv handling. */
    session->binding->unset_feature(conn, FUSE_CAP_WRITEBACK_CACHE |
                                    FUSE_CAP_HANDLE_KILLPRIV | FUSE_CAP_HANDLE_KILLPRIV_V2);
    if (!atomic_exchange(&session->initialized, true) && session->config->initialized)
        session->config->initialized(session->config->initialized_arg);
    return session;
}

static int fs_getattr(const char *path, struct stat *st, struct fuse_file_info *fi)
{
    return okfs_getattr(engine(), path, handle(fi), st);
}

static int fs_opendir(const char *path, struct fuse_file_info *fi)
{
    return okfs_opendir(engine(), path, &fi->fh);
}

struct list_emitter {
    void *data;
    fuse_fill_dir_t fill;
};

static int emit_entry(void *arg, const char *name, const struct stat *st, off_t next)
{
    struct list_emitter *e = arg;
    /* No PLUS: the engine can provide cached stat on subsequent LOOKUP, which
     * macFUSE's FSKit backend uses for authoritative node IDs. */
    return e->fill(e->data, name, st, next, 0);
}

static int fs_readdir(const char *path, void *data, fuse_fill_dir_t fill, off_t offset,
                      struct fuse_file_info *fi, enum fuse_readdir_flags flags)
{
    (void)path;
    (void)flags;
    struct list_emitter emitter = { .data = data, .fill = fill };
    return okfs_readdir(engine(), handle(fi), offset, emit_entry, &emitter);
}

static int fs_releasedir(const char *path, struct fuse_file_info *fi)
{
    (void)path;
    return okfs_releasedir(engine(), handle(fi));
}

static int fs_statfs(const char *path, struct statvfs *st)
{
    (void)path;
    return okfs_statfs(engine(), st);
}

static int fs_open(const char *path, struct fuse_file_info *fi)
{
    return okfs_open(engine(), path, fi->flags, &fi->fh);
}

static int fs_create(const char *path, mode_t mode, struct fuse_file_info *fi)
{
    return okfs_create(engine(), path, mode, fi->flags, &fi->fh);
}

static int fs_release(const char *path, struct fuse_file_info *fi)
{
    (void)path;
    struct session *session = active_session();
    int rc = okfs_release(session->config->engine, handle(fi));
    /* libfuse ignores release's errno; do not silently report a clean helper
     * exit if the engine could not finalize an open handle. */
    if (rc < 0) {
        int expected = 0;
        atomic_compare_exchange_strong(&session->release_error, &expected, -rc);
    }
    return rc;
}

static int fs_mknod(const char *path, mode_t mode, dev_t device)
{
    (void)device;
    if (!S_ISREG(mode))
        return -ENOTSUP;
    struct fuse_file_info fi = { .flags = O_CREAT | O_EXCL | O_WRONLY };
    int rc = fs_create(path, mode, &fi);
    return rc ? rc : fs_release(path, &fi);
}

static int io_result(ssize_t rc, size_t size)
{
    /* FUSE callback result is int, POSIX engine result is ssize_t. */
    return rc < -INT_MAX || rc > INT_MAX || (rc >= 0 && (size_t)rc > size) ? -EIO : (int)rc;
}

static int fs_read(const char *path, char *buf, size_t size, off_t offset,
                   struct fuse_file_info *fi)
{
    (void)path;
    if (size > INT_MAX)
        return -EOVERFLOW;
    return io_result(okfs_read(engine(), handle(fi), buf, size, offset), size);
}

static int fs_write(const char *path, const char *buf, size_t size, off_t offset,
                    struct fuse_file_info *fi)
{
    (void)path;
    if (size > INT_MAX)
        return -EOVERFLOW;
    return io_result(okfs_write(engine(), handle(fi), buf, size, offset), size);
}

static int fs_flush(const char *path, struct fuse_file_info *fi)
{
    (void)path;
    return okfs_flush(engine(), handle(fi));
}

static int fs_fsync(const char *path, int datasync, struct fuse_file_info *fi)
{
    (void)path;
    return okfs_fsync(engine(), handle(fi), datasync);
}

static int fs_mkdir(const char *path, mode_t mode) { return okfs_mkdir(engine(), path, mode); }
static int fs_unlink(const char *path) { return okfs_unlink(engine(), path); }
static int fs_rmdir(const char *path) { return okfs_rmdir(engine(), path); }

static int fs_rename(const char *from, const char *to, unsigned int flags)
{
    /* No racy pre-check to emulate exclusive or exchange rename. */
    if (flags)
        return -ENOTSUP;
    return okfs_rename(engine(), from, to);
}

static int fs_truncate(const char *path, off_t size, struct fuse_file_info *fi)
{
    return okfs_truncate(engine(), path, handle(fi), size);
}

static int fs_chmod(const char *path, mode_t mode, struct fuse_file_info *fi)
{
    return okfs_chmod(engine(), path, handle(fi), mode);
}

static int fs_utimens(const char *path, const struct timespec times[2], struct fuse_file_info *fi)
{
    return okfs_utimens(engine(), path, handle(fi), times);
}

static const struct fuse_operations operations = {
    .init = fs_init,
    .getattr = fs_getattr,
    .opendir = fs_opendir,
    .readdir = fs_readdir,
    .releasedir = fs_releasedir,
    .statfs = fs_statfs,
    .open = fs_open,
    .create = fs_create,
    .mknod = fs_mknod,
    .read = fs_read,
    .write = fs_write,
    .flush = fs_flush,
    .fsync = fs_fsync,
    .release = fs_release,
    .mkdir = fs_mkdir,
    .unlink = fs_unlink,
    .rmdir = fs_rmdir,
    .rename = fs_rename,
    .truncate = fs_truncate,
    .chmod = fs_chmod,
    .utimens = fs_utimens,
};

static int make_options(char *options, size_t size, const char *name)
{
    if (!name || !*name)
        name = "OKDisk";
    if (strlen(name) > 255)
        return ENAMETOOLONG;
    /* The name is data, never a source of additional libfuse options. */
    for (const unsigned char *p = (const unsigned char *)name; *p; ++p)
        if (*p < 0x20 || *p == 0x7f || *p == ',' || *p == '\\' || *p == '/' || *p == ':')
            return EINVAL;
    int written = snprintf(options, size,
                           "backend=fskit,nodev,nosuid,default_permissions,quiet,volname=%s",
                           name);
    return written < 0 || (size_t)written >= size ? EOVERFLOW : 0;
}

static int run_session(const struct fuse_binding *binding, const struct okfuse_driver_config *config,
                       char *options, char *err, size_t size)
{
    struct session session = { .config = config, .binding = binding };
    char *argv[] = { "okdisk-fuse", "-o", options, NULL };
    struct fuse_args args = FUSE_ARGS_INIT(3, argv);
    struct libfuse_version version = {
        .major = FUSE_MAJOR_VERSION, .minor = FUSE_MINOR_VERSION, .hotfix = FUSE_HOTFIX_VERSION,
        .darwin_extensions_enabled = FUSE_DARWIN_ENABLE_EXTENSIONS,
    };
    struct fuse_loop_config *loop_config = binding->loop_create();
    if (!loop_config)
        return failure(err, size, ENOMEM, "Could not configure the macFUSE dispatch loop.");
    binding->loop_set_threads(loop_config, 8);
    context_fn = binding->get_context;
    /* Use the entry point selected by the pinned SDK's fuse_new() wrapper. Do
     * not use fuse_main(): after dispatch stops its implicit fuse_unmount()
     * can force-unmount an exited session. The launcher requests normal eject
     * while this loop is alive, and owns signal handling and drain. */
    struct fuse *f = binding->new_versioned(&args, &operations, sizeof(operations), &version, &session);
    binding->free_args(&args);
    const char *stage = "setup";
    int rc = -1;
    if (f) {
        stage = "mount";
        rc = binding->mount_fs(f, config->mountpoint);
        if (!rc) {
            stage = "dispatch";
            /* The Darwin loop starts the asynchronous FSKit mount on its
             * first receive; no daemonization and no libfuse signal handler. */
            rc = binding->loop(f, loop_config);
        }
        binding->destroy(f);
    }
    binding->loop_destroy(loop_config);
    context_fn = NULL;

    int release_rc = atomic_load(&session.release_error);
    if (release_rc)
        return failure(err, size, release_rc, "OKDisk could not finalize a file handle: %s", strerror(release_rc));
    if (rc || !atomic_load(&session.initialized))
        return failure(err, size, EIO,
                       "macFUSE FSKit session failed (%s: libfuse status %d, initialized: %s). "
                       "Check the installed macFUSE FSKit extension and helper log; no fallback was used.",
                       stage, rc, atomic_load(&session.initialized) ? "yes" : "no");
    return 0;
}

int okfuse_driver_run(const struct okfuse_driver_config *config, char *err, size_t size)
{
    if (err && size)
        *err = '\0';
    if (!config || !config->engine || !config->mountpoint || config->mountpoint[0] != '/' ||
        strcmp(config->mountpoint, "/") == 0)
        return failure(err, size, EINVAL, "An engine and designated absolute mountpoint are required.");
    if (geteuid() == 0 || getuid() != geteuid())
        return failure(err, size, EACCES, "Run the FSKit helper as the logged-in user, not as root.");
    char options[512];
    int rc = make_options(options, sizeof(options), config->volume_name);
    if (rc)
        return failure(err, size, rc, "Invalid OKDisk volume name.");
    rc = pthread_mutex_trylock(&session_lock);
    if (rc)
        return failure(err, size, rc, "A FUSE session is already running in this helper.");

    struct fuse_binding binding = {0};
    rc = runtime_open(&binding, err, size);
    if (!rc) {
        rc = run_session(&binding, config, options, err, size);
        dlclose(binding.image);
    }
    pthread_mutex_unlock(&session_lock);
    return rc;
}
