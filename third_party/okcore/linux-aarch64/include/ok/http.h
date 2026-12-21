/* OkCore embeddable HTTP: a sans-I/O HTTP/1.x request framework for programs
 * that own their sockets and event loop.
 *
 * The caller reads bytes, appends them to one buffer per connection and hands
 * that buffer to ok_http_serve(). OkCore parses the request head
 * incrementally, applies the request rules (GET only, no bodies, an optional
 * caller admission policy such as Host/Origin), matches exact and prefix
 * routes (reserved namespaces included), maps the rest to static files under
 * a web root and writes every answer head and error through the caller's
 * output callback. OkCore never touches a socket, a file, the clock or a
 * thread, and never allocates: the caller's file callback opens and streams
 * files, and the caller decides when to read, write and close.
 *
 * Self-contained: this header, src/ok_web.c and its private sibling header
 * src/ok_http_head.h need only a C11 compiler and <stdbool.h> <stddef.h>
 * <stdint.h> <string.h> (no OS headers, no ok.h, no pthreads), so they may be
 * vendored on their own (docs/http.md). The library build (libokcore.a) ships
 * them too; ok_app in ok/ok.h is unrelated and unchanged.
 *
 * Wire contract (docs/http.md has the details):
 *  - heads up to OK_HTTP_MAX_HEAD bytes and OK_HTTP_MAX_HEADERS lines (431),
 *    strict CRLF, no folding, NUL/controls rejected (400), HTTP/1.x only (505);
 *  - order of checks: parse (400/431/505), admit (caller, e.g. 403), method
 *    (405 with "Allow: GET"; HEAD gets 405/admit heads without a body), body
 *    (400 for any Transfer-Encoding, a Content-Length other than exactly "0",
 *    or more than one Content-Length), routes, static files, 404;
 *  - every head carries Content-Type, Content-Length, Cache-Control: no-cache,
 *    Connection: close, X-Content-Type-Options: nosniff, X-Frame-Options: DENY
 *    and Cross-Origin-Resource-Policy: same-origin; extra fields are
 *    validated name/value pairs, never raw header text;
 *  - upgrades: a handler writes the 101 and returns OK_HTTP_UPGRADED; the
 *    bytes after the head are handed back for the new protocol.
 */
#ifndef OK_HTTP_H
#define OK_HTTP_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#define OK_HTTP_VERSION "0.6.0"     /* equals OK_VERSION of the OkCore release */
#define OK_HTTP_MAX_HEAD 8192       /* request line + headers + empty line -> 431 */
#define OK_HTTP_MAX_HEADERS 64      /* header lines -> 431 */
#define OK_HTTP_MAX_RESPONSE_HEAD 4096 /* a response head that does not fit is refused */
#define OK_HTTP_MAX_FILE_PATH 4096  /* web root + path + NUL; longer -> 404 */

/* ---- Strings ------------------------------------------------------------ */

/* A byte range inside the caller's buffer; not NUL-terminated. */
typedef struct ok_http_str {
    const char *s;
    size_t len;
} ok_http_str;

bool ok_http_eq(ok_http_str s, const char *text);          /* exact */
bool ok_http_eq_nocase(ok_http_str s, const char *text);   /* ASCII case-insensitive */
bool ok_http_starts_with(ok_http_str s, const char *prefix); /* exact prefix */

/* ---- Request heads ------------------------------------------------------- */

typedef struct ok_http_request {
    ok_http_str method;   /* RFC 9110 token, as sent (case-sensitive) */
    ok_http_str target;   /* origin-form target: path plus "?query" if any */
    ok_http_str path;     /* starts with '/', without the query, not decoded */
    ok_http_str query;    /* after the first '?'; empty (len 0) if none */
    unsigned minor;       /* HTTP/1.<minor>: 0 for "1.0", 1 for "1.1".."1.9" */
    unsigned n_headers;
    struct {
        ok_http_str name;  /* RFC 9110 token */
        ok_http_str value; /* without leading/trailing SP and HTAB */
    } headers[OK_HTTP_MAX_HEADERS];
} ok_http_request;

/* Looks for a complete request head at the start of buf[0..len). Returns its
 * length in bytes (what follows belongs to a body or an upgraded protocol), 0
 * when more input is needed, or the negative HTTP status to refuse it with:
 * -400 malformed, -431 too large, -505 not HTTP/1.x. On success the strings
 * in *req point into buf, which must stay unchanged while they are used. */
int ok_http_parse(const char *buf, size_t len, ok_http_request *req);

/* Incremental form: the same results, but bytes already scanned are not
 * looked at again. buf must hold every byte received so far for this request
 * (appended in place, never changed); ok_http_parser_init() before the first
 * byte of each request. */
typedef struct ok_http_parser {
    size_t scanned; /* private */
} ok_http_parser;

void ok_http_parser_init(ok_http_parser *p);
int ok_http_parser_feed(ok_http_parser *p, const char *buf, size_t len, ok_http_request *req);

/* Number of headers named `name` (ASCII case-insensitive); *value (optional)
 * gets the first one's value, or an empty string. */
