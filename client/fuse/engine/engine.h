#ifndef OKDISK_FS_ENGINE_H
#define OKDISK_FS_ENGINE_H

/* Standalone POSIX-like HTTP filesystem API, independent of FUSE. */
#include <stddef.h>
#include <stdint.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#include <sys/types.h>
#include <time.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct okfs okfs;
typedef uint64_t okfs_handle; /* zero is never a live handle */

struct okfs_config {
    const char *host;           /* numeric IPv4 or IPv6 address */
    const char *port;           /* decimal user HTTP listener port */
    const char *directory_id;   /* server directory identifier */
    const char *remote_root;    /* relative path within directory, or NULL/empty */
    uid_t uid;
    gid_t gid;
};

/* Return 0 or negative errno; byte I/O returns a nonnegative byte count or
 * negative errno. Paths are canonical FUSE-style absolute paths, root is "/".
 * Thread-safe on a live engine. File I/O (including pathless I/O) uses the
 * handle, not the callback path. Do not race destroy against calls. */
int okfs_init(const struct okfs_config *, okfs **out);
/* Drain waits for in-flight callbacks. On success, only flush/fsync/release,
 * resume and destroy remain available. An uncertain mutation refuses drain.
 * Destroy also drains and frees only on success; caller still owns on error. */
int okfs_destroy(okfs *);
int okfs_drain(okfs *);
int okfs_resume(okfs *);  /* resume after a cancelled eject; doesn't erase errors */

int okfs_getattr(okfs *, const char *path, okfs_handle, struct stat *);
int okfs_opendir(okfs *, const char *path, okfs_handle *);
/* emit returns nonzero when full; then readdir stops successfully. Pass the
 * last admitted next_offset back to continue the same immutable snapshot.
 * Includes . and ... st/name are borrowed; emit must not call into this engine. */
typedef int (*okfs_emit)(void *, const char *name, const struct stat *, off_t next_offset);
int okfs_readdir(okfs *, okfs_handle, off_t offset, okfs_emit, void *);
int okfs_releasedir(okfs *, okfs_handle);
int okfs_statfs(okfs *, struct statvfs *);

int okfs_open(okfs *, const char *path, int flags, okfs_handle *);
int okfs_create(okfs *, const char *path, mode_t, int flags, okfs_handle *);
ssize_t okfs_read(okfs *, okfs_handle, void *, size_t, off_t);
ssize_t okfs_write(okfs *, okfs_handle, const void *, size_t, off_t);
int okfs_flush(okfs *, okfs_handle);
int okfs_fsync(okfs *, okfs_handle, int datasync);
int okfs_release(okfs *, okfs_handle); /* consumes handle even on I/O error */

int okfs_mkdir(okfs *, const char *path, mode_t);
int okfs_unlink(okfs *, const char *path);
int okfs_rmdir(okfs *, const char *path);
int okfs_rename(okfs *, const char *from, const char *to); /* atomic replace */
int okfs_truncate(okfs *, const char *path, okfs_handle, off_t size);
int okfs_chmod(okfs *, const char *path, okfs_handle, mode_t);
int okfs_utimens(okfs *, const char *path, okfs_handle, const struct timespec times[2]);

#ifdef __cplusplus
}
#endif
#endif
