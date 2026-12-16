/* pool_json.c - see pool_json.h. */
#include "pool_json.h"

#include <errno.h>
#include <limits.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* ---------------- UTF-8 ---------------- */

/* Length of the valid UTF-8 sequence at s (n bytes left), 0 if invalid. *cp gets the code point. */
static size_t utf8_seq(const unsigned char *s, size_t n, unsigned *cp)
{
    unsigned c = s[0];
    if (c < 0x80) {
        *cp = c;
        return 1;
    }
    size_t len;
    unsigned min;
    if (c >= 0xc2 && c <= 0xdf) len = 2, min = 0x80, c &= 0x1f;
    else if (c >= 0xe0 && c <= 0xef) len = 3, min = 0x800, c &= 0x0f;
    else if (c >= 0xf0 && c <= 0xf4) len = 4, min = 0x10000, c &= 0x07;
    else return 0;
    if (n < len) return 0;
    for (size_t i = 1; i < len; i++) {
        if ((s[i] & 0xc0) != 0x80) return 0;
        c = (c << 6) | (s[i] & 0x3f);
    }
    if (c < min || c > 0x10ffff || (c >= 0xd800 && c <= 0xdfff)) return 0;
    *cp = c;
    return len;
}

int pj_utf8_valid(const char *s, size_t n)
{
    const unsigned char *u = (const unsigned char *)s;
    unsigned cp;
    for (size_t i = 0; i < n;) {
        size_t k = utf8_seq(u + i, n - i, &cp);
        if (!k) return 0;
        i += k;
    }
    return 1;
}

/* ---------------- reader ---------------- */

typedef struct {
    const char *p, *end;
    char *err;
    size_t errcap;
    int failed;
} pj_parser;

static void perr_set(pj_parser *ps, const char *what)
{
    if (ps->failed) return;
    ps->failed = 1;
    if (ps->err && ps->errcap) snprintf(ps->err, ps->errcap, "%s", what);
}

static void skip_ws(pj_parser *ps)
{
    while (ps->p < ps->end && (*ps->p == ' ' || *ps->p == '\t' || *ps->p == '\n' || *ps->p == '\r')) ps->p++;
}

static pj_val *new_val(pj_type t)
{
    pj_val *v = calloc(1, sizeof *v);
    if (v) v->t = t;
    return v;
}

void pj_free(pj_val *v)
{
    if (!v) return;
    for (size_t i = 0; i < v->n; i++) {
        pj_free(v->items[i]);
        if (v->keys) free(v->keys[i]);
    }
    free(v->items);
    free(v->keys);
    free(v->s);
    free(v);
}

static int hex4(const char *p, unsigned *out)
{
    unsigned v = 0;
    for (int i = 0; i < 4; i++) {
        char c = p[i];
        v <<= 4;
        if (c >= '0' && c <= '9') v |= (unsigned)(c - '0');
        else if (c >= 'a' && c <= 'f') v |= (unsigned)(c - 'a' + 10);
        else if (c >= 'A' && c <= 'F') v |= (unsigned)(c - 'A' + 10);
        else return -1;
    }
    *out = v;
    return 0;
}

static size_t put_utf8(char *o, unsigned cp)
{
    if (cp < 0x80) {
        o[0] = (char)cp;
        return 1;
    }
    if (cp < 0x800) {
        o[0] = (char)(0xc0 | (cp >> 6));
        o[1] = (char)(0x80 | (cp & 0x3f));
        return 2;
    }
    if (cp < 0x10000) {
        o[0] = (char)(0xe0 | (cp >> 12));
        o[1] = (char)(0x80 | ((cp >> 6) & 0x3f));
        o[2] = (char)(0x80 | (cp & 0x3f));
        return 3;
    }
    o[0] = (char)(0xf0 | (cp >> 18));
    o[1] = (char)(0x80 | ((cp >> 12) & 0x3f));
    o[2] = (char)(0x80 | ((cp >> 6) & 0x3f));
    o[3] = (char)(0x80 | (cp & 0x3f));
    return 4;
}

