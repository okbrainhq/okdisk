#include "../fuse/volume.h"

#include <assert.h>

int main(void) {
    const char *point = "/private/tmp/okdisk-test/volume";
    const struct volume_identity expected = {
        .source = "macfuse://12345678-1234-1234-1234-123456789abc", .fsid = {{1, 2}}
    };
    struct statfs fs = {.f_owner = geteuid(), .f_flags = MNT_NOSUID | MNT_NODEV,
                       .f_flags_ext = MNT_EXT_FSKIT, .f_fsid = expected.fsid};
    strlcpy(fs.f_mntonname, point, sizeof(fs.f_mntonname));
    strlcpy(fs.f_fstypename, "macfuse", sizeof(fs.f_fstypename));
    strlcpy(fs.f_mntfromname, expected.source, sizeof(fs.f_mntfromname));
    assert(volume_fs_matches(&fs, point, &expected));
    assert(volume_fs_matches(&fs, point, NULL));
    assert(!volume_fs_matches(&fs, point, &(struct volume_identity){0}));
    assert(!volume_fs_matches(&fs, "/private/tmp/okdisk-test", &expected));
    fs.f_owner ^= 1;
    assert(!volume_fs_matches(&fs, point, &expected));
    fs.f_owner ^= 1;
    fs.f_fsid.val[0]++;
    assert(!volume_fs_matches(&fs, point, &expected));
    fs.f_fsid.val[0]--;
    fs.f_mntfromname[sizeof(VOLUME_SOURCE_PREFIX) - 1] = '0';
    assert(!volume_fs_matches(&fs, point, &expected));
    fs.f_mntfromname[sizeof(VOLUME_SOURCE_PREFIX) - 1] = 'z';
    assert(!volume_fs_matches(&fs, point, NULL));
    strlcpy(fs.f_mntfromname, expected.source, sizeof(fs.f_mntfromname));
    fs.f_flags_ext = 0;
    assert(!volume_fs_matches(&fs, point, NULL));
    fs.f_flags_ext = MNT_EXT_FSKIT;
    strlcpy(fs.f_fstypename, "apfs", sizeof(fs.f_fstypename));
    assert(!volume_fs_matches(&fs, point, NULL));
    assert(volume_flags_ok(fs.f_flags));
    assert(!volume_flags_ok(MNT_NOSUID));
    assert(!volume_flags_ok(fs.f_flags | MNT_RDONLY));
    assert(!volume_flags_ok(fs.f_flags | MNT_DONTBROWSE));
    char token[VOLUME_TOKEN_LEN + 1], line[VOLUME_READY_SIZE + 1];
    volume_token(token);
    assert(volume_hex(token, VOLUME_TOKEN_LEN));
    volume_ready_line(line, token);
    assert(strlen(line) == VOLUME_READY_SIZE && line[VOLUME_READY_SIZE - 1] == '\n');
    assert(volume_at(point, &expected, NULL) == VOLUME_ABSENT);
    puts("FSKit mount identity and readiness checks passed; no filesystem attached");
    return 0;
}
