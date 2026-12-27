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

/* Same as okd_dav_open_file, but the directory is named by its id and rel_path is relative to it.
 * Pool reads use it: a member directory has no DAV path (its name contains '/'). */
int okd_dav_open_file_id(const char *state_dir, const char *dir_id, const char *rel_path, int open_fds,
                         okd_dav_open_result *res);

/* Name of the directory with this id, whether it is live or in the bin, in one cheap catalog open
 * (no proof, no store access). Returns 0 with the name in name_out, 404 when the catalog has no
 * such directory, or another HTTP status when the catalog could not be read. The daemon uses it to
 * recognise member directories of shared directories by their reserved name. */
int okd_dav_dir_name(const char *state_dir, const char *dir_id, char *name_out, size_t name_cap);

/* ---- shared directories ("pools", linux/SHARED-MODE-PLAN.md section 3.5) ----
 * Both functions are read-only and answer for all members in ONE catalog open. member_ids lists the
 * member directory ids. The JSON is the contract documented on pool.MemberFacts and
 * pool.MemberListing (linux/pool), one object per member, in the order given:
 *   proven       proof_dir(PROOF_READ) succeeded with the index verified and the head proven
 *                (the test okd_dav_lookup uses);
 *   unavailable  the proof was uncertain (store offline): the facts are index rows read unproven,
 *                good only for refusing writes and for listing entries as unavailable;
 *   error        the member is not a live directory, or its proof failed hard ("not_found",
 *                "conflict", "corrupt", ...): no path facts are reported for it.
 * A failure that is not about one member (catalog unreadable, bad argument) is the HTTP status
 * returned, with *json_out left NULL. */

/* The group count stops here: only the largest holder matters for placement. */
#define OKD_DAV_POOL_GROUP_CAP 1000

/* Facts about rel_path ("" = pool root) on every member: kind_at_path with the file or folder row,
 * file_at_ancestor, and the placement counts.
 *   stem_prefix   "folder/STEM" (pool.StemScan.Point), or NULL for no stem facts. stem_files counts
 *                 the live files in that folder whose name is STEM or starts with "STEM." (only STEM
 *                 itself when STEM starts with '.'), not counting rel_path.
 *   group_prefix  the group folder ("" = pool root), or NULL for no group facts. group_files counts
 *                 the live files below it, capped at OKD_DAV_POOL_GROUP_CAP; explicit_group_folder
 *                 says whether the group folder has a catalog row.
 * Each member also reports its store: store_id, online, writable, available_bytes. */
int okd_dav_pool_probe(const char *state_dir, const char *const *member_ids, int n,
                       const char *rel_path, const char *stem_prefix, const char *group_prefix,
                       char **json_out);

/* The immediate children of folder ("" = pool root) on every member, each member tagged with its
 * proof state, plus the same path facts okd_dav_pool_probe gives for folder itself. The Go half
 * (Core.PoolList, pool.MergeListing) merges the members into one listing. */
int okd_dav_pool_list(const char *state_dir, const char *const *member_ids, int n,
                      const char *folder, char **json_out);

/* Read-only catalog queries (direct in-process libokdisk.a, zero fork). */
int okd_dav_status(const char *state_dir, char **json_out);
int okd_dav_browse(const char *state_dir, const char *dir_id, const char *rel_path, char **json_out);

/* Return approximate free/total bytes across online stores (best-effort for DAV quota). */
int okd_dav_quota(const char *state_dir, uint64_t *avail_out, uint64_t *used_out);

/* Fallback streaming reader for rare unindexed objects (also publishes blocks-v1 sidecar). */
int okd_open_range_files(const char *state_dir, const char *catalog, const char *sha,
                         uint64_t tree_size, int *root_fd_out, int *tree_fd_out);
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
int okd_dav_rmdir(const char *state_dir, const char *dir_id, const char *rel_path, char **json_out);
int okd_dav_move(const char *state_dir, const char *dir_id, const char *src_rel,
                 const char *dst_rel, int file_only_free, char **json_out);
int okd_dav_setattrs(const char *state_dir, const char *dir_id, const char *rel_path,
                     int is_folder, const char *attrs, const char *guard, char **json_out);
int okd_dav_trash_restore(const char *state_dir, const char *trash_id, const char *target_rel,
                          char **json_out);

#endif
