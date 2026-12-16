/* net_service.h - the user API listener and the WebDAV network share of okdisk-native, as
 * linux/server/listener.go, share.go, userapi.go, config.go and the ACL of linux/dav (Go okdiskd).
 *
 * One net_service per daemon (no globals): it owns SERVICE_DIR/service.json, runs every enabled
 * listener as its own OkCore app on its own thread (separate port, never the admin UI or admin
 * API), and answers the admin routes GET/PUT /api/listener and /api/share. Requests on a user or
 * share port reach ONLY the hooks given here (user_handle, share_handle); the per-request policy
 * travels in a net_req passed to the hook (refcounted snapshot, never a global).
 *
 * Wiring (native/LISTENERS.md "Wiring" has the exact call sites for main.c, admin.c, files.c,
 * pool.c, dav.c):
 *
 *   net_service *ns;                                  // in app (a new field) or main.c's locals
 *   net_hooks h = { .ctx = a, .user_handle = ..., .share_handle = ..., .writes_possible = ...,
 *                   .resolve_top = ..., .root_ids = ... };
 *   net_options o = { .service_dir = SERVICE_DIR };
 *   net_service_open(&ns, &o, &h, why, sizeof why)   // before the admin app is opened; exit 2 on -1
 *   ... ok_app_open(admin) ...
 *   net_service_start(ns, ok_app_port(admin))         // after the admin port is known (Go order)
 *   admin dispatch: TRY(net_admin_handle(ns, req, res)) before admin_handle
 *   /api/status "service": net_status_json(ns, NET_USER / NET_SHARE, &buf), net_notice_json(ns, &buf)
 *   first stop signal: net_service_drain(ns); after ok_app_run returned: net_service_close(ns)
 *
 * Thread safety: every function may be called from any thread; hooks run on the listener's own
 * OkCore worker threads, concurrently. Production defaults (no service.json): both listeners
 * DISABLED; they bind only the configured specific address, never a wildcard. */
#ifndef OKDISK_NATIVE_NET_SERVICE_H
#define OKDISK_NATIVE_NET_SERVICE_H

#include "net_acl.h"
#include "net_config.h"

#include <ok/ok.h>
#include <stddef.h>

typedef struct net_service net_service;
typedef struct net_policy net_policy; /* private: immutable snapshot */
typedef struct net_inst net_inst;     /* private: one bound listener */

typedef enum { NET_USER = 1, NET_SHARE = 2 } net_kind;

/* What a request on a user or share port carries to its hook. Read-only for the hook; valid until
 * the hook returns (the snapshot stays alive even if the admin changes the settings meanwhile). */
typedef struct net_req {
    net_kind kind;
    int has_peer;               /* 1 when the host reported the TCP peer (ok_req_peer_ipv4) */
    net_ip peer;                /* unmapped; valid only when has_peer (never from a header) */
    int writes_ok;              /* hooks.writes_possible() sampled once at request start */
    int loopback_only;          /* share: bound to a loopback address (Go isLoopbackHost): Host must be loopback */
    long long max_upload_bytes; /* user: the listener's transfer limit (Go filesContext.transferLimit) */
    unsigned port;              /* the listener's bound port */
    const net_policy *pol_;     /* private */
    net_inst *inst_;            /* private */
} net_req;

/* The share's top-level name, as resolve_top reports it. */
typedef struct net_top {
    int is_pool; /* 1 = a shared directory: checked under its pool id (members are never matched) */
    char id[33]; /* directory id or pool id (32 lowercase hex) */
} net_top;

typedef struct net_hooks {
    void *ctx; /* passed to every hook (the daemon's app *) */
    /* A request on the user listener after Go's UserAPIHandler checks (draining, reconfigured,
     * OPTIONS, Transfer-Encoding, Host / allowed_hosts, Origin, Sec-Fetch-Site) and only for paths
     * starting with "/v1/" (anything else is answered 404 not_found here). Must serve only the
     * user API (pool user routes, then files user routes); never /api, /admin or UI assets.
     * Returns as a module handler: 0 = reply set, -1 = 500 (1 = nobody: 404 not_found). */
    int (*user_handle)(void *ctx, const net_req *nr, const ok_request *req, ok_response *res);
    /* A request on the share listener (any method, any path; "/" is the share root, as the Go
     * share). Only after the draining check. Must serve only WebDAV and /_okdisk/v1/<op>, calling
     * net_share_guard / net_share_authorize / net_dir_access for every decision. */
    int (*share_handle)(void *ctx, const net_req *nr, const ok_request *req, ok_response *res);
    /* Optional. 1 = the daemon can write now (e.g. app_writes_enabled for a pilot fixture, 1 in
     * production). 0 = read-only fallback: every listener serves read-only for this request (ACL
     * rw counts as ro, writable as false, Allow without write methods). NULL = always 1. */
    int (*writes_possible)(void *ctx);
    /* Share authorisation lookups (Go poolByTop + core.Lookup + rootDirIDs). resolve_top: the
     * decoded first path segment -> 0 (out filled), 404 (no such top-level entry) or another
     * HTTP status (engine error). root_ids: the live top-level ids (directories and pools, never
     * members) as a malloc'd array the caller frees -> 0 or an HTTP status. Both may be NULL when
     * no ACL is ever configured (then any ACL request fails closed with 403/500). */
    int (*resolve_top)(void *ctx, const char *top, net_top *out);
    int (*root_ids)(void *ctx, char (**ids)[33], size_t *n);
} net_hooks;