/* Parses a string at ps->p (which is '"'). Output is at most as long as the input. */
static char *parse_string(pj_parser *ps, size_t *outlen)
{
    const char *s = ++ps->p;
    const char *q = s;
    while (q < ps->end && *q != '"') {
        if (*q == '\\') q++;
        q++;
    }
    if (q >= ps->end) {
        perr_set(ps, "unterminated string");
        return NULL;
    }
    char *out = malloc((size_t)(q - s) + 1);
    if (!out) {
        perr_set(ps, "out of memory");
        return NULL;
    }
    size_t o = 0;
    const char *p = s;
    while (p < q) {
        unsigned char c = (unsigned char)*p;
        if (c < 0x20) {
            perr_set(ps, "control character in string");
            goto fail;
        }
        if (c != '\\') {
            unsigned cp;
            size_t k = utf8_seq((const unsigned char *)p, (size_t)(q - p), &cp);
            if (!k) {
                perr_set(ps, "invalid UTF-8 in string");
                goto fail;
            }
            memcpy(out + o, p, k);
            o += k;
            p += k;
            continue;
        }
        p++;
        switch (*p) {
        case '"': out[o++] = '"'; p++; break;
        case '\\': out[o++] = '\\'; p++; break;
        case '/': out[o++] = '/'; p++; break;
        case 'b': out[o++] = '\b'; p++; break;
        case 'f': out[o++] = '\f'; p++; break;
        case 'n': out[o++] = '\n'; p++; break;
        case 'r': out[o++] = '\r'; p++; break;
        case 't': out[o++] = '\t'; p++; break;
        case 'u': {
            unsigned cp, lo;
            if (q - p < 5 || hex4(p + 1, &cp) != 0) {
                perr_set(ps, "bad \\u escape");
                goto fail;
            }
            p += 5;
            if (cp >= 0xd800 && cp <= 0xdbff) {
                if (q - p >= 6 && p[0] == '\\' && p[1] == 'u' && hex4(p + 2, &lo) == 0 && lo >= 0xdc00 && lo <= 0xdfff) {
                    cp = 0x10000 + ((cp - 0xd800) << 10) + (lo - 0xdc00);
                    p += 6;
                } else {
                    cp = 0xfffd; /* lone surrogate: Go decodes it as U+FFFD */
                }
            } else if (cp >= 0xdc00 && cp <= 0xdfff) {
                cp = 0xfffd;
            }
            o += put_utf8(out + o, cp);
            break;
        }
        default:
            perr_set(ps, "bad escape in string");
            goto fail;
        }
    }
    out[o] = '\0';
    ps->p = q + 1;
    *outlen = o;
    return out;
fail:
    free(out);
    return NULL;
}

static pj_val *parse_value(pj_parser *ps, int depth);

static int push_item(pj_val *c, pj_val *item, char *key, size_t *cap)
{
    if (c->n == *cap) {
        size_t nc = *cap ? *cap * 2 : 8;
        pj_val **ni = realloc(c->items, nc * sizeof *ni);
        if (!ni) return -1;
        c->items = ni;
        if (c->t == PJ_OBJ) {
            char **nk = realloc(c->keys, nc * sizeof *nk);
            if (!nk) return -1;
            c->keys = nk;
        }
        *cap = nc;
    }
    c->items[c->n] = item;
    if (c->t == PJ_OBJ) c->keys[c->n] = key;
    c->n++;
    return 0;
}

