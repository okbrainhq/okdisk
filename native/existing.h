/* native/existing.h - existing-Go mode of okdisk-native (native/EXISTING.md).
 *
 *   okdisk-native --existing --state STATE [--service-dir DIR] [--cli OKDISKCTL] [--admin-port N]
 *                 [--cli-timeout S] [--maint-timeout S] [--shutdown-grace S] [--max-transfers N]
 *                 [--max-temp-bytes N] [--disk-reserve N] [--print-login-url] [--log-level L]
 *
 * After the opt-in first argument --existing, the rest is okdiskd's own command line
 * (linux/cmd/okdiskd/main.go, Go flag syntax: -f, --f, -f=v, --f=v, -f v). The daemon then serves
 * the admin site of an okdiskd state and service directory that already exist: the same catalog
 * (through the same okdiskctl), service.lock, jobs.json, candidates/, tmp/, and (when the pool
 * module can address the directory) pools.json / pool-ops.json. Nothing is migrated, created as a
 * marker, rewritten or converted; a layout this daemon cannot serve exactly is refused (exit 2)
 * before anything is written.
 *
 * Interface for the other modules (app.h): a->existing = 1, a->xcfg points at the struct below
 * (read-only after startup), a->service = the service directory, a->work = the same directory
 * (jobs.json), a->candidates = DIR/candidates, a->tmp = DIR/tmp, a->run_tmp = DIR/tmp/run.XXXXXX
 * (okdiskd clears DIR/tmp when it starts), a->stores = "/" (stores may be anywhere; see
 * existing_store_ok). a->root is NULL, except when the pool module only knows ROOT/service: then
 * it is the parent of a service directory named "service" (see existing_cfg.pool_root). */
#ifndef OKDISK_NATIVE_EXISTING_H
#define OKDISK_NATIVE_EXISTING_H

#include "app.h"

#include <limits.h>

#define EXISTING_SERVICE_MARKER ".okdisk-service" /* linux/server/app.go ServiceMarker */
#define EXISTING_RUN_MARKER ".okdisk-native-run"  /* marks a daemon-owned tmp/run.XXXXXX staging dir */
#define EXISTING_RUN_MARKER_LINE "okdisk-native staging run\n"
#define EXISTING_CONFIG_VERSION 2                 /* linux/server/config.go ConfigVersion */
#define EXISTING_ADMIN_PORT_DEFAULT 8770

/* service.json "user_listener", as linux/server/config.go loads it (defaults when absent). */
typedef struct existing_listener {
    int enabled;
    char host[256];
    long long port;
    long long max_upload_bytes;
    size_t allowed_hosts; /* number of string entries (the strings stay in the file) */
} existing_listener;

/* service.json "share" (defaults when absent; "python" reads as "native", as Go does in memory). */
typedef struct existing_share {
    int enabled;
    char host[256];
    long long port;
    int writable;
    char backend[32];
    size_t acl_rules;
} existing_share;

typedef struct existing_cfg {
    /* okdiskd's flags (defaults as okdiskd) */
    char state[PATH_MAX];   /* canonical --state */
    char service[PATH_MAX]; /* canonical --service-dir (default: Clean(--state) + ".service") */
    char cli[PATH_MAX];     /* absolute --cli (default: okdiskctl next to this binary) */
    long long admin_port;   /* --admin-port 0..65535, default 8770; always 127.0.0.1 */
    double cli_timeout_s;   /* --cli-timeout (600): handler CLI calls are capped at 55 s here */
    double maint_timeout_s; /* --maint-timeout (0 = none) */
    double shutdown_grace_s; /* --shutdown-grace (30) */
    long long max_transfers; /* --max-transfers (8; <= 0 means 8, as NewService) */
    long long max_temp_bytes; /* --max-temp-bytes (8 GiB; <= 0 means 8 GiB) */
    long long disk_reserve;  /* --disk-reserve (256 MiB) */
    int print_login_url;     /* --print-login-url: obsolete no-op (warning), as okdiskd */
    char log_level[32];      /* --log-level: accepted and ignored, as okdiskd */
    /* service.json: listeners this daemon does not start itself (another module may) */
    int has_config;
    existing_listener user;
    existing_share share;
    char notice[512];
    /* what the service directory held at startup */
    int has_jobs, has_registry, has_journal;
    size_t pools, journal_ops;
    int pools_served;            /* the pool module serves this directory's pools.json */
    char pool_root[PATH_MAX];    /* a->root for a pool module that only knows ROOT/service, or "" */
    /* okdiskd-compatible start (no --existing, existing_init.c): may create a brand new layout */
    int compat;                  /* 1: started with okdiskd's flags alone */
    int state_missing;           /* --state did not exist at parse time (its parent does) */
    int service_missing;         /* --service-dir did not exist at parse time (its parent does) */
    int state_pending;           /* the state directory is created after validation (not yet) */
    int created;                 /* this start created the service layout (existing_init) */
} existing_cfg;

