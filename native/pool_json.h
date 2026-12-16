/* pool_json.h - small JSON reader and writer for the shared-directory (pool) module.
 *
 * The reader builds a tree (pj_val) from one JSON text: strict RFC 8259 syntax, UTF-8 checked,
 * \u escapes (with surrogate pairs) decoded, a depth limit, no trailing data. Numbers keep their
 * text; integers that fit int64 are also available as such.
 *
 * The writer (pj_buf) appends compact JSON. Strings are escaped the way Go's encoding/json does
 * it (<, > and & as <..., U+2028/2029 escaped, invalid UTF-8 as U+FFFD), so files written
 * here look like the ones linux/pool writes. pj_indent turns compact JSON into the layout of Go's
 * json.MarshalIndent(v, "", "  "). */
#ifndef OKDISK_POOL_JSON_H
#define OKDISK_POOL_JSON_H

#include <stddef.h>

typedef enum { PJ_NULL, PJ_BOOL, PJ_NUM, PJ_STR, PJ_ARR, PJ_OBJ } pj_type;

typedef struct pj_val {
    pj_type t;
    int b;                 /* PJ_BOOL */
    int is_int;            /* PJ_NUM: an integer literal that fits int64 */
    long long i;           /* PJ_NUM with is_int */
    char *s;               /* PJ_STR: decoded bytes (NUL-terminated); PJ_NUM: literal text */
    size_t slen;           /* PJ_STR length (may contain NUL bytes) */
    size_t n;              /* PJ_ARR / PJ_OBJ: number of items */
    struct pj_val **items; /* values */
    char **keys;           /* PJ_OBJ keys (NUL-terminated; a key with a NUL byte is refused) */
} pj_val;

#define PJ_MAX_DEPTH 256

/* Parses exactly one JSON value (surrounding whitespace allowed). NULL on error, with a reason in
 * err. */
pj_val *pj_parse(const char *text, size_t len, char *err, size_t errcap);
void pj_free(pj_val *v);
pj_val *pj_clone(const pj_val *v);

/* Object member (the last one when a key repeats, as Go's decoder keeps the last), or NULL. */
pj_val *pj_get(const pj_val *obj, const char *key);
/* String value (NULL if v is not a string or holds a NUL byte). */
const char *pj_str(const pj_val *v);
/* 1 and *out when v is an integer number. */
int pj_int(const pj_val *v, long long *out);
/* 1 when v is true; 0 otherwise. */
int pj_true(const pj_val *v);
int pj_is(const pj_val *v, pj_type t);
/* Convenience: string member of obj, or def. */
const char *pj_gets(const pj_val *obj, const char *key, const char *def);
long long pj_geti(const pj_val *obj, const char *key, long long def);
int pj_getb(const pj_val *obj, const char *key);

/* Strict decoding helpers (Go's json.Decoder with DisallowUnknownFields). */
/* 0 when every key of obj is in allowed (NULL-terminated); -1 with the unknown key in why. */
int pj_only_keys(const pj_val *obj, const char *const *allowed, char *why, size_t cap);
/* An int64 field: an integer literal, or null / absent (0). -1 for any other value. */
int pj_dec_int(const pj_val *v, long long *out);
/* A string field: a string without NUL bytes, or null / absent (""). -1 otherwise. */
int pj_dec_str(const pj_val *v, const char **out);
/* A bool field: true/false, or null / absent (false). -1 otherwise. */
int pj_dec_bool(const pj_val *v, int *out);

/* ---------------- writer ---------------- */

typedef struct pj_buf {
    char *p;
    size_t len, cap;
    int oom; /* an allocation failed: the content is incomplete */
} pj_buf;

void pb_init(pj_buf *b);
void pb_free(pj_buf *b);
/* Takes the content (NUL-terminated, caller frees); NULL after an allocation failure. */
char *pb_take(pj_buf *b, size_t *len);
void pb_raw(pj_buf *b, const char *s, size_t n);
void pb_s(pj_buf *b, const char *s); /* raw C string */
void pb_c(pj_buf *b, char c);
void pb_fmt(pj_buf *b, const char *fmt, ...) __attribute__((format(printf, 2, 3)));
/* JSON string with Go's escaping. */
void pb_strn(pj_buf *b, const char *s, size_t n);
void pb_str(pj_buf *b, const char *s);
void pb_int(pj_buf *b, long long v);
void pb_bool(pj_buf *b, int v);
/* Separator for the next array item or object member: ',' unless the last byte opens a container. */
void pb_sep(pj_buf *b);
/* ,"key": (separator included) */
void pb_key(pj_buf *b, const char *key);
/* Shorthands for members. */
void pb_kstr(pj_buf *b, const char *key, const char *v);
void pb_kint(pj_buf *b, const char *key, long long v);
void pb_kbool(pj_buf *b, const char *key, int v);
void pb_knull(pj_buf *b, const char *key);
/* Compact re-serialisation of a tree; object keys sorted (as Go's json.Marshal of a map). */
void pb_val(pj_buf *b, const pj_val *v);

/* Go json.Indent(prefix "", indent "  ") of a compact, valid JSON text. NULL on failure. */
char *pj_indent(const char *compact, size_t len, size_t *outlen);

/* 1 when s[0..n) is valid UTF-8. */
int pj_utf8_valid(const char *s, size_t n);

#endif
