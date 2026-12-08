#ifndef OKDISK_BRIDGE_H
#define OKDISK_BRIDGE_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <sys/types.h>

#define REMOTE_MAX 1024
#define NAME_MAX_NFS 255
#define READ_MAX (64 * 1024)
#define WRITE_MAX (64 * 1024)
/* API's upper bound; the server can enforce a lower configured limit. */
#define FILE_MAX (UINT64_C(1) << 40)

/* NFSv3 status values used by the bridge. */
enum { OK, PERM, NOENT, IO = 5, ACCESS = 13, EXIST = 17, XDEV,
       NOTDIR = 20, ISDIR, INVAL, FBIG = 27, NOSPC, ROFS = 30,
       NAMETOOLONG = 63, NOTEMPTY = 66, STALE = 70,
       BADHANDLE = 10001, NOTSYNC, BADCOOKIE, NOTSUPP, TOOSMALL, SERVERFAULT };

struct upstream {
    char base[128];
    char root[REMOTE_MAX + 1];
};
struct meta {
    bool dir, has_generation, require_generation, unverified, stored_times;
    uint64_t size, generation, guarded_write_limit;
    uint32_t mode, atime, atime_ns, mtime, mtime_ns, ctime, ctime_ns;
    char sha[65];
};
struct capacity {
    uint64_t total_bytes, free_bytes, available_bytes, total_files, free_files, available_files;
};
struct entry {
    char *name;
    struct meta m;
};
struct listing {
    struct entry *v;
    size_t n;
    bool unverified;
};

bool valid_name(const char *name);
bool upstream_init(struct upstream *, const char *ip, const char *port,
                   const char *dir, const char *root);
int upstream_init_http(void);
void upstream_cleanup_http(void);
int browse(const struct upstream *, const char *path, struct listing *);
int upstream_capacity(const struct upstream *, struct capacity *);
void listing_free(struct listing *);
int read_bytes(const struct upstream *, const char *path, const struct meta *,
               uint64_t offset, size_t count, unsigned char *dst);

/* A successful synchronous HTTP mutation has crossed the upstream durable
 * commit boundary. Transport failure is never treated as success. */
int create_file(const struct upstream *, const char *path, uint64_t size,
                const unsigned char *exclusive, const char *attrs, bool *replayed, uint64_t *generation);
int patch_file(const struct upstream *, const char *path, uint64_t value,
               const unsigned char *bytes, size_t count); /* NULL bytes means truncate */
int patch_guarded(const struct upstream *, const char *path, uint64_t offset,
                  const unsigned char *bytes, size_t count, uint64_t generation);
int delete_file(const struct upstream *, const char *path);
int change_folder(const struct upstream *, const char *path, bool create, const char *attrs);
int set_attrs(const struct upstream *, const char *path, bool dir, const char *attrs,
              bool resize, uint64_t size, uint64_t guard);
int move_path(const struct upstream *, const char *path, const char *new_path);

struct server;
struct server *server_start(const struct upstream *, uid_t, gid_t);
/* Optional safe final component gives the native volume its Finder label. */
struct server *server_start_named(const struct upstream *, uid_t, gid_t, const char *label);
unsigned server_port(const struct server *);
const char *server_export(const struct server *);
int server_error(const struct server *);
enum mount_rpc_state { NO_RPC, RPC_SEEN, MNT_DENIED, MNT_FAILED, MNT_OK };
enum mount_rpc_state server_mount_state(const struct server *);
void server_seal_export(struct server *);
/* On drain the bridge stays write-through until resumed. Stop never frees a
 * dirty bridge: on error the caller still owns it. Returns errno values. */
int server_drain(struct server *);
void server_resume_writes(struct server *);
int server_stop(struct server *);

#endif
