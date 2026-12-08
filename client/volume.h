#ifndef OKDISK_VOLUME_H
#define OKDISK_VOLUME_H
#include "filesystem.h"
#include <string.h>
#include <unistd.h>

struct volume_identity {
    char type[MFSTYPENAMELEN];
    fsid_t fsid;
    bool pinned;
};

static inline bool volume_identity_matches(const struct statfs *fs, const char *point,
                                           const char *resource, const struct volume_identity *identity) {
    return fs->f_owner == geteuid() && (fs->f_flags_ext & MNT_EXT_FSKIT) &&
        !strcmp(point, fs->f_mntonname) && !strcmp(identity->type, fs->f_fstypename) &&
        filesystem_source_equals(fs->f_mntfromname, resource) &&
        (!identity->pinned || !memcmp(&fs->f_fsid, &identity->fsid, sizeof(fsid_t)));
}

static inline bool volume_flags_ok(uint32_t flags) {
    const uint32_t protections = MNT_NOSUID | MNT_NODEV | MNT_NOEXEC;
    return (flags & protections) == protections && !(flags & (MNT_RDONLY | MNT_DONTBROWSE));
}
#endif
