#ifndef OKDISK_FUSE_DRIVER_H
#define OKDISK_FUSE_DRIVER_H

#include <stddef.h>

struct okfs; /* the engine's opaque `okfs` type */

/* Probe the separately installed macFUSE/FSKit runtime. No mount, no install.
 * Return 0 or a positive errno; err, when supplied, describes the failure. */
int okfuse_driver_probe(char *err, size_t errsize);

/* Run the native FUSE session in the foreground, owning its signal handling and
 * teardown. Call from helper main, not a worker thread; engine stays alive until
 * this returns. Return 0 only after an initialized session exits cleanly;
 * otherwise a positive errno. No alternate mount backend is available.
 *
 * The optional initialized callback runs once on the FUSE dispatch thread after
 * protocol initialization (not proof of a live OS mount). The helper/controller
 * must independently match its exact mountpoint with the real OS mount table
 * before advertising readiness; this hook must not block FUSE dispatch. */
struct okfuse_driver_config {
    struct okfs *engine;
    const char *mountpoint;       /* absolute path of the designated mount directory */
    const char *volume_name;      /* UTF-8; may be NULL for the default */
    void (*initialized)(void *);
    void *initialized_arg;
};

int okfuse_driver_run(const struct okfuse_driver_config *config,
                      char *err, size_t errsize);

#endif
