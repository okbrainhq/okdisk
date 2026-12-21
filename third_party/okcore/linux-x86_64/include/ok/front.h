/* OkCore front: a bounded, blocking-handler HTTP/1.1 server for the request
 * path of a production web app, with a streaming relay to one loopback
 * upstream (e.g. a Next.js server on 127.0.0.1).
 *
 * Separate from the local-only host in ok/ok.h (unchanged) and from the
 * sans-I/O framework in ok/http.h. Self-contained: this header,
 * src/ok_front.c and the private header-only parser src/ok_http_head.h need
 * only C11, POSIX.1-2008 and pthreads (compile and link ok_front.c with
 * -pthread); no other OkCore .c source and no third-party code.
 *
 * Deployment: plain HTTP/1.1 only. Public TLS, HTTP/2 and HTTP/3 are
 * terminated by a reverse proxy or load balancer in front; ok_front never
 * sees them. The TCP peer is that proxy; forwarding headers it adds
 * (X-Forwarded-*) are data until the handler decides to trust them.
 *
 * Model: one thread accepts connections and waits for complete request heads
 * (so idle and slow connections cost no worker); `workers` threads each run
 * one request at a time through the blocking handler. The handler reads the
 * body (bounded), then answers with exactly one of: ok_front_res_send /
 * _error / _redirect / _file, a stream (ok_front_res_begin + _write), or
 * ok_front_forward. req/res and every string from them are valid only until
 * the handler returns, and only on the handler's thread.
 *
 * Wire contract (docs/front.md has the details):
 *  - request head: strict CRLF, no folding, no whitespace before ':', token
 *    names, no controls; HTTP/1.0 and 1.1 only (505); origin-form target
 *    starting with '/' (400); exactly one valid Host on 1.1 (400), optional
 *    allow list (421); limits answer 414/431; CONNECT/TRACE get 405;
 *  - request body: Content-Length (one, digits only) or Transfer-Encoding
 *    exactly "chunked" (HTTP/1.1); both together, duplicates, other codings
 *    or chunk extensions are refused (400/501); trailers are read, bounded
 *    and dropped; "Expect: 100-continue" is answered on the first body read;
 *  - responses: Date, Content-Length or chunked framing (close-delimited for
 *    HTTP/1.0) and Connection are written by the front; a HEAD request gets
 *    the same head without a body; 204/304 never carry a body;
 *  - keep-alive with pipelined requests served in order; the connection is
 *    closed after errors, unread bodies (a short unread Content-Length body
 *    is read off instead), HTTP/1.0 and while stopping.
 */
#ifndef OK_FRONT_H
#define OK_FRONT_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define OK_FRONT_API 1 /* revision of this header's contract */

/* Defaults (used when the ok_front_config field is 0) and hard caps. */
#define OK_FRONT_DEFAULT_WORKERS 16         /* cap 256 */
#define OK_FRONT_DEFAULT_MAX_CONNS 256      /* cap 4096 */
#define OK_FRONT_DEFAULT_QUEUE 64           /* cap 4096 */
#define OK_FRONT_DEFAULT_MAX_HEAD 16384     /* cap 65536 */
#define OK_FRONT_DEFAULT_MAX_TARGET 8192    /* at most max_head */
#define OK_FRONT_MAX_HEADERS 100            /* request header lines -> 431 */
#define OK_FRONT_DEFAULT_MAX_BODY 1048576   /* 1 MiB */
#define OK_FRONT_DEFAULT_HEAD_TIMEOUT_MS 10000
#define OK_FRONT_DEFAULT_IDLE_TIMEOUT_MS 5000
#define OK_FRONT_DEFAULT_IO_TIMEOUT_MS 30000
#define OK_FRONT_DEFAULT_DRAIN_MS 10000
#define OK_FRONT_DEFAULT_KEEPALIVE_REQUESTS 100
#define OK_FRONT_MAX_RES_HEADERS 64         /* ok_front_res_header lines per response */
#define OK_FRONT_MAX_RES_HEADER_BYTES 16384 /* their total size */
#define OK_FRONT_DEFAULT_CONNECT_TIMEOUT_MS 2000   /* ok_front_upstream */
#define OK_FRONT_DEFAULT_UPSTREAM_HEAD_TIMEOUT_MS 60000
#define OK_FRONT_DEFAULT_UPSTREAM_IDLE_TIMEOUT_MS 60000
#define OK_FRONT_MAX_UPSTREAM_HEAD 65536    /* upstream response head -> 502 */

