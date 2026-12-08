#include "session.h"
#include "http.h"

#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/acl.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <unistd.h>
#include <uuid/uuid.h>

static int terminated(const char *p, size_t size)
{
    const char *end = memchr(p, 0, size);
    if (!end) return 0;
    for (const char *q = end; q < p + size; q++) if (*q) return 0;
    return 1;
}

static int valid(const struct okdisk_fskit_record *r)
{
    if (memcmp(r->magic, OKDISK_FSKIT_MAGIC, sizeof(r->magic)) ||
        !terminated(r->host, sizeof(r->host)) || !terminated(r->port, sizeof(r->port)) ||
        !terminated(r->directory_id, sizeof(r->directory_id)) ||
        !terminated(r->remote_root, sizeof(r->remote_root)) ||
        !terminated(r->volume_name, sizeof(r->volume_name))) return 0;
    uint8_t addr[16];
    if (inet_pton(AF_INET, r->host, addr) != 1 && inet_pton(AF_INET6, r->host, addr) != 1) return 0;
    if (strspn(r->port, "0123456789") != strlen(r->port)) return 0;
    unsigned long port = strtoul(r->port, NULL, 10);
    if (!port || port > 65535 || strspn(r->directory_id, "0123456789abcdef") != 32) return 0;
    if (strncmp(r->volume_name, "OKDisk - ", 9) || !r->volume_name[9] ||
        strspn(r->volume_name, " ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-") !=
            strlen(r->volume_name)) return 0;
    if (*r->remote_root) {
        for (const char *p = r->remote_root;;) {
            const char *end = strchr(p, '/');
            size_t len = end ? (size_t)(end - p) : strlen(p);
            char name[OKFS_NAME_MAX + 1];
            if (len > OKFS_NAME_MAX) return 0;
            memcpy(name, p, len);
            name[len] = '\0';
            if (!okfs_valid_name(name)) return 0;
            if (!end) break;
            p = end + 1;
        }
    }
    return 1;
}

static int private_file(int fd, const struct stat *st)
{
    if (!S_ISREG(st->st_mode) || (st->st_mode & 07777) != 0600 || st->st_uid != geteuid() || st->st_nlink != 1)
        return EACCES;
    if (st->st_size != sizeof(struct okdisk_fskit_record)) return EINVAL;
    // A named ACL can grant access that is not visible in the POSIX mode.
    acl_t acl = acl_get_fd_np(fd, ACL_TYPE_EXTENDED);
    if (!acl) return errno == ENOENT ? 0 : errno;
    acl_entry_t entry;
    int n = acl_get_entry(acl, ACL_FIRST_ENTRY, &entry);
    int err = n == -1 && errno == EINVAL ? 0 : EACCES; // Darwin: empty ACL has no first entry
    acl_free(acl);
    return err;
}

int okdisk_fskit_session(const char *path, int acquire, int *out,
                         struct okdisk_fskit_record *record, char uuid[37])
{
    if (!out || !record || !uuid) return EINVAL;
    *out = -1;
    memset(record, 0, sizeof(*record));
    uuid[0] = '\0';
    if (!path || *path != '/') return EINVAL;
    const char *base = strrchr(path, '/') + 1;
    if (strlen(base) != 36 + sizeof(OKDISK_FSKIT_SUFFIX) - 1 || strcmp(base + 36, OKDISK_FSKIT_SUFFIX)) return EINVAL;
    char id[37], canonical[37];
    memcpy(id, base, 36);
    id[36] = '\0';
    uuid_t bytes;
    if (uuid_parse(id, bytes)) return EINVAL;
    uuid_unparse_lower(bytes, canonical);
    if (strcmp(id, canonical) || id[14] != '4' || !strchr("89ab", id[19])) return EINVAL;

    int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW_ANY | O_NONBLOCK | O_NOCTTY);
    if (fd < 0) return errno;
    struct stat st;
    int err = fstat(fd, &st) ? errno : private_file(fd, &st);
    if (!err && acquire && flock(fd, LOCK_EX | LOCK_NB)) err = errno;
    struct okdisk_fskit_record tmp = {0};
    if (!err) {
        ssize_t got;
        do { got = pread(fd, &tmp, sizeof(tmp), 0); } while (got < 0 && errno == EINTR);
        err = got < 0 ? errno : got != sizeof(tmp) || !valid(&tmp) ? EINVAL : 0;
    }
    if (!err) err = fstat(fd, &st) ? errno : private_file(fd, &st);
    if (err) {
        close(fd);
    } else {
        *out = fd;
        *record = tmp;
        memcpy(uuid, id, sizeof(id));
    }
    return err;
}
