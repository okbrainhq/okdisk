/* file_json.h - small bounded JSON reader and writer for native/files.c.
 *
 * The reader builds a DOM of the whole text and keeps, for every value, the exact byte span it
 * came from, so picked fields of a core reply can be re-emitted verbatim. It accepts RFC 8259 JSON
 * (surrogate pairs included), rejects invalid UTF-8, \u0000 (strings are C strings), nesting
 * deeper than FJ_MAX_DEPTH and more than FJ_MAX_ITEMS members per container. */
#ifndef OKDISK_FILE_JSON_H
#define OKDISK_FILE_JSON_H

#include <stddef.h>

#define FJ_MAX_DEPTH 64
#define FJ_MAX_ITEMS 1000000

typedef enum { FJ_NULL, FJ_BOOL, FJ_NUM, FJ_STR, FJ_ARR, FJ_OBJ } fj_type;

typedef struct fj_node {
    fj_type t;
    const char *raw;  /* span of the value in the parsed text */
    size_t rawlen;
    char *str;        /* FJ_STR: decoded, NUL-terminated (no embedded NUL) */
    size_t slen;
    int b;            /* FJ_BOOL */
    char *key;        /* member key inside an object */
    struct fj_node *kids, *next;
    size_t n;         /* number of children */
} fj_node;

fj_node *fj_parse(const char *text, size_t len); /* NULL: malformed or out of memory */
void fj_free(fj_node *n);
/* Member lookup. A key given twice resolves to the last one (what Go's decoder does). */
const fj_node *fj_get(const fj_node *obj, const char *key);
const char *fj_str(const fj_node *obj, const char *key); /* NULL if absent or not a string */
int fj_bool_true(const fj_node *obj, const char *key);   /* 1 only for literal true */
/* Integer literal (no fraction or exponent) that fits int64: 0, else -1. */
int fj_int(const fj_node *n, long long *out);

int fj_utf8_valid(const char *s, size_t n);

/* Growable output buffer; after an allocation failure every call is a no-op and oom is set. */
typedef struct {
    char *p;
    size_t len, cap;
    int oom;
} fj_buf;

void fb_put(fj_buf *b, const void *d, size_t n);
void fb_puts(fj_buf *b, const char *s);
void fb_printf(fj_buf *b, const char *fmt, ...) __attribute__((format(printf, 2, 3)));
void fb_str(fj_buf *b, const char *s, size_t n); /* quoted JSON string; s must be valid UTF-8 */
void fb_raw(fj_buf *b, const fj_node *n);        /* the value's original bytes */
const char *fb_cstr(fj_buf *b);                  /* NUL-terminated view, NULL after oom */
void fb_free(fj_buf *b);

#endif