/* Results. Negative values may be returned from the handler as they are. */
enum {
    OK_FRONT_OK = 0,
    OK_FRONT_E_INVALID = -1,          /* bad argument or call order        (handler: 500) */
    OK_FRONT_E_TOO_LARGE = -2,        /* request body over the limit       (413) */
    OK_FRONT_E_BAD = -3,              /* malformed request body framing    (400) */
    OK_FRONT_E_TIMEOUT = -4,          /* client too slow                   (408) */
    OK_FRONT_E_CLOSED = -5,           /* client gone, or server stopping   (no answer) */
    OK_FRONT_E_UPSTREAM_CONNECT = -6, /* upstream refused / connect timed out: nothing
                                         was sent to it                    (502) */
    OK_FRONT_E_UPSTREAM_TIMEOUT = -7, /* no upstream response head in time (504), or a
                                         silent upstream mid-body */
    OK_FRONT_E_UPSTREAM = -8,         /* upstream closed early or broke HTTP (502) */
    OK_FRONT_E_NOT_FOUND = -9         /* ok_front_res_file: no such regular file (404) */
};

typedef struct ok_front ok_front;
typedef struct ok_front_req ok_front_req;
typedef struct ok_front_res ok_front_res;

/* The request handler. Runs on a worker thread, may block, and is called
 * concurrently (up to `workers` at once): guard shared state.
 * Return 0 after answering. If no response has been started, returning an
 * HTTP status 400..599 or a negative OK_FRONT_E_* makes the front answer
 * with a plain-text error (mapping above); returning 0 or anything else
 * without a response is a 500. Once a response has started the return value
 * is ignored, and a response left incomplete closes the connection. */
typedef int (*ok_front_handler)(ok_front_req *req, ok_front_res *res, void *user);

typedef struct ok_front_config {
    const char *bind_ipv4;    /* numeric IPv4; NULL: "127.0.0.1" (e.g. "0.0.0.0" behind a proxy) */
    uint16_t port;            /* 0: ephemeral, see ok_front_port */
    ok_front_handler handler; /* required */
    void *user;
    unsigned workers;         /* handler threads = requests in flight */
    unsigned max_conns;       /* open connections; more are closed at accept */
    unsigned queue;           /* complete requests waiting for a worker; more get 503 */
    const char *const *hosts; /* NULL: any Host; else NULL-terminated allow list, matched
                                 exactly (ASCII case-insensitive, port included) -> 421 */
    size_t max_head;          /* request line + headers -> 431 */
    size_t max_target;        /* request-target -> 414 */
    uint64_t max_body;        /* request body, any route -> 413 before the handler runs */
    unsigned head_timeout_ms; /* first byte -> complete head (408) */
    unsigned idle_timeout_ms; /* keep-alive: wait for the next request, and for the first byte */
    unsigned io_timeout_ms;   /* no progress reading a body or writing a response */
    unsigned drain_ms;        /* ok_front_stop: time given to requests in flight */
    unsigned keepalive_requests; /* requests per connection */
} ok_front_config;

/* Binds and listens (SO_REUSEADDR); nothing is served until ok_front_run.
 * NULL with errno set (EINVAL for a bad config). The config is copied; the
 * strings it points to (bind_ipv4, hosts) must outlive the ok_front. */
ok_front *ok_front_open(const ok_front_config *cfg);
uint16_t ok_front_port(const ok_front *f);