/* 1 if argv[1] is the opt-in --existing (or -existing). */
int existing_requested(int argc, char **argv);
/* 1 if this is okdiskd's command line alone (okdiskd-compatible start, EXISTING.md "Same command
 * line as okdiskd"): at least one argument, argv[1] is not --existing and no argument is --fixture. */
int existing_compat_requested(int argc, char **argv);
/* Parse okdiskd's flags after --existing into c (errors are printed). 0 = go on, 1 = help shown
 * (exit 0, as Go's -h), 2 = usage error. --state and the service directory must exist. */
int existing_parse(int argc, char **argv, existing_cfg *c);
/* The same for okdiskd's flags alone (from argv[1]): --state and --service-dir may each be missing
 * when their parent directory exists (c->state_missing, c->service_missing; c->compat = 1). */
int existing_parse_compat(int argc, char **argv, existing_cfg *c);
/* Validate the layout and take the service lock, writing nothing (EXISTING.md "Startup"): state
 * and service directory, marker, service.json, jobs.json, pool files, catalog and its stores.
 * Fills a (state, cli, service, work, candidates, tmp, stores, root, identity). *lock_fd: -1 on
 * entry to open and flock service.lock here, or the descriptor existing_init already holds the
 * lock with; on success it is the locked descriptor, on failure it was closed and is -1. With
 * c->state_pending the state directory may not exist yet (existing_init_state creates it). 0, or -1
 * with the reason in why (nothing was written). */
int existing_open(app *a, existing_cfg *c, int *lock_fd, char *why, size_t cap);
/* okdiskd-compatible start, before existing_open (existing_init.c): classify the state and service
 * directory without writing; refuse a foreign, damaged or unsupported one; for a missing, empty or
 * half-made (service.lock only) service directory take its lock first, then create okdiskd's fresh
 * layout (.okdisk-service, candidates/, tmp/uploads, tmp/downloads) and set c->created. An
 * existing okdiskd service directory is left to existing_open (*lock_fd stays -1). 0, or -1 with
 * why (and *lock_fd == -1). */
int existing_init(app *a, existing_cfg *c, int *lock_fd, char *why, size_t cap);
/* After existing_open: create a missing state directory (0700, as okdiskctl would) and record its
 * identity. 0, or -1 with why. */
int existing_init_state(app *a, existing_cfg *c, char *why, size_t cap);
/* The first writes, after existing_open under the held exclusive service lock: DIR/candidates
 * and DIR/tmp when missing (okdiskd's own layout, 0700), safe cleanup of stale daemon-owned
 * DIR/tmp/run.XXXXXX staging directories from earlier crashes, and this run's marked
 * DIR/tmp/run.XXXXXX (a->run_tmp). 0 or -1 (why). */
int existing_prepare(app *a, int lock_fd, char *why, size_t cap);

/* app_check_fixture in existing mode: the state and service directories are still the private
 * directories seen at startup, with the service marker. 0, or -1 with why. */
int existing_check(app *a, int first, char *why, size_t cap);
/* A path POST /api/stores may register: absolute, canonical, an existing directory with no
 * symlink component, outside the state and service directories (and not containing them). */
int existing_store_path_ok(const app *a, const char *p, size_t n);
/* A store path the catalog may list: canonical absolute form, every existing component a real
 * directory (an offline store may be missing), not overlapping the state or service directory. */
int existing_store_ok(const app *a, const char *p, size_t n);

/* Shared by existing.c and existing_init.c. 1 if one canonical path is, or contains, the other. */
int existing_overlap(const char *a, const char *b);
/* 1 if SVC/.okdisk-service is okdiskd's marker (a regular file owned by this user, its exact line). */
int existing_marker_ok(const char *svc);

#endif
