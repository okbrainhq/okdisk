/* Standalone dispatch harness, not part of the helper or a mount substitute. */
#include "driver.c"
#include <assert.h>

static struct fuse_context fuse_context;
static struct okfs { int exercised; } fixture;
static const okfs_handle file_id = UINT64_C(0xf123456789abcdef);
static const okfs_handle dir_id = UINT64_C(0x8000000100000000);
static const off_t position = (off_t)1 << 42;
static const char bytes[] = {0, 'A', '\0', 'B', 0x7f};
static unsigned ready_count, feature_changes;
static enum { OK, NO_INIT, LOOP_FAILED, DIRTY_RELEASE } scenario;
static void check(okfs *e) { assert(e == &fixture); ++e->exercised; }

int okfs_getattr(okfs *e, const char *p, okfs_handle h, struct stat *out)
{
    check(e);
    if (p && strcmp(p, "/missing") == 0) return -ENOENT;
    assert((!p && h == file_id) || (p && strcmp(p, "/") == 0 && !h));
    *out = (struct stat){.st_size = position, .st_mode = S_IFREG | 0640};
    return 0;
}
int okfs_opendir(okfs *e, const char *p, okfs_handle *h)
{ check(e); assert(strcmp(p, "/") == 0); *h = dir_id; return 0; }
int okfs_readdir(okfs *e, okfs_handle h, off_t offset, okfs_emit emit, void *arg)
{
    check(e); assert(h == dir_id && offset >= 0 && offset <= 3);
    const char *entries[] = {".", "..", "item"};
    struct stat st = {.st_mode = S_IFDIR | 0750};
    while (offset < 3) {
        const char *name = entries[offset++];
        if (emit(arg, name, &st, offset)) break;
    }
    return 0;
}
int okfs_releasedir(okfs *e, okfs_handle h)
{ check(e); assert(h == dir_id); return 0; }
int okfs_statfs(okfs *e, struct statvfs *out)
{ check(e); *out = (struct statvfs){.f_bsize = 4096, .f_bavail = 42}; return 0; }
int okfs_open(okfs *e, const char *p, int flags, okfs_handle *h)
{ check(e); assert(strcmp(p, "/item") == 0 && flags == (O_RDWR | O_APPEND)); *h = file_id; return 0; }
int okfs_create(okfs *e, const char *p, mode_t mode, int flags, okfs_handle *h)
{
    check(e);
    assert(strcmp(p, "/item") == 0 && (mode & 0777) == 0640);
    assert(flags == (O_CREAT | O_EXCL | O_WRONLY));
    *h = file_id;
    return 0;
}
ssize_t okfs_read(okfs *e, okfs_handle h, void *out, size_t sz, off_t off)
{
    check(e); assert(h == file_id && sz == sizeof(bytes));
    if (!off) return -ESTALE;
    assert(off == position); memcpy(out, bytes, sz); return (ssize_t)sz;
}
ssize_t okfs_write(okfs *e, okfs_handle h, const void *buf, size_t sz, off_t off)
{
    check(e); assert(h == file_id && sz == sizeof(bytes) && off == position);
    assert(memcmp(buf, bytes, sz) == 0); return (ssize_t)sz;
}
int okfs_flush(okfs *e, okfs_handle h)
{ check(e); assert(h == file_id); return -ENOSPC; }
int okfs_fsync(okfs *e, okfs_handle h, int datasync)
{ check(e); assert(h == file_id && datasync == 1); return -EAGAIN; }
int okfs_release(okfs *e, okfs_handle h)
{ check(e); assert(h == file_id); return scenario == DIRTY_RELEASE ? -ENOSPC : 0; }
int okfs_mkdir(okfs *e, const char *p, mode_t mode)
{ check(e); assert(strcmp(p, "/dir") == 0 && mode == 0750); return 0; }
int okfs_unlink(okfs *e, const char *p)
{ check(e); assert(strcmp(p, "/item") == 0); return -EPERM; }
int okfs_rmdir(okfs *e, const char *p)
{ check(e); assert(strcmp(p, "/dir") == 0); return -ENOTEMPTY; }
int okfs_rename(okfs *e, const char *p, const char *q)
{ check(e); assert(strcmp(p, "/item") == 0 && strcmp(q, "/dir/item") == 0); return 0; }
int okfs_truncate(okfs *e, const char *p, okfs_handle h, off_t n)
{ check(e); assert(!p && h == file_id && n == position); return 0; }
int okfs_chmod(okfs *e, const char *p, okfs_handle h, mode_t mode)
{ check(e); assert(h == 0 && strcmp(p, "/item") == 0 && mode == 0644); return -EACCES; }
int okfs_utimens(okfs *e, const char *p, okfs_handle h, const struct timespec times[2])
{
    check(e);
    assert(!p && h == file_id && times[0].tv_nsec == UTIME_OMIT && times[1].tv_nsec == 230);
    return 0;
}