/* Serves until ok_front_stop, then shuts down gracefully: stops accepting,
 * closes idle connections, lets requests in flight finish for drain_ms
 * (their responses carry "Connection: close"), then cancels the rest
 * (their I/O fails with OK_FRONT_E_CLOSED) and waits for every handler to
 * return. 0, or -1 with errno. Call once, from one thread. */
int ok_front_run(ok_front *f);

/* Async-signal-safe and thread-safe; idempotent. */
void ok_front_stop(ok_front *f);

/* Convenience: SIGINT and SIGTERM call ok_front_stop(f) (one ok_front per
 * process). 0 or -1. The front never relies on SIGPIPE being ignored. */
int ok_front_stop_on_signals(ok_front *f);

/* After ok_front_run has returned (or instead of it). */
void ok_front_free(ok_front *f);

/* ---- Request ------------------------------------------------------------- */

const char *ok_front_req_method(const ok_front_req *req); /* as sent: "GET", "POST", ... */
const char *ok_front_req_path(const ok_front_req *req);   /* raw, starts with '/', not decoded */
const char *ok_front_req_query(const ok_front_req *req);  /* raw, after the first '?'; "" if none */
const char *ok_front_req_target(const ok_front_req *req); /* path[?query] exactly as sent */

/* Numeric IPv4 of the TCP peer (the TLS proxy), never taken from headers. */
const char *ok_front_req_peer(const ok_front_req *req);

/* Value of request header `name` (ASCII case-insensitive), without
 * surrounding spaces/tabs; NULL if absent. When the header was sent more
 * than once this is the first one: check ok_front_req_header_count() where
 * a duplicate would be ambiguous (Authorization, Cookie, ...). */
const char *ok_front_req_header(const ok_front_req *req, const char *name);
unsigned ok_front_req_header_count(const ok_front_req *req, const char *name);

/* All request headers in wire order: i < ok_front_req_headers(req). */
unsigned ok_front_req_headers(const ok_front_req *req);
int ok_front_req_header_at(const ok_front_req *req, unsigned i, const char **name,
                           const char **value);

/* Copies cookie `name` (exact, case-sensitive) from the Cookie header into
 * out[cap], NUL-terminated, surrounding double quotes removed, not decoded.
 * OK_FRONT_OK; OK_FRONT_E_NOT_FOUND; OK_FRONT_E_TOO_LARGE; OK_FRONT_E_BAD
 * when the cookie (or the Cookie header itself) appears more than once. */
int ok_front_req_cookie(const ok_front_req *req, const char *name, char *out, size_t cap);

/* Declared body size: the Content-Length, 0 when there is no body, -1 for a
 * chunked body of unknown size. */
int64_t ok_front_req_body_length(const ok_front_req *req);

/* Streams the decoded body: > 0 bytes stored in buf, 0 at the end of the
 * body, or a negative OK_FRONT_E_* (TOO_LARGE once more than
 * ok_front_config.max_body has arrived, BAD, TIMEOUT, CLOSED). Blocks for at
 * most io_timeout_ms without progress. */
long ok_front_req_read(ok_front_req *req, void *buf, size_t cap);

/* Reads the whole body: at most cap-1 bytes, NUL-terminated, *len (optional)
 * set. OK_FRONT_E_TOO_LARGE when the body does not fit (known up front for a
 * Content-Length, so nothing is read then). */
int ok_front_req_read_all(ok_front_req *req, void *buf, size_t cap, size_t *len);

/* 1 once the client has disconnected (or half-closed) or the drain time of
 * a stop has passed; long-running handlers poll this and return. A FIN
 * behind unread pipelined bytes is seen on Linux only. */
int ok_front_req_cancelled(const ok_front_req *req);

/* Whether a request path may name a file below a directory: only
 * A-Z a-z 0-9 . _ - and '/', a leading '/', no empty segment (so no
 * trailing '/'), no segment starting with '.' (so no ".."). */
int ok_front_path_ok(const char *path);