static pj_val *parse_container(pj_parser *ps, int depth, int obj)
{
    pj_val *c = new_val(obj ? PJ_OBJ : PJ_ARR);
    size_t cap = 0;
    if (!c) {
        perr_set(ps, "out of memory");
        return NULL;
    }
    ps->p++;
    skip_ws(ps);
    if (ps->p < ps->end && *ps->p == (obj ? '}' : ']')) {
        ps->p++;
        return c;
    }
    for (;;) {
        char *key = NULL;
        skip_ws(ps);
        if (obj) {
            size_t kl;
            if (ps->p >= ps->end || *ps->p != '"') {
                perr_set(ps, "expected a key");
                goto fail;
            }
            if (!(key = parse_string(ps, &kl))) goto fail;
            if (strlen(key) != kl) {
                free(key);
                perr_set(ps, "NUL byte in a key");
                goto fail;
            }
            skip_ws(ps);
            if (ps->p >= ps->end || *ps->p != ':') {
                free(key);
                perr_set(ps, "expected ':'");
                goto fail;
            }
            ps->p++;
        }
        pj_val *item = parse_value(ps, depth + 1);
        if (!item) {
            free(key);
            goto fail;
        }
        if (push_item(c, item, key, &cap) != 0) {
            pj_free(item);
            free(key);
            perr_set(ps, "out of memory");
            goto fail;
        }
        skip_ws(ps);
        if (ps->p < ps->end && *ps->p == ',') {
            ps->p++;
            continue;
        }
        if (ps->p < ps->end && *ps->p == (obj ? '}' : ']')) {
            ps->p++;
            return c;
        }
        perr_set(ps, obj ? "expected ',' or '}'" : "expected ',' or ']'");
        goto fail;
    }
fail:
    pj_free(c);
    return NULL;
}

static pj_val *parse_number(pj_parser *ps)
{
    const char *s = ps->p, *p = s;
    if (p < ps->end && *p == '-') p++;
    if (p >= ps->end) goto bad;
    if (*p == '0') p++;
    else if (*p >= '1' && *p <= '9') while (p < ps->end && *p >= '0' && *p <= '9') p++;
    else goto bad;
    int integer = 1;
    if (p < ps->end && *p == '.') {
        integer = 0;
        p++;
        if (p >= ps->end || *p < '0' || *p > '9') goto bad;
        while (p < ps->end && *p >= '0' && *p <= '9') p++;
    }
    if (p < ps->end && (*p == 'e' || *p == 'E')) {
        integer = 0;
        p++;
        if (p < ps->end && (*p == '+' || *p == '-')) p++;
        if (p >= ps->end || *p < '0' || *p > '9') goto bad;
        while (p < ps->end && *p >= '0' && *p <= '9') p++;
    }
    pj_val *v = new_val(PJ_NUM);
    if (!v || !(v->s = strndup(s, (size_t)(p - s)))) {
        free(v);
        perr_set(ps, "out of memory");
        return NULL;
    }
    if (integer) {
        errno = 0;
        char *end;
        long long n = strtoll(v->s, &end, 10);
        if (errno == 0 && *end == '\0') {
            v->is_int = 1;
            v->i = n;
        }
    }
    ps->p = p;
    return v;
bad:
    perr_set(ps, "bad number");
    return NULL;
}

static int literal(pj_parser *ps, const char *word)
{
    size_t n = strlen(word);
    if ((size_t)(ps->end - ps->p) < n || memcmp(ps->p, word, n) != 0) return 0;
    ps->p += n;
    return 1;
}

static pj_val *parse_value(pj_parser *ps, int depth)
{
    if (depth > PJ_MAX_DEPTH) {
        perr_set(ps, "nested too deeply");
        return NULL;
    }
    skip_ws(ps);
    if (ps->p >= ps->end) {
        perr_set(ps, "unexpected end of input");
        return NULL;
    }
    char c = *ps->p;
    if (c == '{' || c == '[') return parse_container(ps, depth, c == '{');
    if (c == '"') {
        pj_val *v = new_val(PJ_STR);
        if (!v) {
            perr_set(ps, "out of memory");
            return NULL;
        }
        if (!(v->s = parse_string(ps, &v->slen))) {
            free(v);
            return NULL;
        }
        return v;
    }
    if (c == '-' || (c >= '0' && c <= '9')) return parse_number(ps);
    pj_val *v = NULL;
    if (literal(ps, "true")) {
        if ((v = new_val(PJ_BOOL))) v->b = 1;
    } else if (literal(ps, "false")) {
        v = new_val(PJ_BOOL);
    } else if (literal(ps, "null")) {
        v = new_val(PJ_NULL);
    } else {
        perr_set(ps, "unexpected character");
        return NULL;
    }
    if (!v) perr_set(ps, "out of memory");
    return v;
}

