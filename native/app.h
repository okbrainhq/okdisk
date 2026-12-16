/* native/app.h - shared contract of the opt-in native OKDisk daemon (build/okdisk-native).
 *
 * One process serves one pilot fixture (pilot/fixture.sh) on 127.0.0.1, or, opted in with
 * --existing, the admin site of an existing okdiskd state/service directory (native/EXISTING.md,
 * existing.h; a->existing). main.c owns the OkCore
 * host, the guard policy and the UI; every module below gets the request after those checks.
 *
 * Modules (each file is optional except admin.c; native.mk compiles every native .c file and main.c calls a
 * handler only when its file is present):
 *   pool_handle   native/pool.c    shared directories (/api/pools..., shared bin rows)
 *   files_handle  native/files.c   /v1/... and /admin/files/... (re-checks the admin header)
 *   dav_handle    native/dav.c     WebDAV (must enforce its own policy)
 *   admin_handle  native/admin.c   every other /api/... route and /admin/bin...
 * Return 1 = not mine (try the next module), 0 = handled (a response is set), -1 = internal
 * error (the host answers 500). Handlers run on OkCore worker threads, concurrently: a module
 * takes a->mu (or its own lock) around shared state, never across a CLI call or other slow I/O.
 *
 * Before any module runs, main.c has: refused a cross-site Sec-Fetch-Site (403), a
 * Transfer-Encoding (411), required X-OKDisk-Admin: 1 for /api/..., /admin/bin... and
 * /admin/files... (403 admin_header_required), and re-checked the fixture (503 fixture_invalid).
 * OPTIONS reaches the app through ok_config.write_handler (OkCore 0.4.1) and takes the same
 * path; standard DAV/Allow/ETag/Retry-After/Content-Disposition... headers can be set with
 * ok_res_header (at most OK_MAX_RES_HEADERS lines per reply). */
#ifndef OKDISK_NATIVE_APP_H
#define OKDISK_NATIVE_APP_H

#include <ok/ok.h>
#include <ok/jobs.h>
#include <pthread.h>
#include <stddef.h>
#include <sys/types.h>

#if OK_VERSION_MAJOR != 0 || OK_VERSION_MINOR < 4 || (OK_VERSION_MINOR == 4 && OK_VERSION_PATCH < 1)
#error "okdisk-native needs the OkCore 0.4.1 API (write_handler, ok_res_sse, ok_jobs, service listeners, ok_req_peer_ipv4, OK_HTML_POLICY_FORM)"
#endif

typedef struct app_admin app_admin; /* private to admin.c */