typedef struct net_options {
    const char *service_dir;  /* required: absolute, existing (owned and locked by the caller,
                                 okdiskd's --service-dir; service.json lives here) */
    unsigned workers;         /* OkCore workers per listener: 0 = 4 */
    unsigned timeout_ms;      /* OkCore progress/idle timeout: 0 = 60000 (the host maximum) */
    unsigned max_clients;     /* per listener: 0 = 64 (okdiskd MaxConnections) */
    size_t user_max_upload;   /* user listener pre-spool ceiling: 0 = min(8 GiB, OK_MAX_UPLOAD) */
    size_t share_max_upload;  /* share listener pre-spool ceiling: 0 = min(8 GiB, OK_MAX_UPLOAD) */
} net_options;

/* Load service.json (Go NewServiceConfig: migration, TLS drop). Nothing is bound. 0, or -1 with
 * the reason (the daemon must refuse to start: exit 2, as okdiskd). */
int net_service_open(net_service **out, const net_options *o, const net_hooks *h, char *why, size_t cap);
/* StartFromConfig for the user listener, then the share, against the admin port (collision
 * check). A failure is recorded as the listener's "error" and logged; never fatal. Once. */
void net_service_start(net_service *s, unsigned admin_port);
/* First stop signal: refuse admin changes (400 shutting_down) and answer new requests on every
 * listener 503 shutting_down (Retry-After: 5); in-flight requests see net_req_recheck() = 503. */
void net_service_drain(net_service *s);
/* Stop every listener (running handlers finish first), join their threads, free everything. */
void net_service_close(net_service *s);

/* Admin routes, after main.c's admin guard (X-OKDisk-Admin, Sec-Fetch-Site, fixture check):
 * exactly the paths /api/listener and /api/share, every method (GET view, PUT change; others 404
 * not_found, as admin.go). Returns 1 for any other path, 0 = reply set, -1 = 500. */
int net_admin_handle(net_service *s, const ok_request *req, ok_response *res);
/* /api/status "service" values (Go Listener.Status(), Share.Status(), Config.Notice()): appends
 * one JSON value each: {"error":..,"host":..,"port":..,"running":..} (host/port only while
 * running), {"acl_rules","backend","error","host","port","running","writable"} / {"backend":null,
 * "error":..,"running":false}, and the notice string or null. */
struct app_buf;
void net_status_json(net_service *s, net_kind kind, struct app_buf *b);
void net_notice_json(net_service *s, struct app_buf *b);
/* Live configured user_listener.max_upload_bytes (default NET_DEFAULT_MAX_UPLOAD) and whether
 * service.json already existed or PUT /api/listener has been saved. Thread-safe. */
long long net_service_user_max_upload(net_service *s);
int net_service_has_user_config(net_service *s);

/* ---- per request (hooks) ------------------------------------------------------------------------- */

/* Share: Go dav requestGuard after the draining check: Host missing 400, Origin 403, cross-site
 * Sec-Fetch-Site 403, a non-loopback Host on a loopback-bound share 421, Upgrade/Trailer 400,
 * Content-Encoding other than identity 415, Expect other than 100-continue 417. 0 or a status
 * (reply as Go writeReject / directError). */
int net_share_guard(const net_req *nr, const ok_request *req);

/* Share: Go Server.ServeHTTP's early refusal + authorizeRequest. top = the decoded first path
 * segment, NULL or "" for the share root; mutation = the method changes something (PUT, MKCOL,
 * DELETE, MOVE, COPY, PROPPATCH, LOCK, UNLOCK; a COPY to another top-level directory passes 0
 * and authorises its destination with net_dir_access(..) == NET_RW). Returns 0 = allowed, or the
 * status to reject with (403, 404 passes through only from hooks, 405 for a mutation on a
 * read-only share without ACL). *out (optional) gets the effective level of the request:
 * NET_RW means "writable" for Allow/supportedlock, root_rw whether the root itself is writable,
 * and the resolved top (is_pool/id) when top was given and found. */
typedef struct net_auth {
    net_access access;
    int root_rw;
    int has_top;
    net_top top;
} net_auth;
int net_share_authorize(const net_req *nr, const char *top, int mutation, net_auth *out);

/* Level for one directory or pool id (Go allowReadDir / allowWriteDir): share with ACL = Eval
 * (no peer = NET_NONE); share without ACL = NET_RW when writable, else NET_RO; user listener =
 * NET_RW. Always clamped to NET_RO when !writes_ok. */
net_access net_dir_access(const net_req *nr, const char *id);
/* PROPFIND of the share root: 1 if the child id is listed (Go: with ACL, Eval >= ro). */
int net_root_child_visible(const net_req *nr, const char *id);
/* Share: Go Server.isWritable for Allow headers (ACL: any rw rule reachable; else writable),
 * on the CURRENT policy; 0 when !writes_ok. */
int net_share_writable(const net_req *nr);
/* Before a commit, under the storage lock (Go checkWriteUnderLock): 0 = the policy the request
 * started with is still current; else 503 (draining), 403 (ACL now active) or 405 (read-only). */
int net_req_recheck(const net_req *nr);
/* Number of rules of the snapshot (Go ACLRuleCount). */
size_t net_req_acl_rules(const net_req *nr);

/* Tests only (native/compat/net): a net_req for the running listener of `kind`, as if a request
 * from `peer` (NULL = unknown) arrived now, with writes_ok as given. Never wire this to anything a
 * client controls. 0, or -1 when that listener is not running. Release with net_req_release. */
int net_req_for_test(net_service *s, net_kind kind, const net_ip *peer, int writes_ok, net_req *out);
void net_req_release(net_req *nr);

#endif
