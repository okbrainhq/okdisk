/* Standalone controller test. Only this translation unit sees the simulated
 * mount table; the packaged acceptance observer always reads Darwin's table. */
#include <sys/mount.h>
#include <assert.h>

static int simulated_getfsstat(struct statfs *, int, int);
#define getfsstat simulated_getfsstat
#include "../client/mounts.c"
#undef getfsstat

static struct statfs row;
static bool present;

static int simulated_getfsstat(struct statfs *table, int size, int flags) {
    assert(flags == MNT_NOWAIT);
    if (table) {
        assert(size >= 2 * (int)sizeof(*table));
        table[0] = (struct statfs){.f_mntonname = "/"};
        if (present) table[1] = row;
    }
    return present ? 2 : 1;
}

/* The HTTP-side helpers are covered by the real client tests; this executable
 * only supplies their narrow behavior for this one valid fixture selection. */
bool remote_path(char *path, bool browse) { return browse && !strcmp(path, "parent/Test folder"); }
void json_string(FILE *f, const char *s) { fprintf(f, "\"%s\"", s); }

atomic_bool stopping;
uint64_t now_ms(void) {
    return clock_gettime_nsec_np(CLOCK_MONOTONIC) / 1000000;
}
int nonblocking(int fd) {
    int flags = fcntl(fd, F_GETFL);
    return flags < 0 ? -1 : fcntl(fd, F_SETFL, flags | O_NONBLOCK);
}

static const struct volume_identity fixture_id = {
    .source = "macfuse://12345678-1234-1234-abcd-123456789abc", .fsid = {{147, -3}}
};

static int fixture_worker(void) {
    struct volume_lease v;
    assert(pread(0, &v, sizeof(v), 0) == sizeof(v));
    assert(!strcmp(v.magic, VOLUME_LEASE));
    v.identity = fixture_id;
    v.status = VOLUME_READY;
    assert(pwrite(0, &v, sizeof(v), 0) == sizeof(v));
    char line[VOLUME_READY_SIZE + 1];
    volume_ready_line(line, v.token);
    assert(write(1, line, VOLUME_READY_SIZE) == VOLUME_READY_SIZE);
    for (unsigned i = 0; i < 500; i++) {
        uint8_t request;
        assert(pread(0, &request, 1, offsetof(struct volume_lease, request)) == 1);
        if (request) {
            uint8_t status = VOLUME_CLEAN;
            assert(pwrite(0, &status, 1, offsetof(struct volume_lease, status)) == 1);
            return 0;
        }
        usleep(10000);
    }
    return 1;
}

static void expect_phase(struct mount *m, enum phase phase) {
    for (unsigned i = 0; i < 200; i++) {
        mounts_tick();
        if (m->phase == phase) return;
        usleep(10000);
    }
    fprintf(stderr, "expected %s, got %s: %s\n", phases[phase], phases[m->phase], m->message);
    abort();
}

int main(int argc, char **argv) {
    if (argc == 13 && !strcmp(argv[1], "--host")) return fixture_worker();
    assert(argc == 3);
    assert(realpath(argv[0], executable));
    assert(realpath(argv[1], root));
    root_fd = open(root, O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    assert(root_fd >= 0);
    const struct endpoint ep = {.ip = "127.0.0.1", .port = 43210};
    unsigned id;
    const char *error;
    assert(mount_start(&ep, "0123456789abcdef0123456789abcdef", "parent/Test folder", "Test folder", &id, &error) == 202);
    struct mount *m = &records[0];
    assert(m->id == id && m->phase == STARTING && !strcmp(m->point, argv[2]));
    row = (struct statfs){.f_owner = geteuid(), .f_flags = MNT_NOSUID | MNT_NODEV,
                          .f_flags_ext = MNT_EXT_FSKIT, .f_fsid = fixture_id.fsid};
    strlcpy(row.f_mntonname, m->point, sizeof(row.f_mntonname));
    strlcpy(row.f_mntfromname, fixture_id.source, sizeof(row.f_mntfromname));
    strlcpy(row.f_fstypename, "macfuse", sizeof(row.f_fstypename));
    present = true;
    const struct statfs positive = row;
    expect_phase(m, MOUNTED);
    row.f_fsid.val[1]++;
    expect_phase(m, FAILED);
    row = positive;
    expect_phase(m, MOUNTED);
    row.f_mntfromname[sizeof(VOLUME_SOURCE_PREFIX) - 1] = '0';
    expect_phase(m, FAILED);
    row = positive;
    expect_phase(m, MOUNTED);
    row.f_owner ^= 1;
    expect_phase(m, FAILED);
    row = positive;
    expect_phase(m, MOUNTED);
    row.f_flags |= MNT_ASYNC;
    expect_phase(m, FAILED);
    row = positive;
    expect_phase(m, MOUNTED);
    assert(mount_stop(id, &error) == 202);
    present = false;
    expect_phase(m, STOPPED);
    assert(m->lease == -1 && access(m->point, F_OK) == -1 && errno == ENOENT);
    close(root_fd);
    puts("PASS: simulated FSKit records on the active mount controller (no OS mount)");
}