pj_val *pj_parse(const char *text, size_t len, char *err, size_t errcap)
{
    pj_parser ps = { .p = text, .end = text + len, .err = err, .errcap = errcap };
    if (err && errcap) err[0] = '\0';
    pj_val *v = parse_value(&ps, 0);
    if (!v) {
        perr_set(&ps, "invalid JSON");
        return NULL;
    }
    skip_ws(&ps);
    if (ps.p != ps.end) {
        perr_set(&ps, "unexpected data after the JSON value");
        pj_free(v);
        return NULL;
    }
    return v;
}

pj_val *pj_clone(const pj_val *v)
{
    if (!v) return NULL;
    pj_val *c = new_val(v->t);
    if (!c) return NULL;
    c->b = v->b;
    c->is_int = v->is_int;
    c->i = v->i;
    c->slen = v->slen;
    if (v->s) {
        size_t n = v->t == PJ_STR ? v->slen : strlen(v->s);
        if (!(c->s = malloc(n + 1))) goto fail;
        memcpy(c->s, v->s, n + 1);
    }
    if (v->n) {
        if (!(c->items = calloc(v->n, sizeof *c->items))) goto fail;
        if (v->keys && !(c->keys = calloc(v->n, sizeof *c->keys))) goto fail;
        for (size_t i = 0; i < v->n; i++) {
            c->n = i + 1;
            if (!(c->items[i] = pj_clone(v->items[i]))) goto fail;
            if (v->keys && !(c->keys[i] = strdup(v->keys[i]))) goto fail;
        }
    }
    return c;
fail:
    pj_free(c);
    return NULL;
}

pj_val *pj_get(const pj_val *obj, const char *key)
{
    if (!obj || obj->t != PJ_OBJ) return NULL;
    for (size_t i = obj->n; i-- > 0;)
        if (!strcmp(obj->keys[i], key)) return obj->items[i];
    return NULL;
}

const char *pj_str(const pj_val *v)
{
    if (!v || v->t != PJ_STR || strlen(v->s) != v->slen) return NULL;
    return v->s;
}

int pj_int(const pj_val *v, long long *out)
{
    if (!v || v->t != PJ_NUM || !v->is_int) return 0;
    *out = v->i;
    return 1;
}

int pj_true(const pj_val *v) { return v && v->t == PJ_BOOL && v->b; }
int pj_is(const pj_val *v, pj_type t) { return v && v->t == t; }

const char *pj_gets(const pj_val *obj, const char *key, const char *def)
{
    const char *s = pj_str(pj_get(obj, key));
    return s ? s : def;
}

long long pj_geti(const pj_val *obj, const char *key, long long def)
{
    long long n;
    return pj_int(pj_get(obj, key), &n) ? n : def;
}

int pj_getb(const pj_val *obj, const char *key) { return pj_true(pj_get(obj, key)); }

int pj_only_keys(const pj_val *obj, const char *const *allowed, char *why, size_t cap)
{
    if (!obj || obj->t != PJ_OBJ) {
        snprintf(why, cap, "not a JSON object");
        return -1;
    }
    for (size_t i = 0; i < obj->n; i++) {
        int ok = 0;
        for (int k = 0; allowed[k]; k++)
            if (!strcmp(obj->keys[i], allowed[k])) ok = 1;
        if (!ok) {
            snprintf(why, cap, "unknown field \"%.64s\"", obj->keys[i]);
            return -1;
        }
    }
    return 0;
}

int pj_dec_int(const pj_val *v, long long *out)
{
    *out = 0;
    if (!v || v->t == PJ_NULL) return 0;
    return pj_int(v, out) ? 0 : -1;
}

int pj_dec_str(const pj_val *v, const char **out)
{
    *out = "";
    if (!v || v->t == PJ_NULL) return 0;
    const char *s = pj_str(v);
    if (!s) return -1;
    *out = s;
    return 0;
}

int pj_dec_bool(const pj_val *v, int *out)
{
    *out = 0;
    if (!v || v->t == PJ_NULL) return 0;
    if (v->t != PJ_BOOL) return -1;
    *out = v->b;
    return 0;
}

/* ---------------- writer ---------------- */

void pb_init(pj_buf *b) { memset(b, 0, sizeof *b); }

void pb_free(pj_buf *b)
{
    free(b->p);
    memset(b, 0, sizeof *b);
}

