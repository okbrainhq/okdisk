#include "../volume.h"
#include <assert.h>

int main(void) {
    const char *point = "/private/tmp/OKDisk volume";
    const char *source = "/private/tmp/OKDisk sessions/a.okdisk-session";
    struct volume_identity identity = {.type = "samplefs", .fsid = {{1, 2}}, .pinned = true};
    struct statfs fs = {.f_flags_ext = MNT_EXT_FSKIT, .f_fsid = {{1, 2}}, .f_owner = geteuid()};
    strlcpy(fs.f_mntonname, point, sizeof(fs.f_mntonname));
    strlcpy(fs.f_mntfromname, "file:///private/tmp/OKDisk%20sessions/a.okdisk-session", sizeof(fs.f_mntfromname));
    strlcpy(fs.f_fstypename, "samplefs", sizeof(fs.f_fstypename));
    assert(volume_identity_matches(&fs, point, source, &identity));
    assert(!volume_identity_matches(&fs, "/unrelated", source, &identity));
    assert(!volume_identity_matches(&fs, point, "/private/tmp/OKDisk sessions/b.okdisk-session", &identity));
    fs.f_fsid.val[1]++;
    assert(!volume_identity_matches(&fs, point, source, &identity));
    identity.pinned = false;
    assert(volume_identity_matches(&fs, point, source, &identity));
    fs.f_owner++;
    assert(!volume_identity_matches(&fs, point, source, &identity));
    fs.f_owner--;
    fs.f_flags_ext = 0;
    assert(!volume_identity_matches(&fs, point, source, &identity));
    fs.f_flags_ext = MNT_EXT_FSKIT;
    strlcpy(fs.f_fstypename, "wrongfs", sizeof(fs.f_fstypename));
    assert(!volume_identity_matches(&fs, point, source, &identity));
    assert(!filesystem_source_equals("file://remote/private/tmp/OKDisk%20sessions/a.okdisk-session", source));
    assert(!filesystem_source_equals("file:///private/tmp/OKDisk%20sessions/a.okdisk-session?other", source));
    assert(filesystem_source_equals(source, source));
    assert(volume_flags_ok(MNT_NOSUID | MNT_NODEV | MNT_NOEXEC));
    assert(!volume_flags_ok(MNT_NOSUID | MNT_NODEV));
    assert(!volume_flags_ok(MNT_NOSUID | MNT_NODEV | MNT_NOEXEC | MNT_RDONLY));
    assert(!volume_flags_ok(MNT_NOSUID | MNT_NODEV | MNT_NOEXEC | MNT_DONTBROWSE));
}