typedef struct app { const char *root,*state,*cli; pthread_mutex_t mu; ok_jobs *jobs; /* additional */
    const char *work;       /* ROOT/native: daemon-owned (daemon.lock, jobs.json, candidates/, tmp/) */
    const char *stores;     /* ROOT/stores: the only parent of store paths the daemon accepts */
    const char *candidates; /* ROOT/native/candidates: recovery candidates (rebuild output) */
    const char *tmp;        /* ROOT/native/tmp: scratch for modules, created at startup */
    unsigned port;          /* bound loopback port */
    unsigned cli_timeout_ms;   /* synchronous CLI calls in handlers */
    unsigned maint_timeout_ms; /* maintenance jobs; 0 = none (as okdiskd --maint-timeout 0) */
    dev_t root_dev, state_dev, work_dev; /* fixture identity recorded at startup */
    ino_t root_ino, state_ino, work_ino;
    app_admin *admin;       /* admin.c state: maintenance jobs and their event subscribers */
    /* Storage mutation lock, shared by every in-process writer: files.c (each mutating engine
     * command), dav.c (the whole engine part of a request, so a check-then-act sequence such as
     * a conditional DELETE is atomic against files.c) and admin.c's bin changes. Unlike a->mu it
     * may be held across engine calls and bounded CLI runs. Order: data_mu, then a->mu. */
    pthread_mutex_t data_mu;
    /* ROOT/native/tmp/run.XXXXXX: this process's own staging directory, created by mkdtemp at
     * startup (0700). Modules stage only below it (in subdirectories they mkdir exclusively) and
     * never clear or unlink anything they did not create in this run. */
    const char *run_tmp;
    /* Mode (native/EXISTING.md). 0: a pilot fixture (--fixture ROOT). 1: an existing okdiskd
     * --state/--service-dir (--existing): root is NULL (see existing.h), work == service, stores
     * is "/", writes through the network-style routes are off (app_writes_enabled is 0) and
     * main.c serves only okdiskd's admin-site routes (no /v1, /dav, /_okdisk on this port). */
    int existing;
    /* The service directory: service.lock, pools.json, pool-ops.json. Fixture: ROOT/service;
     * existing: --service-dir (also jobs.json, candidates/, tmp/ there, as okdiskd). Modules that
     * keep service files must use this, not ROOT/service. */
    const char *service;
    dev_t service_dev; /* existing mode: identity recorded at startup */
    ino_t service_ino;
    const struct existing_cfg *xcfg; /* existing mode: okdiskd's flags and service.json (existing.h) */
    /* The user API listener and the WebDAV share of service.json (net_service.h; LISTENERS.md),
     * opened by main.c in both modes on a->service. NULL before startup. */
    struct net_service *net;
    /* Live transfer/share configuration (service.json + CLI flags; see app_transfer_limit et al.). */
    long long max_transfers;   /* concurrent transfer slots (0 = default 8) */
    long long max_temp_bytes;  /* shared staging budget in bytes (0 = default 8 GiB) */
    long long disk_reserve;    /* minimum free bytes on staging fs (when has_disk_reserve) */
    int has_disk_reserve;      /* 1 when disk_reserve was explicitly initialised (including 0) */
    size_t host_max_upload;    /* admin/fixture host OkCore pre-spool ceiling */
    int explicit_max_upload;   /* fixture mode: --max-upload was explicitly passed */
    long long share_max_bytes; /* WebDAV / direct share per-file cap (0 = min(max_temp_bytes, OK_MAX_UPLOAD)) */
    int transfer_active;       /* a->mu: active /v1 & /admin/files transfer slots */
    long long transfer_reserved; /* a->mu: shared staging bytes reserved across /v1, pool, WebDAV & direct share */
} app;

/* A pool module that keeps pools.json and pool-ops.json in a->service (not ROOT/service) defines
 * `const int pool_uses_app_service = 1;`. Without it, existing mode serves pools only when the
 * service directory is named "service" (a->root is then its parent) and otherwise refuses a
 * service directory that holds shared directories. */
extern const int pool_uses_app_service __attribute__((weak));

/* Module handlers (see above). */
int files_handle(app *a, const ok_request *req, ok_response *res);
/* GET /admin/files/v1/dirs/<id>/files/<path>: a download, which okdiskd serves without the
 * X-OKDisk-Admin header (admin.go isAdminFileDownload); 1 = it is one. */
int files_admin_download(const ok_request *req);
/* Go QueryCapacity's arguments (upload dir, reserve, budget, write scratch) from the transfer
 * budget of the files module; -1 before it is initialised. */
int files_capacity_args(app *a, char *up, size_t upcap, char rs[24], char bs[24], char ss[24]);
int dav_handle(app *a, const ok_request *req, ok_response *res);
int pool_handle(app *a, const ok_request *req, ok_response *res);
int pool_recover(app *a); /* pool_api.h: once before serving */
int pool_registered_member(const char *dir_id); /* pool_api.h: 1 member, 0 not, -1 registry unusable */
int admin_handle(app *a, const ok_request *req, ok_response *res);