static int grow(pj_buf *b, size_t extra)
{
    if (b->oom) return -1;
    if (b->len + extra + 1 <= b->cap) return 0;
    size_t nc = b->cap ? b->cap : 256;
    while (nc < b->len + extra + 1) {
        if (nc > SIZE_MAX / 2) {
            b->oom = 1;
            return -1;
        }
        nc *= 2;
    }
    char *np = realloc(b->p, nc);
    if (!np) {
        b->oom = 1;
        return -1;
    }
    b->p = np;
    b->cap = nc;
    return 0;
}

char *pb_take(pj_buf *b, size_t *len)
{
    if (b->oom || grow(b, 0) != 0) {
        pb_free(b);
        return NULL;
    }
    b->p[b->len] = '\0';
    char *p = b->p;
    if (len) *len = b->len;
    memset(b, 0, sizeof *b);
    return p;
}

void pb_raw(pj_buf *b, const char *s, size_t n)
{
    if (grow(b, n) != 0) return;
    memcpy(b->p + b->len, s, n);
    b->len += n;
    b->p[b->len] = '\0';
}

void pb_s(pj_buf *b, const char *s) { pb_raw(b, s, strlen(s)); }
void pb_c(pj_buf *b, char c) { pb_raw(b, &c, 1); }

void pb_fmt(pj_buf *b, const char *fmt, ...)
{
    char tmp[512];
    va_list ap;
    va_start(ap, fmt);
    int n = vsnprintf(tmp, sizeof tmp, fmt, ap);
    va_end(ap);
    if (n < 0) {
        b->oom = 1;
        return;
    }
    if ((size_t)n < sizeof tmp) {
        pb_raw(b, tmp, (size_t)n);
        return;
    }
    if (grow(b, (size_t)n) != 0) return;
    va_start(ap, fmt);
    vsnprintf(b->p + b->len, (size_t)n + 1, fmt, ap);
    va_end(ap);
    b->len += (size_t)n;
}

void pb_strn(pj_buf *b, const char *s, size_t n)
{
    static const char hex[] = "0123456789abcdef";
    const unsigned char *u = (const unsigned char *)s;
    pb_c(b, '"');
    size_t i = 0, start = 0;
    while (i < n) {
        unsigned c = u[i];
        const char *esc = NULL;
        char ubuf[7];
        size_t adv = 1;
        if (c < 0x80) {
            if (c >= 0x20 && c != '"' && c != '\\' && c != '<' && c != '>' && c != '&') {
                i++;
                continue;
            }
            switch (c) {
            case '"': esc = "\\\""; break;
            case '\\': esc = "\\\\"; break;
            case '\b': esc = "\\b"; break;
            case '\f': esc = "\\f"; break;
            case '\n': esc = "\\n"; break;
            case '\r': esc = "\\r"; break;
            case '\t': esc = "\\t"; break;
            default:
                ubuf[0] = '\\', ubuf[1] = 'u', ubuf[2] = '0', ubuf[3] = '0';
                ubuf[4] = hex[c >> 4], ubuf[5] = hex[c & 15], ubuf[6] = '\0';
                esc = ubuf;
            }
        } else {
            unsigned cp;
            size_t k = utf8_seq(u + i, n - i, &cp);
            if (!k) {
                esc = "\\ufffd";
            } else if (cp == 0x2028 || cp == 0x2029) {
                esc = cp == 0x2028 ? "\\u2028" : "\\u2029";
                adv = k;
            } else {
                i += k;
                continue;
            }
        }
        pb_raw(b, s + start, i - start);
        pb_s(b, esc);
        i += adv;
        start = i;
    }
    pb_raw(b, s + start, n - start);
    pb_c(b, '"');
}

void pb_str(pj_buf *b, const char *s) { pb_strn(b, s ? s : "", s ? strlen(s) : 0); }
void pb_int(pj_buf *b, long long v) { pb_fmt(b, "%lld", v); }
void pb_bool(pj_buf *b, int v) { pb_s(b, v ? "true" : "false"); }

void pb_sep(pj_buf *b)
{
    if (b->len && b->p[b->len - 1] != '{' && b->p[b->len - 1] != '[' && b->p[b->len - 1] != ':') pb_c(b, ',');
}