struct fill_state { off_t cookie; unsigned limit, entered; };
static int fill(void *opaque, const char *name, const struct stat *st, off_t off,
                enum fuse_fill_dir_flags flags)
{
    struct fill_state *s = opaque;
    assert(st && st->st_mode == (S_IFDIR | 0750) && !flags);
    assert(off == s->cookie + 1);
    const char *names[] = {".", "..", "item"};
    assert(off > 0 && off <= 3 && strcmp(name, names[off - 1]) == 0);
    if (s->entered == s->limit) return 1;
    ++s->entered; s->cookie = off;
    return 0;
}
static struct fuse_context *get_context_fixture(void) { return &fuse_context; }
static void unset_feature_fixture(struct fuse_conn_info *conn, uint64_t flag)
{
    assert(flag & FUSE_CAP_WRITEBACK_CACHE);
    conn->want_ext &= ~flag;
    ++feature_changes;
}
static void ready(void *arg) { assert(arg == &ready_count); ++ready_count; }

static struct fuse { int state; } fuse_fixture;
static struct fuse_loop_config { unsigned workers; } loop_fixture;
static const struct fuse_operations *registered_ops;
static void *registered_data;
static struct fuse *new_fixture(struct fuse_args *args, const struct fuse_operations *ops,
                               size_t size, struct libfuse_version *abi, void *data)
{
    assert(args->argc == 3 && args->argv[3] == NULL && strcmp(args->argv[1], "-o") == 0);
    assert(strncmp(args->argv[2], "backend=fskit,", 14) == 0);
    assert(strstr(args->argv[2], "volname=Scratch Volume") && !strstr(args->argv[2], ",local,"));
    assert(size == sizeof(*ops) && abi->major == 3 && abi->minor == 18 && abi->hotfix == 3);
    assert(!abi->darwin_extensions_enabled && !abi->padding);
    assert(fuse_fixture.state == 0);
    fuse_fixture.state = 1;
    registered_ops = ops;
    registered_data = data;
    return &fuse_fixture;
}
static void free_args_fixture(struct fuse_args *args) { assert(args->argc == 3); }
static int mount_fixture(struct fuse *f, const char *point)
{
    assert(f == &fuse_fixture && f->state == 1 && strcmp(point, "/scratch path/never-mounted") == 0);
    f->state = 2;
    return 0;
}
static void destroy_fixture(struct fuse *f)
{
    assert(f == &fuse_fixture && f->state == 3);
    f->state = 0;
}
static struct fuse_loop_config *create_loop_fixture(void) { return &loop_fixture; }
static void set_threads_fixture(struct fuse_loop_config *cfg, unsigned threads)
{ assert(cfg == &loop_fixture); cfg->workers = threads; }
static void destroy_loop_fixture(struct fuse_loop_config *cfg)
{ assert(cfg == &loop_fixture); cfg->workers = 0; }

static int dispatch(struct fuse *f, struct fuse_loop_config *loop)
{
    assert(f == &fuse_fixture && f->state == 2 && loop == &loop_fixture && loop->workers == 8);
    f->state = 3;
    const struct fuse_operations *ops = registered_ops;
    void *data = registered_data;
    if (scenario == NO_INIT) return 0;
    fuse_context.private_data = data;
    struct fuse_conn_info conn = {.want_ext = FUSE_CAP_WRITEBACK_CACHE};
    struct fuse_config config = {.attr_timeout = 1, .entry_timeout = 1};
    assert(ops->init(&conn, &config) == data);
    assert(!conn.want_ext && !config.attr_timeout && !config.entry_timeout && config.nullpath_ok);
    if (scenario == LOOP_FAILED) return 8;
    assert(ops->init(&conn, &config) == data); /* readiness remains one-shot */
    struct stat st;
    assert(ops->getattr("/missing", &st, NULL) == -ENOENT);
    assert(ops->getattr("/", &st, NULL) == 0 && st.st_size == position);
    struct fuse_file_info di = {0};
    assert(ops->opendir("/", &di) == 0 && di.fh == dir_id);
    struct fill_state listing = {.limit = 1};
    assert(ops->readdir(NULL, &listing, fill, 0, &di, 0) == 0 && listing.cookie == 1);
    listing.limit = 3;
    assert(ops->readdir(NULL, &listing, fill, listing.cookie, &di, 0) == 0);
    assert(listing.entered == 3 && listing.cookie == 3);
    assert(ops->releasedir(NULL, &di) == 0);
    struct statvfs fs;
    assert(ops->statfs("/", &fs) == 0 && fs.f_bavail == 42);
    struct fuse_file_info fi = {.flags = O_RDWR | O_APPEND};
    assert(ops->open("/item", &fi) == 0 && fi.fh == file_id);
    assert(ops->getattr(NULL, &st, &fi) == 0);
    char buf[sizeof(bytes)];
    assert(ops->read(NULL, buf, sizeof(buf), position, &fi) == sizeof(buf));
    assert(memcmp(buf, bytes, sizeof(buf)) == 0);
    assert(ops->read(NULL, buf, sizeof(buf), 0, &fi) == -ESTALE);
    assert(ops->read(NULL, buf, (size_t)INT_MAX + 1, 0, &fi) == -EOVERFLOW);
    assert(ops->write(NULL, buf, sizeof(buf), position, &fi) == sizeof(buf));
    assert(ops->flush(NULL, &fi) == -ENOSPC);
    assert(ops->fsync(NULL, 1, &fi) == -EAGAIN);
    assert(ops->truncate(NULL, position, &fi) == 0);
    assert(ops->chmod("/item", 0644, NULL) == -EACCES);
    const struct timespec times[2] = {{.tv_nsec = UTIME_OMIT}, {.tv_sec = 17, .tv_nsec = 230}};
    assert(ops->utimens(NULL, times, &fi) == 0);
    assert(ops->release(NULL, &fi) == (scenario == DIRTY_RELEASE ? -ENOSPC : 0));
    if (scenario == DIRTY_RELEASE) return 0;
    assert(ops->mknod("/item", S_IFIFO | 0640, 0) == -ENOTSUP);
    assert(ops->mknod("/item", S_IFREG | 0640, 0) == 0);
    fi = (struct fuse_file_info){.flags = O_CREAT | O_EXCL | O_WRONLY};
    assert(ops->create("/item", 0640, &fi) == 0 && fi.fh == file_id);
    assert(ops->release(NULL, &fi) == 0);
    assert(ops->mkdir("/dir", 0750) == 0);
    assert(ops->rename("/item", "/dir/item", RENAME_NOREPLACE) == -ENOTSUP);
    assert(ops->rename("/item", "/dir/item", 0) == 0);
    assert(ops->unlink("/item") == -EPERM && ops->rmdir("/dir") == -ENOTEMPTY);
    return 0;
}