/* ---- Response ------------------------------------------------------------ */

/* Adds a response header line; call before the response starts. Lines are
 * never merged, so repeated names (Set-Cookie) stay separate. name: an RFC
 * 9110 token other than Content-Length, Transfer-Encoding, Connection,
 * Keep-Alive, Upgrade, Trailer, TE, Date and Content-Type (pass `type`);
 * value: visible ASCII, SP and HTAB. OK_FRONT_E_INVALID otherwise, when the
 * limits above are exceeded, or once the response has started. */
int ok_front_res_header(ok_front_res *res, const char *name, const char *value);

#define OK_FRONT_COOKIE_HTTP_ONLY 1u
#define OK_FRONT_COOKIE_SECURE 2u
#define OK_FRONT_COOKIE_SAMESITE_STRICT 4u /* default: SameSite=Lax */
#define OK_FRONT_COOKIE_SAMESITE_NONE 8u   /* requires OK_FRONT_COOKIE_SECURE */

typedef struct ok_front_cookie {
    const char *name;   /* token */
    const char *value;  /* cookie-octets: visible ASCII except space " , ; \ ; "" allowed */
    const char *path;   /* NULL: "/" */
    const char *domain; /* NULL: host-only */
    long max_age;       /* > 0: seconds; 0: session cookie; < 0: delete (Max-Age=0) */
    unsigned flags;     /* OK_FRONT_COOKIE_* */
} ok_front_cookie;

/* Adds one validated "Set-Cookie" line (same rules as ok_front_res_header). */
int ok_front_res_cookie(ok_front_res *res, const ok_front_cookie *cookie);

/* Complete responses. status 200..599; type: Content-Type value, or NULL
 * for none (required when len > 0). OK_FRONT_OK, OK_FRONT_E_INVALID
 * (nothing sent) or OK_FRONT_E_CLOSED / _TIMEOUT (client gone or stalled). */
int ok_front_res_send(ok_front_res *res, int status, const char *type, const void *body,
                      size_t len);
/* "text/plain; charset=utf-8" body "<status> <reason>\n". */
int ok_front_res_error(ok_front_res *res, int status);
/* status 301, 302, 303, 307 or 308; location: visible ASCII. */
int ok_front_res_redirect(ok_front_res *res, int status, const char *location);

/* Streams a regular file with Content-Length. `path` is trusted: the front
 * opens exactly what it is given (build it from checked parts, see
 * ok_front_path_ok). OK_FRONT_E_NOT_FOUND (nothing sent) if it is not an
 * existing regular file. Add ETag/Cache-Control with ok_front_res_header. */
int ok_front_res_file(ok_front_res *res, int status, const char *type, const char *path);

/* A streamed response of unknown length (also server-sent events: type
 * "text/event-stream"). ok_front_res_begin sends the head; each
 * ok_front_res_write sends its bytes at once (one chunk, no buffering) and
 * returns when the kernel has taken them, or OK_FRONT_E_TIMEOUT / _CLOSED
 * after io_timeout_ms without progress: slow clients push back on the
 * handler. The stream ends when the handler returns. */
int ok_front_res_begin(ok_front_res *res, int status, const char *type);
int ok_front_res_write(ok_front_res *res, const void *data, size_t len);

/* 1 once a response head has been sent (or handed to ok_front_forward). */
int ok_front_res_started(const ok_front_res *res);

/* ---- Relay to a loopback upstream ---------------------------------------- */

typedef struct ok_front_field {
    const char *name;
    const char *value;
} ok_front_field;

/* Optional filter for upstream response header lines (after the built-in
 * drops, in wire order, repeated names one call each). Return 0 to drop the
 * line, non-zero to keep it. To replace the value, point *value at another
 * string (visible ASCII, SP, HTAB; it is copied before the next call) and
 * return non-zero. `status` is the upstream status. Runs on the handler's
 * thread, before any response byte is sent. */
typedef int (*ok_front_header_filter)(void *user, int status, const char *name,
                                      const char **value);

