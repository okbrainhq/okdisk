/* dav_util.h - shared helpers of the native DAV / direct API (native/dav*.c): growable buffers,
 * escaping, path rules, private staging files, the write gate and SHA-256. */
#ifndef NATIVE_DAV_UTIL_H
#define NATIVE_DAV_UTIL_H

#include "app.h"
#include <stddef.h>
#include <stdint.h>

/* Limits (bytes). Paths and segments follow linux/pool/paths.go (ValidPath). */
#define DU_MAX_SEGMENT 255
#define DU_MAX_PATH 1024
#define DU_MAX_FILE ((uint64_t)256 << 20) /* largest file one request stages (GET, PUT, COPY) */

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

/* ---- private staging under ROOT/.okdisk-dav-tmp (0700, owned by us, never a symlink) ---- */
/* Create a new empty staging file; path_out gets its name. Returns an O_RDWR fd or -1. */
int du_stage_file(app *a, char *path_out, size_t cap);
/* A unique staging name that does not exist yet (for engine output files). */
int du_stage_name(app *a, char *path_out, size_t cap);
/* Copy n bytes of in (from offset 0, pread) to out. 0 or -1. */
int du_copy_fd(int in, int out, uint64_t n);

/* ---- the write gate ----
 * Writes are refused unless ALL hold, re-checked on every request:
 *   a->state is exactly a->root + "/state";
 *   a->root is canonical (realpath), a directory owned by us, not group/other writable;
 *   ROOT/.okdisk-insights-pilot is a regular file owned by us with the pilot fixture line
 *   (only pilot/fixture.sh makes it: a disposable scratch fixture);
 *   ROOT/.okdisk-dav-writable is a regular file owned by us, not group/other writable, holding
 *   exactly DU_WRITABLE_LINE (an explicit, per-fixture opt-in).
 * Both markers are opened O_NOFOLLOW. Returns 1 when writes are allowed. */
#define DU_PILOT_LINE "okdisk-insights-pilot-fixture 1\n"
#define DU_WRITABLE_LINE "okdisk-dav-writable-fixture 1\n"
int du_writes_enabled(const app *a);
/* 1 when a->state is a->root + "/state" (reads need it too). */
int du_state_ok(const app *a);

/* ---- SHA-256 ---- */
typedef struct {
    uint32_t h[8];
    uint64_t n;
    unsigned char buf[64];
    size_t used;
} du_sha;
void du_sha_init(du_sha *s);
void du_sha_update(du_sha *s, const void *data, size_t n);
void du_sha_hex(du_sha *s, char out[65]);
/* Hash n bytes of fd from offset 0. 0 or -1. */
int du_sha_fd(int fd, uint64_t n, char out[65]);

#endif
