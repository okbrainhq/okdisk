/* dav_util.h - shared helpers of the native DAV / direct API (native/dav*.c): growable buffers,
 * escaping, path rules, private staging files, the write gate and SHA-256. */
#ifndef NATIVE_DAV_UTIL_H
#define NATIVE_DAV_UTIL_H

#include "app.h"
#include <stddef.h>
#include <stdint.h>

/* Limits (bytes). Paths and segments follow linux/pool/paths.go (ValidPath). Per-file share limit
 * comes live from app_share_max_bytes(a) (matches Go's --max-temp-bytes, clamped to OK_MAX_UPLOAD). */
#define DU_MAX_SEGMENT 255
#define DU_MAX_PATH 1024

/* ---- growable buffer (an allocation failure sets oom; later calls are no-ops) ---- */
typedef struct {
    char *p;
    size_t len, cap;
    int oom;
} dbuf;

void db_init(dbuf *b);
void db_free(dbuf *b);
void db_put(dbuf *b, const void *data, size_t n);
void db_puts(dbuf *b, const char *s);
void db_printf(dbuf *b, const char *fmt, ...) __attribute__((format(printf, 2, 3)));
void db_xml(dbuf *b, const char *s);            /* XML text / attribute escaping */
void db_json_str(dbuf *b, const char *s);       /* quoted JSON string, Go encoding/json escaping */
void db_href(dbuf *b, const char *path);        /* percent-encode all but [A-Za-z0-9-._~/] */
void db_path_escape(dbuf *b, const char *s);    /* Go url.PathEscape (so '/' is %2F) */

/* ---- text and path rules ---- */
int du_utf8_valid(const char *s, size_t n);
int du_valid_segment(const char *s, size_t n); /* linux/dav isValidDAVSegment */
int du_valid_rel(const char *p);               /* linux/pool ValidPath, also valid UTF-8 */
/* Percent-decode src[n] (no '+' rule) into out[cap]; 0, or -1 on a bad escape or overflow. */
int du_pct_decode(const char *src, size_t n, char *out, size_t cap, size_t *outn);
/* parent ("" for top level) and last segment of a relative path, into fixed buffers */
void du_split(const char *rel, char *parent, size_t pcap, const char **name);
int du_join(char *out, size_t cap, const char *a, const char *b); /* "a/b", "b" when a is "" */
int du_casefold_eq(const char *a, const char *b);                 /* ASCII-only case folding */
int du_is_hex(const char *s, size_t n);                            /* exactly n lowercase hex */

/* ---- request headers ---- */
/* 1 when the header is present at all (also when repeated or malformed), else 0. */
int du_has_header(const ok_request *req, const char *name);

/* ---- private staging under RUN/dav (RUN = a->run_tmp, this process's own mkdtemp directory) ---- */
/* Ensure RUN/dav exists and is private; path into out[cap]. 0 or -1. */
int du_stage_dir(app *a, char *out, size_t cap);
/* Create a new empty staging file; path_out gets its name. Returns an O_RDWR fd or -1. */
int du_stage_file(app *a, char *path_out, size_t cap);
/* A unique staging name that does not exist yet (for engine output files). */
int du_stage_name(app *a, char *path_out, size_t cap);
/* Open an anonymous unlinked O_RDWR staging file under RUN/dav (O_TMPFILE with mkostemp+unlink fallback). */
int du_open_anon_tmp(app *a);
/* Open a small in-memory regular fd (Linux memfd_create, fallback to du_open_anon_tmp). */
int du_open_memfd(app *a);
/* 1 if shared transfer budget and RUN/dav free space allow staging n bytes (leaving
 * app_disk_reserve(a) free), else 0. */
int du_staging_room(app *a, uint64_t n);
/* n random bytes (getrandom). 0 or -1. */
int du_random(void *buf, size_t n);
/* Copy n bytes of in (from offset 0, pread) to out. 0 or -1. */
int du_copy_fd(int in, int out, uint64_t n);

