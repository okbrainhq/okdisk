#ifndef OKDISK_FUSE_DRIVER_H
#define OKDISK_FUSE_DRIVER_H

#include <stddef.h>

struct okfs; /* the engine's opaque `okfs` type */

/* Probe the separately installed macFUSE/FSKit runtime. No mount, no install.
 * Return 0 or a positive errno; err, when supplied, describes the failure. */
int okfuse_driver_probe(char *err, size_t errsize);

/* Expected mount table identity for the generic (not `local`) FSKit backend.
 * Validate MNT_EXT_FSKIT, exact mountpoint and owner as well. The source suffix
 * is a session-specific UUID chosen by macFUSE, not the supplied volume name.
 * Capture the OS source and fsid together to recognize that session later. */
#define OKFUSE_DRIVER_FSTYPE "macfuse"
#define OKFUSE_DRIVER_SOURCE_PREFIX "macfuse://"

/* Run the native FUSE session on the helper's main thread in the foreground.
 * The helper owns signals, engine drain, and normal (non-force) eject while
 * dispatch is still running. The driver does not request unmount. The engine
 * must stay alive until the driver returns. Return 0 only after an initialized
 * session exits without a libfuse or release error; otherwise a positive errno.
 *
 * The optional initialized callback runs once on the FUSE dispatch thread
 * during protocol initialization (not proof of a live OS mount). Require the
 * exact OS mount-table record before advertising readiness, and independently
 * verify the record disappeared before reporting successful eject. This hook
 * must not block FUSE dispatch. */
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
