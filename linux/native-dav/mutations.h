#ifndef ND_MUTATIONS_H
#define ND_MUTATIONS_H

#include <stdint.h>
#include "http.h"

/* Initialize once before serving. state and ctl_path must resolve to a trusted
 * local state directory and companion executable. Returns 0 or -1. */
int nd_mutations_init(const char *state, uint64_t max_bytes, const char *ctl_path);

/* Call under the shared DAV write mutex, after lock/HTTP preconditions. Paths
 * are canonical decoded DAV paths. Returns the transport's response result. */
int nd_mutate(nd_conn *, const nd_request *, const char *canonical_decoded_path,
              const char *canonical_dest_or_NULL);

/* Same mutex/preconditions. Idempotent for an existing resource. Returns 0
 * on success, or the HTTP failure status (no response is sent here). */
int nd_touch_empty(const char *path);

#endif