/* admin.c lifecycle, called by main.c: admin_init before serving (loads ROOT/native/jobs.json; a
 * job left "running" by an earlier process becomes "failed"/"interrupted"); admin_shutdown after
 * the host stopped: refuses new jobs, waits up to grace_ms for a running job, then cancels it.
 * Returns 0 when nothing had to be cancelled, 1 otherwise. */
int admin_init(app *a);
int admin_shutdown(app *a, unsigned grace_ms);
/* On the first stop signal, before the host stops (as okdiskd closes its JobManager first):
 * refuse new jobs and end the /api/events streams, so no open stream holds the host's shutdown. */
void admin_stop(app *a);

/* ---- common.c: replies ------------------------------------------------------------------------ */

/* {"error":code,"message":message} (Go WriteHTTPError; an empty message becomes the code). The
 * body is copied. 0 or -1. */
int app_error(ok_response *res, int status, const char *code, const char *message);
/* json (a complete JSON text, NUL-terminated) as application/json; the body is copied. */
int app_json(ok_response *res, int status, const char *json);
int app_json_n(ok_response *res, int status, const char *json, size_t len);

/* 403 admin_header_required unless X-OKDisk-Admin is "1" (surrounding blanks ignored; sent once).
 * 0 = present, 1 = refused (reply set). */
int app_require_admin(const ok_request *req, ok_response *res);

/* The fixture's write opt-in for the network-style routes (/v1 user API mutations, /dav and
 * /_okdisk/v1 writes), re-checked per request: ROOT canonical, private and owned by this user, the
 * pilot marker, and ROOT/.okdisk-dav-writable owned by this user, not group/other-writable, not a
 * symlink, containing exactly APP_WRITABLE_LINE. 1 = writes allowed. */
/* The user listener's gate of linux/server/files.go for /v1/...: Host must name a loopback
 * address (400 bad_host when missing, 421 otherwise), no Origin (403 origin_not_allowed), and
 * Sec-Fetch-Site none/same-origin when present (403). 0 = passed, 1 = refused (reply set), -1 =
 * the reply could not be set. */
int app_user_gate(const ok_request *req, ok_response *res);
/* The user listener (net_wire.c) runs the /v1 modules with its request bound to the thread:
 * app_user_gate then passes (net_service applied okdiskd's gate, allowed_hosts included) and
 * app_writes_enabled answers that listener's policy instead of the fixture opt-in. */
struct net_req;
void app_user_listener_enter(const struct net_req *nr);
void app_user_listener_leave(void);
/* 403 writes_disabled unless app_writes_enabled(a). 0 = allowed, 1 = refused (reply set), -1. */
int app_require_writes(const app *a, ok_response *res);

#define APP_WRITABLE_MARKER ".okdisk-dav-writable"
#define APP_WRITABLE_LINE "okdisk-dav-writable-fixture 1\n"
int app_writes_enabled(const app *a);

/* Live effective upload/transfer/share limits (service.json + CLI flags; thread-safe).
 * app_transfer_limit returns the effective single-file transfer limit clamped by --max-temp-bytes
 * and OK_MAX_UPLOAD (and explicit fixture --max-upload). app_guarded_write_limit additionally
 * bounds full-file PATCH writes by the PATCH reservation budget (--max-temp-bytes / 2). */
long long app_transfer_limit(const app *a);
long long app_guarded_write_limit(const app *a);
long long app_share_max_bytes(const app *a);
long long app_max_transfers(const app *a);
long long app_max_temp_bytes(const app *a);
long long app_disk_reserve(const app *a);

/* Shared transfer reservation across files.c, pool*.c, and dav*.c (guarded by a->mu; lock order:
 * ptx_order_mu -> a->data_mu -> a->mu). take_slot/check_slot = 1 for /v1 & /admin/files routes
 * (bounded by --max-transfers), 0 for WebDAV/direct share (serialised by a->data_mu, sharing the
 * --max-temp-bytes and --disk-reserve staging budget). 0 on success, -1 on refusal (status/code/msg
 * set when non-NULL). */