int main(int argc, char **argv)
{
    struct fuse_binding binding = {
        .new_versioned = new_fixture, .mount_fs = mount_fixture, .loop = dispatch,
        .destroy = destroy_fixture, .free_args = free_args_fixture, .loop_create = create_loop_fixture,
        .loop_set_threads = set_threads_fixture, .loop_destroy = destroy_loop_fixture,
        .get_context = get_context_fixture,
        .unset_feature = unset_feature_fixture,
    };
    const struct okfuse_driver_config config = {
        .engine = &fixture, .mountpoint = "/scratch path/never-mounted", .volume_name = "Scratch Volume",
        .initialized = ready, .initialized_arg = &ready_count,
    };
    char options[512], err[1024];
    assert(make_options(options, sizeof(options), "test,backend=auto") == EINVAL);
    assert(make_options(options, sizeof(options), "test\\054backend=auto") == EINVAL);
    assert(make_options(options, sizeof(options), config.volume_name) == 0);
    assert(run_session(&binding, &config, options, err, sizeof(err)) == 0);
    assert(ready_count == 1 && feature_changes == 2 && fixture.exercised > 20);
    scenario = NO_INIT;
    assert(run_session(&binding, &config, options, err, sizeof(err)) == EIO && ready_count == 1);
    scenario = LOOP_FAILED;
    assert(run_session(&binding, &config, options, err, sizeof(err)) == EIO && ready_count == 2);
    scenario = DIRTY_RELEASE;
    assert(run_session(&binding, &config, options, err, sizeof(err)) == ENOSPC && ready_count == 3);
    assert(okfuse_driver_run(NULL, err, sizeof(err)) == EINVAL && *err);
    assert(io_result(6, 5) == -EIO);
    assert(!file_digest_matches("/dev/null", FUSE_LIB_SHA256));
    assert(bind_image(&binding, "/usr/lib/libSystem.B.dylib", err, sizeof(err)) == ENOEXEC);

    int probe = okfuse_driver_probe(err, sizeof(err));
    if (probe) {
        assert(*err);
        printf("Host runtime unavailable: %s (errno=%d)\n", err, probe);
        if (geteuid() != 0) assert(okfuse_driver_run(&config, err, sizeof(err)) == probe);
        assert(ready_count == 3);
    } else {
        puts("Host runtime available; test harness never mounts.");
    }
    /* An explicitly supplied unpacked official library is only loaded for
     * symbol/ABI checks. It is never used to start a FUSE session. */
    if (argc == 2) {
        char path[PATH_MAX];
        assert(realpath(argv[1], path) && file_digest_matches(path, FUSE_LIB_SHA256));
        int status = bind_image(&binding, path, err, sizeof(err));
        if (status) fprintf(stderr, "%s\n", err);
        assert(status == 0);
        char *argsv[] = {"okdisk-fuse", "-o", options, NULL};
        struct fuse_args args = FUSE_ARGS_INIT(3, argsv);
        struct libfuse_version version = {.major = 3, .minor = 18, .hotfix = 3};
        struct fuse *f = binding.new_versioned(&args, &operations, sizeof(operations), &version, NULL);
        assert(f);
        binding.free_args(&args);
        binding.destroy(f);
        dlclose(binding.image);
        puts("Authenticated official libfuse3 payload bound; real versioned setup/teardown passed without mounting.");
    }
    puts("macFUSE dispatch harness passed (no mount attempted).");
    return 0;
}
