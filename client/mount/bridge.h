#ifndef OKDISK_BRIDGE_H
#define OKDISK_BRIDGE_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <sys/types.h>

#define REMOTE_MAX 1024
#define NAME_MAX_NFS 255
#define READ_MAX (64 * 1024)

/* NFSv3 status values used by the bridge. */
enum { OK, PERM, NOENT, IO = 5, ACCESS = 13, NOTDIR = 20, ISDIR, INVAL,
       NOSPC = 28, ROFS = 30, NAMETOOLONG = 63, STALE = 70,
       BADHANDLE = 10001, BADCOOKIE = 10003, NOTSUPP, TOOSMALL, SERVERFAULT };

struct upstream {
    char base[128];
    char root[REMOTE_MAX + 1];
};
struct meta {
    bool dir;
    uint64_t size;
    uint32_t mtime, mtime_ns;
    char sha[65];
};
struct entry {
    char *name;
    struct meta m;
};
struct listing {
    struct entry *v;
    size_t n;
};

bool valid_name(const char *name);
bool upstream_init(struct upstream *, const char *ip, const char *port,
                   const char *dir, const char *root);
int upstream_init_http(void);
void upstream_cleanup_http(void);
int browse(const struct upstream *, const char *path, struct listing *);
void listing_free(struct listing *);
int read_bytes(const struct upstream *, const char *path, const struct meta *,
               uint64_t offset, size_t count, unsigned char *dst);

struct server;
struct server *server_start(const struct upstream *, uid_t, gid_t);
unsigned server_port(const struct server *);
const char *server_export(const struct server *);
int server_error(const struct server *);
enum mount_rpc_state { NO_RPC, RPC_SEEN, MNT_DENIED, MNT_FAILED, MNT_OK };
enum mount_rpc_state server_mount_state(const struct server *);
void server_seal_export(struct server *);
void server_stop(struct server *);

#endif