int app_transfer_check(app *a, const char *dir, long long bytes, int check_slot, int *status, char *code, size_t ccap,
                       char *msg, size_t mcap);
int app_transfer_acquire(app *a, const char *dir, long long bytes, int take_slot, int *status, char *code, size_t ccap,
                         char *msg, size_t mcap);
void app_transfer_release(app *a, long long bytes, int release_slot);
void app_transfer_capacity_budget(app *a, long long *reserve_out, long long *remaining_out);

/* ---- common.c: growable output buffer ------------------------------------------------------- */

#define APP_BUF_MAX ((size_t)64 << 20)
typedef struct app_buf {
    char *p;
    size_t len, cap;
    int failed; /* out of memory or over APP_BUF_MAX: later appends are ignored */
} app_buf;
void app_buf_put(app_buf *b, const void *data, size_t n);
void app_buf_puts(app_buf *b, const char *s);
void app_buf_printf(app_buf *b, const char *fmt, ...) __attribute__((format(printf, 2, 3)));
/* A JSON string literal (quotes included), escaped like ok_json_escape; invalid UTF-8 bytes
 * become '?'. */
void app_buf_jstr(app_buf *b, const char *s, size_t n);
void app_buf_free(app_buf *b);

/* ---- net_wire.c: listeners ------------------------------------------------------------------- */

/* Open a->net on a->service (net_service_open with the module hooks): service.json is read as
 * okdiskd reads it; nothing is bound yet. 0, or -1 with the reason (refuse the start). */
int net_wire_open(app *a, unsigned timeout_ms, char *why, size_t cap);
/* /api/status "service" members, one JSON value appended: 'l' listener, 's' share, 'n' notice
 * (net_service; defaults while a->net is NULL), 'r' pool_registry, 'j' pool_journal (pool
 * module; null without it). */
void app_service_status_json(app *a, int which, app_buf *b);

/* ---- common.c: JSON reader -------------------------------------------------------------------- */

typedef struct app_jv app_jv;
struct app_jv {
    char type;          /* 'n' null, 'b' bool, 'd' number, 's' string, 'a' array, 'o' object */
    int boolean;        /* 'b' */
    const char *raw;    /* the value's bytes in the parsed text */
    size_t raw_len;
    char *str;          /* 's': decoded UTF-8, NUL-terminated (may contain NUL: use len) */
    size_t len;
    char *key;          /* member name when the parent is an object (decoded, NUL-terminated) */
    size_t key_len;
    app_jv *child, *next; /* first element or member; next sibling */
    size_t count;       /* elements or members */
    char *text_;        /* root only: the parser's own copy of the text that every raw points into */
};
#define APP_JSON_MAX_DEPTH 64
/* Parse the first JSON value in s[0..len) (RFC 8259, strict UTF-8, depth <= APP_JSON_MAX_DEPTH).
 * The text is copied: raw pointers stay valid until app_json_free, whatever happens to s. *end
 * (optional) gets the offset just after the value. NULL on a syntax error or ENOMEM. */
app_jv *app_json_parse(const char *s, size_t len, size_t *end);
/* Exactly one JSON value, surrounding whitespace allowed. */
app_jv *app_json_parse_all(const char *s, size_t len);
void app_json_free(app_jv *v);
/* The member `key` of an object (the last one, like encoding/json), or NULL. */
const app_jv *app_json_get(const app_jv *obj, const char *key);
/* Go jsonInt: an integer literal within int64 (no fraction or exponent). 1 and *out, else 0. */
int app_json_int(const app_jv *v, long long *out);

/* ---- common.c: fixture and paths -------------------------------------------------------------- */

/* Re-check the fixture (pilot rules: canonical root without symlinks, private directories owned by
 * this user, the exact pilot marker) and that ROOT, ROOT/state and ROOT/native are the directories
 * recorded at startup (ROOT/native only once a->work is set). first != 0 records them. 0, or -1
 * with the reason in why. */