void pb_key(pj_buf *b, const char *key)
{
    pb_sep(b);
    pb_str(b, key);
    pb_c(b, ':');
}

void pb_kstr(pj_buf *b, const char *key, const char *v)
{
    pb_key(b, key);
    pb_str(b, v);
}

void pb_kint(pj_buf *b, const char *key, long long v)
{
    pb_key(b, key);
    pb_int(b, v);
}

void pb_kbool(pj_buf *b, const char *key, int v)
{
    pb_key(b, key);
    pb_bool(b, v);
}

void pb_knull(pj_buf *b, const char *key)
{
    pb_key(b, key);
    pb_s(b, "null");
}

typedef struct {
    const pj_val *obj;
    size_t idx;
} key_ref;

static int cmp_key_ref(const void *x, const void *y)
{
    const key_ref *a = x, *b = y;
    int c = strcmp(a->obj->keys[a->idx], b->obj->keys[b->idx]);
    if (c) return c;
    return a->idx < b->idx ? -1 : a->idx > b->idx;
}

void pb_val(pj_buf *b, const pj_val *v)
{
    if (!v) {
        pb_s(b, "null");
        return;
    }
    switch (v->t) {
    case PJ_NULL: pb_s(b, "null"); break;
    case PJ_BOOL: pb_bool(b, v->b); break;
    case PJ_NUM: pb_s(b, v->s); break;
    case PJ_STR: pb_strn(b, v->s, v->slen); break;
    case PJ_ARR:
        pb_c(b, '[');
        for (size_t i = 0; i < v->n; i++) {
            if (i) pb_c(b, ',');
            pb_val(b, v->items[i]);
        }
        pb_c(b, ']');
        break;
    case PJ_OBJ: {
        key_ref *refs = v->n ? malloc(v->n * sizeof *refs) : NULL;
        if (v->n && !refs) {
            b->oom = 1;
            return;
        }
        for (size_t i = 0; i < v->n; i++) refs[i] = (key_ref){ v, i };
        if (v->n) qsort(refs, v->n, sizeof *refs, cmp_key_ref);
        pb_c(b, '{');
        size_t out = 0;
        for (size_t i = 0; i < v->n; i++) {
            /* a repeated key: Go keeps the last value */
            if (i + 1 < v->n && !strcmp(v->keys[refs[i].idx], v->keys[refs[i + 1].idx])) continue;
            if (out++) pb_c(b, ',');
            pb_str(b, v->keys[refs[i].idx]);
            pb_c(b, ':');
            pb_val(b, v->items[refs[i].idx]);
        }
        pb_c(b, '}');
        free(refs);
        break;
    }
    }
}

char *pj_indent(const char *s, size_t n, size_t *outlen)
{
    pj_buf b;
    int depth = 0, in_str = 0;
    pb_init(&b);
    for (size_t i = 0; i < n; i++) {
        char c = s[i];
        if (in_str) {
            pb_c(&b, c);
            if (c == '\\' && i + 1 < n) pb_c(&b, s[++i]);
            else if (c == '"') in_str = 0;
            continue;
        }
        switch (c) {
        case '"':
            in_str = 1;
            pb_c(&b, c);
            break;
        case '{':
        case '[':
            pb_c(&b, c);
            if (i + 1 < n && (s[i + 1] == '}' || s[i + 1] == ']')) {
                pb_c(&b, s[++i]); /* empty container stays on one line */
                break;
            }
            depth++;
            pb_c(&b, '\n');
            for (int k = 0; k < depth; k++) pb_s(&b, "  ");
            break;
        case '}':
        case ']':
            depth--;
            pb_c(&b, '\n');
            for (int k = 0; k < depth; k++) pb_s(&b, "  ");
            pb_c(&b, c);
            break;
        case ',':
            pb_c(&b, c);
            pb_c(&b, '\n');
            for (int k = 0; k < depth; k++) pb_s(&b, "  ");
            break;
        case ':':
            pb_s(&b, ": ");
            break;
        default:
            pb_c(&b, c);
        }
    }
    return pb_take(&b, outlen);
}