unsigned ok_http_header(const ok_http_request *req, const char *name, ok_http_str *value);

/* Whether any header `name` lists `token` (case-insensitive) in its
 * comma-separated value, e.g. ("Connection", "upgrade"). */
bool ok_http_has_token(const ok_http_request *req, const char *name, const char *token);

/* 0 for a GET without a body; 405 for any other method (HEAD included);
 * 400 for a GET that announces a body: any Transfer-Encoding, a
 * Content-Length other than exactly "0", or more than one Content-Length. */
int ok_http_check_get(const ok_http_request *req);

/* Whether a request path may name a file under the web root: only
 * A-Z a-z 0-9 . _ - and '/', a leading '/', no empty segment (so no trailing
 * '/'), no segment that starts with '.' (so no ".."). "/" itself is false. */
bool ok_http_path_ok(ok_http_str path);

/* ---- Content types and reasons ------------------------------------------ */

typedef struct ok_http_type {
    const char *ext;  /* ".webp" (with the dot; matched case-insensitively) */
    const char *type; /* "image/webp" */
} ok_http_type;

/* Content-Type by the extension of the last path segment: .html .css .js
 * (with "; charset=utf-8"), .json .svg .png .ico .woff2, .txt (charset);
 * anything else "application/octet-stream". */
const char *ok_http_content_type(const char *path);

/* Same, but `types[0..n)` is consulted first (may be NULL when n is 0). */
const char *ok_http_content_type_ex(const char *path, const ok_http_type *types, size_t n);

/* RFC 9110 reason phrase, "Error" for unknown codes. */
const char *ok_http_reason(int status);

/* ---- Responses ----------------------------------------------------------- */

/* An extra response header. name: an RFC 9110 token that is not one of the
 * headers OkCore writes itself (Content-Type, Content-Length, Cache-Control,
 * Connection, X-Content-Type-Options, X-Frame-Options,
 * Cross-Origin-Resource-Policy) nor Transfer-Encoding; in a 101 not Upgrade,
 * Connection, Content-Length or Transfer-Encoding. value: visible ASCII, SP
 * and HTAB only (no CR, LF, NUL, no bytes >= 0x7F). Anything else makes the
 * whole response refused: nothing is written and -1 is returned. */
typedef struct ok_http_field {
    const char *name;
    const char *value;
} ok_http_field;

/* Where answers go: write() appends bytes to the connection's output queue
 * and returns 0, or -1 if it cannot (the connection should then be dropped).
 * Initialize as { write, conn } (bytes and error 0); ok_http_* calls keep
 * `bytes` and `error` up to date. Once write() has failed, `error` stays set
 * and nothing more is written. A refused response does not set it. */
typedef int (*ok_http_write_fn)(void *ctx, const void *data, size_t len);

typedef struct ok_http_out {
    ok_http_write_fn write;
    void *ctx;          /* the caller's connection */
    uint64_t bytes;     /* bytes handed to write() by ok_http_* calls */
    int error;          /* latched: a write() failed */
} ok_http_out;

/* Formats a response head into dst[0..cap):
 *   HTTP/1.1 <status> <reason>\r\n
 *   Content-Type: <type>\r\n
 *   Content-Length: <length>\r\n
 *   Cache-Control: no-cache\r\n
 *   Connection: close\r\n
 *   X-Content-Type-Options: nosniff\r\n
 *   X-Frame-Options: DENY\r\n
 *   Cross-Origin-Resource-Policy: same-origin\r\n
 *   <fields, in order>\r\n
 * Returns the length (not NUL-terminated), or 0 if status is not 200..599,
 * type or a field is invalid, or it does not fit. */
size_t ok_http_format_head(char *dst, size_t cap, int status, const char *type,
                           uint64_t length, const ok_http_field *fields, size_t n_fields);

/* Writes such a head; the caller then writes exactly `length` body bytes
 * (e.g. streams a file). 0, or -1 (refused or write failed). */
int ok_http_respond_head(ok_http_out *out, int status, const char *type, uint64_t length,
                         const ok_http_field *fields, size_t n_fields);

/* Head plus body. */
int ok_http_respond(ok_http_out *out, int status, const char *type, const void *body,
                    size_t len, const ok_http_field *fields, size_t n_fields);

/* "text/plain; charset=utf-8" error with body "<status> <reason>\n".
 * with_body false (an answer to HEAD) keeps the Content-Length of that body
 * but writes no body. */
int ok_http_respond_error(ok_http_out *out, int status, const ok_http_field *fields,
                          size_t n_fields, bool with_body);

/* "HTTP/1.1 101 Switching Protocols\r\nUpgrade: <protocol>\r\n
 * Connection: Upgrade\r\n" + fields + "\r\n" (no other headers). */
int ok_http_respond_switch(ok_http_out *out, const char *protocol,
                           const ok_http_field *fields, size_t n_fields);

/* ---- WebSocket upgrade (RFC 6455 4.2) -----------------------------------
 * OkCore checks the request and writes the 101 / 426 heads; the caller
 * computes Sec-WebSocket-Accept (SHA-1 + base64) and owns the frames. */