#define OK_FRONT_UP_EXACT 1u /* ok_front_upstream.flags: copy no client header at all;
                                the request carries only `set` (plus Host and framing) */

typedef struct ok_front_upstream {
    uint16_t port;             /* required; the address is always 127.0.0.1 */
    unsigned flags;            /* OK_FRONT_UP_* */
    const char *target;        /* NULL: the request-target as sent; else origin-form "/p?q" */
    const char *host;          /* Host sent upstream; NULL: the client's Host */
    const ok_front_field *set; /* request headers added by the server, in order, repeats
                                  allowed (token names, values without controls; not Host
                                  or a framing/hop-by-hop name). A client header of the
                                  same name is dropped, so these cannot be spoofed. */
    size_t n_set;
    const char *const *strip;  /* more client request headers to drop: NULL-terminated,
                                  case-insensitive, a trailing '*' makes it a prefix */
    const char *const *hide;   /* upstream response headers to drop; same syntax */
    ok_front_header_filter filter; /* NULL: keep every remaining response header */
    void *filter_user;
    uint64_t max_body;         /* lower request body cap for this call; 0, or more than
                                  ok_front_config.max_body: that one */
    unsigned connect_timeout_ms;
    unsigned head_timeout_ms;  /* request sent -> upstream response head */
    unsigned idle_timeout_ms;  /* gap between upstream body bytes; for SSE set it above
                                  the upstream's heartbeat interval */
} ok_front_upstream;

/* Sends this request once to http://127.0.0.1:<port> on a fresh connection
 * and relays the response as it arrives. Request and response bodies are
 * streamed through a fixed buffer (never spooled) in both framings
 * (Content-Length and chunked, re-framed per hop); every upstream read is
 * written to the client immediately, so SSE passes through unbuffered.
 *  - Never retried or replayed, redirects are never followed (3xx is
 *    relayed as is), 1xx interim responses are dropped, upgrades refused.
 *  - Dropped from the client request: Connection and the headers it names,
 *    Keep-Alive, Proxy-*, TE, Trailer, Transfer-Encoding, Upgrade, Expect;
 *    Forwarded, X-Forwarded-*, X-Real-IP; Next.js internals
 *    (x-middleware-* except x-middleware-prefetch, x-invoke-*,
 *    x-matched-path, x-now-route-matches, x-prerender-revalidate*,
 *    x-next-revalidat*, x-nextjs-internal*, next-resume); `strip`; and
 *    every name in `set` (all compared with '_' read as '-'). Then `set`
 *    is added. Re-add forwarding headers through `set` after checking
 *    them. With OK_FRONT_UP_EXACT nothing is copied: `set` is the whole
 *    list.
 *  - Dropped from the upstream response: hop-by-hop headers, trailers,
 *    `hide`, and what `filter` drops. Headers added with
 *    ok_front_res_header before the call are sent too and replace upstream
 *    headers of the same name (Set-Cookie lines are kept from both).
 *    Repeated upstream lines (Set-Cookie) stay separate and in order.
 *  - Backpressure: nothing is read from one side while the other cannot
 *    take it. Cancellation: when the client disconnects, stalls for
 *    io_timeout_ms or the server's drain time passes, the upstream
 *    connection is closed at once.
 * OK_FRONT_OK once the response has been relayed completely. Otherwise a
 * negative OK_FRONT_E_*: if !ok_front_res_started(res) nothing was sent to
 * the client, so answer yourself (e.g. 503 for _UPSTREAM_CONNECT) or return
 * the result from the handler (502/504/413/400/408); if it had started, the
 * failure was mid-body and the client connection is closed. A second call
 * is refused (OK_FRONT_E_INVALID) unless the first was _UPSTREAM_CONNECT. */
int ok_front_forward(ok_front_req *req, ok_front_res *res, const ok_front_upstream *up);

#ifdef __cplusplus
}
#endif

#endif /* OK_FRONT_H */