/* ---- the write gate ----
 * app_writes_enabled (common.c, app.h), re-checked on every request: a->state is ROOT/state,
 * ROOT canonical, owned by us and not group/other writable, the pilot marker (only
 * pilot/fixture.sh makes it: a disposable scratch fixture), and ROOT/.okdisk-dav-writable holding
 * exactly APP_WRITABLE_LINE (an explicit, per-fixture opt-in, also for the /v1 user API). */
int du_writes_enabled(const app *a);
/* 1 when a->state is a->root + "/state" (reads need it too). */
int du_state_ok(const app *a);

/* ---- WebDAV paths and HTTP helpers (dav_http.c; linux/dav/path.go) ----
 * A DAV path is canonical as in linux/dav: "/" (the share root), "/top" or "/top/rel..." without
 * the /dav mount prefix; segments are decoded and valid (du_valid_segment).
 * The mount ("/dav" by default) is per thread: du_set_mount("") for a request on the network
 * share (dav_handle_share), du_set_mount(NULL) to go back to "/dav". */
void du_set_mount(const char *mount);
const char *du_mount(void);
#define DU_TARGET_LIMIT 4096
/* Raw origin-form target below the mount (the part after "/dav", may be "") -> DAV path.
 * 0 or an HTTP status (400, 414). *trailing: the raw path ended in '/' (and is not "/"). */
int du_decode_target(const char *src, char *out, size_t cap, int *trailing);
/* A Destination value or an If tagged URI: absolute-path ("/dav/...") or http://host/dav/...
 * (same origin as host). 0, 400, 414, or 502 (another origin, https, or outside /dav). */
int du_decode_uri(const char *host, const char *uri, char *out, size_t cap, int *trailing);
/* Split a DAV path: top segment into top[tcap] ("" for "/"), *rel points into path ("" for none). */
void du_dav_split(const char *path, char *top, size_t tcap, const char **rel);
int du_path_within(const char *p, const char *root); /* linux/dav pathWithin */
/* parent of a DAV path ("/" for "/top"); -1 for "/". */
int du_dav_parent(const char *p, char *out, size_t cap);
/* <D:href> text: "/dav" + encodeDAVHref(path) (+ '/' for a collection other than "/"). */
void db_dav_href(dbuf *b, const char *path, int collection);
/* writeXMLEscaped (attr: also '"', CR, LF, TAB as references). */
void db_xml_go(dbuf *b, const char *s, int attr);
/* IMF-fixdate of sec ("" when sec < 0 or the year is outside 1601..9999). */
void du_http_date(int64_t sec, char out[40]);
void du_iso_date(int64_t sec, char out[40]);
/* parseIMFDate: 0 and *out, or -1. */
int du_parse_imf(const char *s, int allow_offset, int64_t *out);
/* parseMtime: header 1 = X-OC-Mtime (integer seconds), 0 = PROPPATCH value. 0 and *ns, or -1. */
int du_parse_mtime(const char *v, int header, int64_t *ns);
const char *du_content_type(const char *name);
/* matchETagList: 1 when the list matches tag ("\"sha\"" or "" for none). */
int du_match_etag_list(const char *hdr, const char *tag, int weak_ok);
/* http.StatusText for the statuses DAV replies use. */
const char *du_status_text(int st);
/* Read header name into out[cap]: 1 present (OK), 0 missing, -1 present but unusable (repeated,
 * malformed or too long). */
int du_header(const ok_request *req, const char *name, char *out, size_t cap);

/* ---- SHA-256 (backed by libokdisk hardware-accelerated sha256) ---- */
typedef struct {
    uint64_t opaque[16];
} du_sha;
void du_sha_init(du_sha *s);
void du_sha_update(du_sha *s, const void *data, size_t n);
void du_sha_hex(du_sha *s, char out[65]);
/* Hash n bytes of fd from offset 0. 0 or -1. */
int du_sha_fd(int fd, uint64_t n, char out[65]);

#endif