/* Checks an upgrade request (Origin and capacity are the caller's policy):
 * 426 unless HTTP/1.1 with an "Upgrade: websocket" token, a
 * "Connection: Upgrade" token and exactly one "Sec-WebSocket-Version: 13";
 * then 400 unless exactly one Sec-WebSocket-Key that is the canonical base64
 * of 16 bytes (24 characters: 22 of the alphabet, the last of them A, Q, g or
 * w, then "=="). 0 with *key (optional) set to that key: hashing it cannot
 * fail. */
int ok_http_ws_check(const ok_http_request *req, ok_http_str *key);

/* The 101 head: "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n
 * Connection: Upgrade\r\nSec-WebSocket-Accept: <accept>\r\n\r\n". accept
 * must be 28 base64 characters (refused otherwise). */
int ok_http_ws_respond(ok_http_out *out, const char *accept);

/* An error for a refused upgrade, with body; 426 also carries
 * "Upgrade: websocket" and "Sec-WebSocket-Version: 13". */
int ok_http_ws_refuse(ok_http_out *out, int status);

/* ---- Dispatch ------------------------------------------------------------ */

/* Results of ok_http_serve / ok_http_dispatch, and what handlers return. */
enum {
    OK_HTTP_NEED_MORE = 0, /* serve only: head incomplete, read more and call again */
    OK_HTTP_DONE = 1,      /* a complete answer was written: send it, then close */
    OK_HTTP_UPGRADED = 2,  /* 101 written: bytes after the head belong to the new protocol */
    OK_HTTP_DEFERRED = 3,  /* nothing written yet: the caller answers later on `out` */
    OK_HTTP_NEXT = 4,      /* handler only: not mine, keep matching (write nothing) */
    OK_HTTP_FAILED = -1    /* write failed, or a handler broke the rules: drop the connection */
};

/* A route or file handler. Return OK_HTTP_DONE / UPGRADED / DEFERRED /
 * NEXT as above, or an HTTP status 400..599 (having written nothing) to have
 * OkCore answer with ok_http_respond_error. Returning DONE or UPGRADED
 * without writing, or anything else having written nothing, becomes 500. */
typedef int (*ok_http_handler)(ok_http_out *out, const ok_http_request *req, void *user);

#define OK_HTTP_PREFIX 1u /* ok_http_route.flags: `path` is a prefix */

typedef struct ok_http_route {
    const char *path;        /* exact path, or a prefix with OK_HTTP_PREFIX */
    unsigned flags;
    ok_http_handler handler; /* NULL: reserved namespace, answered 404 */
    void *user;
} ok_http_route;

/* Static files. `file` is the web root joined with the request path ("/"
 * means `index`), NUL-terminated and only valid during the call; `type` is
 * its Content-Type. Typically: stat/open `file` as a regular file, then
 * ok_http_respond_head(out, 200, type, size, NULL, 0), queue the body and
 * return OK_HTTP_DONE; or return 404. */
typedef int (*ok_http_file_fn)(ok_http_out *out, const ok_http_request *req,
                               const char *file, const char *type, void *user);

/* Admission policy (e.g. Host and Origin): 0 to go on, or an HTTP status
 * 400..599 to refuse with (OkCore writes it). Runs after parsing, before the
 * method check. Like OkCore's own 405, the refusal of a HEAD request has no
 * body (the head keeps its Content-Length). */
typedef int (*ok_http_admit_fn)(const ok_http_request *req, void *user);

typedef struct ok_http_site {
    const ok_http_route *routes; /* tried in order; first match wins */
    size_t n_routes;
    ok_http_admit_fn admit;      /* NULL: admit everything */
    const char *root;            /* web root directory; NULL: no static files */
    const char *index;           /* file for "/", NULL: "/index.html" */
    const ok_http_type *types;   /* extra extensions, before the default table */
    size_t n_types;
    ok_http_file_fn file;        /* NULL: no static files */
    void *user;                  /* passed to admit and file */
} ok_http_site;

/* The first route matching `path` (exact, or prefix with OK_HTTP_PREFIX),
 * or NULL; for callers that keep sub-tables of their own. */
const ok_http_route *ok_http_route_match(const ok_http_route *routes, size_t n,
                                         ok_http_str path);

/* Runs the rules, routes and static files for a parsed request (as
 * ok_http_serve does after parsing). Returns DONE, UPGRADED, DEFERRED or
 * FAILED. */
int ok_http_dispatch(const ok_http_site *site, ok_http_out *out, const ok_http_request *req);

/* Parses buf[0..len) with *p (NULL: ok_http_parse) and, once the head is
 * complete, answers it: a malformed head gets its 400/431/505 error, a good
 * one goes to ok_http_dispatch. *head_len (optional) gets the head length (0
 * while more is needed or on a parse error); after OK_HTTP_UPGRADED,
 * buf[*head_len..len) is the new protocol's first input. */
int ok_http_serve(const ok_http_site *site, ok_http_parser *p, ok_http_out *out,
                  const char *buf, size_t len, size_t *head_len);

#ifdef __cplusplus
}
#endif

#endif /* OK_HTTP_H */
