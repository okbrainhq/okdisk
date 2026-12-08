#ifndef OKDISK_FS_HTTP_H
#define OKDISK_FS_HTTP_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <curl/curl.h>

#define OKFS_PATH_MAX 1024
#define OKFS_NAME_MAX 255
#define OKFS_FILE_MAX INT64_MAX

/* Internal transport returns positive errno. Owned by the engine mutex. */
struct okfs_http {
    CURL *easy;
    char base[128], root[OKFS_PATH_MAX + 1], id[33];
    bool attrs_supported, uncertain;
};
struct okfs_meta {
    bool dir, has_generation, require_generation, unverified, stored_times;
    uint64_t size, generation, guarded_write_limit;
    uint32_t mode, atime, atime_ns, mtime, mtime_ns, ctime, ctime_ns;
    char sha[65];
};
struct okfs_entry { char *name; struct okfs_meta m; };
struct okfs_listing { struct okfs_entry *v; size_t n; uint64_t generation, write_limit; bool unverified; };
struct okfs_capacity {
    uint64_t total_bytes, free_bytes, available_bytes, total_files, free_files, available_files;
};
struct okfs_result { uint64_t generation, size; char sha[65]; bool file; };

bool okfs_valid_name(const char *);
int okfs_http_init(struct okfs_http *, const char *, const char *, const char *, const char *);
void okfs_http_cleanup(struct okfs_http *);
int okfs_http_browse(struct okfs_http *, const char *, struct okfs_listing *);
void okfs_listing_free(struct okfs_listing *);
int okfs_http_capacity(struct okfs_http *, struct okfs_capacity *);
int okfs_http_read(struct okfs_http *, const char *, const struct okfs_meta *, uint64_t, size_t, void *);
int okfs_http_create(struct okfs_http *, const char *, const char *, struct okfs_result *);
int okfs_http_write(struct okfs_http *, const char *, uint64_t, const void *, size_t, uint64_t,
                    uint64_t expected_size, struct okfs_result *);
int okfs_http_unlink(struct okfs_http *, const char *);
int okfs_http_folder(struct okfs_http *, const char *, bool create, const char *);
int okfs_http_attrs(struct okfs_http *, const char *, bool dir, const char *, bool resize,
                    uint64_t size, uint64_t generation, struct okfs_result *);
int okfs_http_move(struct okfs_http *, const char *, const char *, struct okfs_result *);

#endif
