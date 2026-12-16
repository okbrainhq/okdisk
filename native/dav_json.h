/* dav_json.h - small strict JSON (RFC 8259) reader for engine replies, batch bodies and OKPhotos
 * markers. One value, optional surrounding whitespace, valid UTF-8, depth <= DJ_MAX_DEPTH.
 * Object members keep their order and duplicates (callers that must refuse duplicates check). */
#ifndef NATIVE_DAV_JSON_H
#define NATIVE_DAV_JSON_H

#include <stddef.h>

#define DJ_MAX_DEPTH 64

typedef enum { DJ_NULL, DJ_BOOL, DJ_NUM, DJ_STR, DJ_ARR, DJ_OBJ } dj_type;

typedef struct dj {
    dj_type t;
    int b;           /* DJ_BOOL */
    char *s;         /* DJ_STR: decoded bytes (NUL-terminated); DJ_NUM: the literal text */
    size_t len;      /* length of s */
    int has_nul;     /* DJ_STR contains U+0000 */
    char *key;       /* member name when inside an object (decoded) */
    int key_nul;     /* member name contains U+0000 */
    struct dj *child, *next;
    size_t n;        /* number of children */
} dj;

dj *dj_parse(const char *text, size_t n);       /* NULL when invalid or out of memory */
void dj_free(dj *v);
const dj *dj_get(const dj *obj, const char *key); /* first member named key, or NULL */
const char *dj_str(const dj *v);                 /* string without NUL bytes, else NULL */
int dj_int(const dj *v, long long *out);         /* integer literal (no fraction/exponent): 0, else -1 */
int dj_true(const dj *v);                        /* 1 for the literal true */

#endif
