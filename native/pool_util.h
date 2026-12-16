/* pool_util.h - helpers of the shared-directory module: ids, logical paths, the placement hash,
 * atomic files and logging. Rules mirror linux/pool (names.go, paths.go, place.go, registry.go). */
#ifndef OKDISK_POOL_UTIL_H
#define OKDISK_POOL_UTIL_H

#include <stddef.h>
#include <stdint.h>

#define POOL_ID_LEN 32
#define POOL_MAX_PATH 1024     /* OKD_MAX_PATH */
#define POOL_MAX_SEGMENT 255
#define POOL_MAX_NAME 180      /* MaxPoolNameBytes */
#define POOL_RESERVED_PREFIX ".okdisk-pool/"
#define POOL_MAX_SEQ 2147483647LL
#define POOL_FALLBACK_ID_CHARS 8

/* 32 lowercase hex characters. */
int pool_valid_id(const char *s);
/* A fresh random id (32 lowercase hex + NUL). 0 on success. */
int pool_new_id(char out[POOL_ID_LEN + 1]);

/* The core's valid_logical_path (paths.go ValidPath). */
int pool_valid_path(const char *p);
/* ValidatePoolName: NULL when valid, else the reason. */
const char *pool_name_problem(const char *name);
int pool_reserved_name(const char *name);

/* Parent folder of path into out ("" at the root); returns a pointer to the last segment. */
const char *pool_split(const char *path, char *parent, size_t cap);
/* Length of the stem of a file name (name up to its first '.', unless the name starts with '.'). */
size_t pool_stem_len(const char *name);
/* First n segments of folder (all when n <= 0 or fewer). */
void pool_first_segments(const char *folder, int n, char *out, size_t cap);
/* path == prefix or below prefix ("" covers everything). */
int pool_path_covers(const char *prefix, const char *path);
/* path lies strictly below folder. */
int pool_path_within(const char *path, const char *folder);

/* The spread score of place.go: first 8 bytes (big endian) of SHA-256(key || 0x00 || dir_id). */
uint64_t pool_spread_score(const char *key, const char *dir_id);
void pool_sha256(const void *data, size_t n, unsigned char out[32]);
typedef struct pool_sha_ctx {
    uint32_t h[8];
    unsigned char buf[64];
    size_t blen;
    uint64_t total;
} pool_sha_ctx;
void pool_sha_init(pool_sha_ctx *c);
void pool_sha_update(pool_sha_ctx *c, const void *data, size_t n);
void pool_sha_final(pool_sha_ctx *c, unsigned char out[32]);
/* SHA-256 (lowercase hex) and size of everything readable from fd, from offset 0. */
int pool_sha256_fd(int fd, char hex[65], long long *size);

long long pool_now(void);

/* Writes data to path atomically: temporary file in the same directory, mode 0600, fsync, rename,
 * fsync of the directory (registry.go AtomicWrite). 0 on success; on failure errno is set and
 * the old file is still in place unless the final directory fsync failed (*replaced = 1). */
int pool_atomic_write(const char *path, const char *data, size_t n, int *replaced);
/* Reads a whole file (at most max bytes). 0 on success, -1 with errno (ENOENT when missing,
 * EFBIG when larger than max). */
int pool_read_file(const char *path, size_t max, char **out, size_t *len);

void pool_log(const char *level, const char *fmt, ...) __attribute__((format(printf, 2, 3)));

/* Bounded copy; returns 0, or -1 when truncated. */
int pool_cpy(char *dst, size_t cap, const char *src);

#endif