int app_check_fixture(app *a, int first, char *why, size_t cap);
/* 1 if path is absolute and canonical (no "", "." or ".." component, no trailing '/') and every
 * component is an existing directory, not a symlink. */
int app_canonical_dir(const char *path);
/* 1 if p[0..n) is a canonical existing directory strictly below ROOT/stores (no NUL). */
int app_store_path_ok(const app *a, const char *p, size_t n);

/* ---- common.c: okdiskctl --------------------------------------------------------------------- */

#define APP_CLI_ERR_TAIL 4096 /* stderr bytes kept (the reported message is the last 500) */

typedef struct app_cli_opts {
    unsigned timeout_ms; /* 0 = no deadline */
    size_t out_max;      /* stdout cap; 0 = OK_MAX_BYTES */
    int cancel_fd;       /* -1, or an fd that turns readable when the run must stop: SIGTERM to the
                            CLI's process group, SIGKILL 2 s later (Go: graceful stop on cancel) */
    /* With a callback, OKDISK_PROGRESS=1 is set and every stderr line starting with
     * "@OKD_PROGRESS " is passed (without that prefix) instead of being kept as stderr. */
    void (*on_progress)(void *ctx, const char *json, size_t len);
    void *ctx;
} app_cli_opts;

typedef struct app_cli_res {
    int ok;            /* 1: exit 0 and a JSON object without "error" */
    char code[64];     /* !ok: Go CliError.Code */
    char *msg;         /* !ok: Go CliError.Error() */
    const char *obj;   /* ok: the CLI's JSON object; !ok: the error payload, or NULL (Go: nil) */
    size_t obj_len;
    app_jv *doc;       /* obj parsed, or NULL */
    int exit_code;     /* exit status, or -signal */
    char *out_;        /* owned buffers */
    char *payload_;
} app_cli_res;

/* Run `CLI --state STATE cmd args...` (fork + execve, no shell, environment PATH=/usr/bin:/bin and
 * LANG/LC_ALL=C.UTF-8, stdin /dev/null, own process group, parent-death SIGKILL; the group is
 * killed and the child reaped before returning) and classify the outcome as linux/server/cli.go
 * RunWithOptions does. Returns 0 when r->ok, else -1 (r->code set). Thread-safe. */
int app_cli(const app *a, const app_cli_opts *o, const char *cmd, const char *const *args, size_t nargs,
            app_cli_res *r);
void app_cli_free(app_cli_res *r);

/* Every store the catalog lists (`okdiskctl status`) is strictly below ROOT/stores in canonical
 * form with no symlink among its existing components (a store may be offline). No live data: a
 * store registered outside the fixture by other means makes the daemon refuse to start and to
 * change anything. 0 = confined, 1 = not (why says which), -1 = status failed (r holds its error,
 * why a summary). Always app_cli_free(r) afterwards. */
int app_catalog_check(app *a, app_cli_res *r, char *why, size_t cap);

/* Go HTTPStatusForCode. */
int app_status_for_code(const char *code);
/* Go CLIHTTPError: {"error","message"} plus the CLI payload's cause/txid/generation/purged when
 * they are strings or numbers; status from the code; a 503 carries Retry-After: 30 unless the
 * code is read_only, not_initialized or staging_unenforceable (Go noRetryCodes). */
int app_cli_http_error(ok_response *res, const app_cli_res *r);

/* Replace every byte that is not part of a valid UTF-8 sequence with '?', in place. */
void app_utf8_sanitize(char *s, size_t len);
/* 1 if s[0..len) is strict UTF-8 (no overlongs, surrogates or code points above U+10FFFF). */
int app_utf8_valid(const char *s, size_t len);
/* Wall clock, seconds (Go float64(time.Now().UnixNano())/1e9). */
double app_now(void);

#endif
