/*
 * okdisk.h - public API of the OKDisk portable C storage core.
 *
 * The core keeps every directory on exactly R pinned, marker-verified stores
 * (ordinary OS-managed directories). See linux/FORMAT.md for the on-disk
 * format, the write protocol and the documented limitations.
 *
 * The library is single-threaded per context. Cross-process safety comes from
 * a state lock (flock on STATE/okdisk.lock) plus per-store locks and on-store
 * commit-slot fences.
 */
#ifndef OKDISK_H
#define OKDISK_H

#include <stddef.h>

#ifdef __cplusplus
extern "C" {
#endif

#define OKDISK_VERSION "2.0.0"

/* Process exit codes used by okdiskctl (also returned by okd_execute). */
enum {
    OKD_EXIT_OK = 0,
    OKD_EXIT_ERROR = 1,       /* generic / internal / io */
    OKD_EXIT_USAGE = 2,       /* usage, invalid_argument, invalid_path */
    OKD_EXIT_NOT_FOUND = 3,   /* not_found */
    OKD_EXIT_UNAVAILABLE = 4, /* replica_unavailable, replica_stale, insufficient_stores, locked, no_space */
    OKD_EXIT_IN_DOUBT = 5,    /* in_doubt */
    OKD_EXIT_REFUSED = 6      /* conflict, read_only, frozen, idempotency_conflict, ... */
};

/*
 * Execute one okdiskctl command against STATE (a directory).
 *   argv[0] is the command name; argv[1..] are literal positional arguments.
 * Returns a malloc'd JSON object (single line, no trailing newline) that the
 * caller must free(); *exit_code receives one of OKD_EXIT_*.
 * Never returns NULL except on allocation failure.
 */
char *okd_execute(const char *state_dir, int argc, char **argv, int *exit_code);

#ifdef __cplusplus
}
#endif

#endif /* OKDISK_H */
