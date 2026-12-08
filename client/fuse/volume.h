#ifndef OKDISK_FUSE_VOLUME_H
#define OKDISK_FUSE_VOLUME_H

/* Private wire format: an exclusive lease inherited on stdin, plus a one-shot
 * READY record on an anonymous pipe. Never open a lease named by a request. */
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mount.h>
#include <unistd.h>
#include <uuid/uuid.h>

#define VOLUME_LEASE "okdisk-fskit-lease-v1"
#define VOLUME_NAMESPACE "okdisk-fskit-"
#define VOLUME_SOURCE_PREFIX "macfuse://"
#define VOLUME_NAME_MAX 72
#define VOLUME_KEY_LEN 64
#define VOLUME_TOKEN_LEN 32
#define VOLUME_READY_SIZE (6 + VOLUME_TOKEN_LEN + 1)
#define VOLUME_EXIT_RUNTIME 3

enum volume_status {
    VOLUME_STARTING, VOLUME_READY, VOLUME_BUSY, VOLUME_EJECT_DENIED,
    VOLUME_DIRTY, VOLUME_FAILED, VOLUME_RUNTIME, VOLUME_CLEAN
};
struct volume_identity {
    char source[sizeof(VOLUME_SOURCE_PREFIX) + 36];
    fsid_t fsid;
};
struct volume_lease {
    char magic[sizeof(VOLUME_LEASE)];
    char host[46], dir[33], path[1025], name[VOLUME_NAME_MAX];
    char token[VOLUME_TOKEN_LEN + 1];
    struct volume_identity identity;
    uint64_t dev, ino;
    unsigned port;
    uint8_t request, status, acknowledged;
};

static inline bool volume_hex(const char *s, size_t n) {
    return strnlen(s, n + 1) == n && strspn(s, "0123456789abcdef") == n;
}

static inline void volume_token(char token[VOLUME_TOKEN_LEN + 1]) {
    static const char hex[] = "0123456789abcdef";
    unsigned char bytes[VOLUME_TOKEN_LEN / 2];
    arc4random_buf(bytes, sizeof(bytes));
    for (size_t i = 0; i < sizeof(bytes); ++i) {
        token[2*i] = hex[bytes[i] >> 4];
        token[2*i+1] = hex[bytes[i] & 15];
    }
    token[VOLUME_TOKEN_LEN] = 0;
}

static inline void volume_ready_line(char line[VOLUME_READY_SIZE + 1], const char *token) {
    snprintf(line, VOLUME_READY_SIZE + 1, "READY %.32s\n", token);
}

static inline bool volume_name_valid(const char *name) {
    if (strncmp(name, "OKDisk - ", 9)) return false;
    for (size_t i = 9; i < VOLUME_NAME_MAX; i++) {
        unsigned char c = (unsigned char)name[i];
        if (!c) return i > 9;
        if (!(c == ' ' || c == '-' || (c >= '0' && c <= '9') ||
              (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z'))) return false;
    }
    return false;
}

static inline bool volume_source_valid(const char *source) {
    uuid_t id;
    size_t n = sizeof(VOLUME_SOURCE_PREFIX) - 1;
    return !strncmp(source, VOLUME_SOURCE_PREFIX, n) && strlen(source + n) == 36 && !uuid_parse(source + n, id);
}

static inline bool volume_flags_ok(unsigned flags) {
    const unsigned required = MNT_NOSUID | MNT_NODEV;
    return (flags & required) == required && !(flags & (MNT_RDONLY | MNT_ASYNC | MNT_DONTBROWSE | MNT_AUTOMOUNTED));
}

static inline bool volume_fs_matches(const struct statfs *fs, const char *point,
                                     const struct volume_identity *identity) {
    return !strcmp(point, fs->f_mntonname) && fs->f_owner == geteuid() &&
           !strcmp(fs->f_fstypename, "macfuse") && (fs->f_flags_ext & MNT_EXT_FSKIT) &&
           volume_source_valid(fs->f_mntfromname) &&
           (!identity || (*identity->source && !strcmp(identity->source, fs->f_mntfromname) &&
                          !memcmp(&fs->f_fsid, &identity->fsid, sizeof(fsid_t))));
}

/* Match a single cached OS record, never walk the mounted contents. A NULL
 * identity is only for the helper's first snapshot after protocol init. An
 * empty identity supplied by the controller can never claim a mount. */
enum volume_match { VOLUME_UNKNOWN = -1, VOLUME_ABSENT, VOLUME_OURS, VOLUME_OTHER };
static inline enum volume_match volume_at(const char *point, const struct volume_identity *identity,
                                          struct statfs *found) {
    int n = getfsstat(NULL, 0, MNT_NOWAIT);
    if (n <= 0 || n > 8192) return VOLUME_UNKNOWN;
    int cap = n + 16;
    struct statfs *table = calloc((size_t)cap, sizeof(*table));
    if (!table) return VOLUME_UNKNOWN;
    n = getfsstat(table, (int)((size_t)cap * sizeof(*table)), MNT_NOWAIT);
    enum volume_match match = n <= 0 || n >= cap ? VOLUME_UNKNOWN : VOLUME_ABSENT;
    for (int i = 0; i < n && n < cap; ++i) {
        const struct statfs *m = &table[i];
        if (strcmp(point, m->f_mntonname)) continue;
        if (match != VOLUME_ABSENT || !volume_fs_matches(m, point, identity)) { match = VOLUME_OTHER; break; }
        match = VOLUME_OURS;
        if (found) *found = *m;
    }
    free(table);
    return match;
}
#endif
