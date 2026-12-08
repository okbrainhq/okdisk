#ifndef OKDISK_READCACHE_H
#define OKDISK_READCACHE_H

#include "bridge.h"

struct readcache;
/* One instance per export. The bridge serializes RPC and drain calls with
 * its dispatch mutex; free after the RPC thread joins. NULL disables retention. */
struct readcache *readcache_new(void);
void readcache_free(struct readcache *);
/* Drop the exact path and descendants (including any sequential-read hints). */
void readcache_invalidate(struct readcache *, const char *path);
/* Call only after fresh successful metadata validation; count is EOF-clamped.
 * A zero-count READ still discards any obsolete cache entry. */
int readcache_read(struct readcache *, const struct upstream *, const char *path,
                   const struct meta *, uint64_t offset, size_t count, unsigned char *dst);

#endif
