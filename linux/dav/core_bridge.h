#ifndef OKD_DAV_CORE_BRIDGE_H
#define OKD_DAV_CORE_BRIDGE_H

#include <stddef.h>
#include <stdint.h>

#define OKD_DAV_MAX_REPLICAS 16

typedef struct okd_dav_stream okd_dav_stream;

typedef struct {
    char catalog_id[33];
    char dir_id[33];
    char sha256[65];
    uint64_t size;
    int64_t mtime_sec;
    int has_mtime;
    int is_collection;
    int fds[OKD_DAV_MAX_REPLICAS];
    int nfds;
} okd_dav_open_result;

/* Validate inherited --listen-fd and --control-fd (must be listening/connected stream sockets). */
int okd_dav_validate_fds(int listen_fd, int control_fd, char *err_buf, size_t err_cap);

/* Single-open read-only lookup for a canonical DAV path ("/", "/dir", "/dir/sub/file").
 * Returns 0 on success (*json_out is a malloc'd JSON object with "self" and optional "children"),
 * or an HTTP status code (400..599). */
int okd_dav_lookup(const char *state_dir, const char *dav_path, int include_children, char **json_out);

/* Single-open metadata + replica fds for GET/HEAD.
 * If open_fds != 0 and target is a non-empty file, opens healthy replica object fds into res->fds.
 * Closes SQLite immediately before returning. */
int okd_dav_open_file(const char *state_dir, const char *dav_path, int open_fds,
                      okd_dav_open_result *res);

/* Read-only catalog queries (direct in-process libokdisk.a, zero fork). */
int okd_dav_status(const char *state_dir, char **json_out);
int okd_dav_browse(const char *state_dir, const char *dir_id, const char *rel_path, char **json_out);

/* Return approximate free/total bytes across online stores (best-effort for DAV quota). */
int okd_dav_quota(const char *state_dir, uint64_t *avail_out, uint64_t *used_out);

/* Fallback streaming reader for rare unindexed objects (also publishes blocks-v1 sidecar). */
int okd_dav_stream_open(const char *state_dir, const char *dir_id, const char *rel_path,
                        const char *expected_sha, uint64_t expected_size,
                        uint64_t start, uint64_t length,
                        okd_dav_stream **stream_out);
int64_t okd_dav_stream_read(okd_dav_stream *s, void *buf, size_t cap);
void okd_dav_stream_close(okd_dav_stream *s);

/* Direct in-process write operations via libokdisk.a (zero subprocess spawn). */
int okd_dav_put(const char *state_dir, const char *dir_id, const char *rel_path,
                const char *input_path, int create_only, const char *attrs, char **json_out);
int okd_dav_folder_create(const char *state_dir, const char *dir_id, const char *rel_path,
                          const char *attrs, char **json_out);
int okd_dav_delete(const char *state_dir, const char *dir_id, const char *rel_path,
                   int is_folder, char **json_out);
int okd_dav_move(const char *state_dir, const char *dir_id, const char *src_rel,
                 const char *dst_rel, char **json_out);
int okd_dav_setattrs(const char *state_dir, const char *dir_id, const char *rel_path,
                     int is_folder, const char *attrs, const char *guard, char **json_out);
int okd_dav_trash_restore(const char *state_dir, const char *trash_id, const char *target_rel,
                          char **json_out);

#endif
