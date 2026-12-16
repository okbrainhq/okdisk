/* file_json.c - see file_json.h. */
#include "file_json.h"

#include <errno.h>
#include <limits.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* ---------------- UTF-8 ---------------- */

/* Length of the valid UTF-8 sequence at s (at most n bytes), or 0. Rejects overlongs, surrogates
 * and code points above U+10FFFF. */
static size_t utf8_seq(const unsigned char *s, size_t n) {
    unsigned c = s[0];
    if (c < 0x80) return 1;
    size_t len;
    unsigned min, cp;
    if (c >= 0xc2 && c <= 0xdf) { len = 2; min = 0x80; cp = c & 0x1f; }
    else if (c >= 0xe0 && c <= 0xef) { len = 3; min = 0x800; cp = c & 0x0f; }
    else if (c >= 0xf0 && c <= 0xf4) { len = 4; min = 0x10000; cp = c & 0x07; }
    else return 0;
    if (n < len) return 0;
    for (size_t i = 1; i < len; i++) {
        if ((s[i] & 0xc0) != 0x80) return 0;
        cp = (cp << 6) | (s[i] & 0x3f);
    }
    if (cp < min || cp > 0x10ffff || (cp >= 0xd800 && cp <= 0xdfff)) return 0;
    return len;
}

int fj_utf8_valid(const char *s, size_t n) {
    const unsigned char *p = (const unsigned char *)s;
    for (size_t i = 0; i < n;) {
        size_t l = utf8_seq(p + i, n - i);
        if (!l) return 0;
        i += l;
    }
    return 1;
}

/* ---------------- output buffer ---------------- */

static int fb_grow(fj_buf *b, size_t extra) {
    if (b->oom) return -1;
    if (b->len + extra + 1 <= b->cap) return 0;
    size_t cap = b->cap ? b->cap : 256;
    while (cap < b->len + extra + 1) {
        if (cap > SIZE_MAX / 2) { b->oom = 1; return -1; }
        cap *= 2;
    }
    char *p = realloc(b->p, cap);
    if (!p) { b->oom = 1; return -1; }
    b->p = p;
    b->cap = cap;
    return 0;
}

void fb_put(fj_buf *b, const void *d, size_t n) {
    if (fb_grow(b, n)) return;
    memcpy(b->p + b->len, d, n);
    b->len += n;
    b->p[b->len] = 0;
}

void fb_puts(fj_buf *b, const char *s) { fb_put(b, s, strlen(s)); }

void fb_printf(fj_buf *b, const char *fmt, ...) {
    char tmp[512];
    va_list ap;
    va_start(ap, fmt);
    int n = vsnprintf(tmp, sizeof tmp, fmt, ap);
    va_end(ap);
    if (n < 0) { b->oom = 1; return; }
    if ((size_t)n < sizeof tmp) { fb_put(b, tmp, (size_t)n); return; }
    if (fb_grow(b, (size_t)n)) return;
    va_start(ap, fmt);
    vsnprintf(b->p + b->len, (size_t)n + 1, fmt, ap);
    va_end(ap);
    b->len += (size_t)n;
}

void fb_str(fj_buf *b, const char *s, size_t n) {
    static const char hex[] = "0123456789abcdef";
    fb_put(b, "\"", 1);
    for (size_t i = 0; i < n; i++) {
        unsigned char c = (unsigned char)s[i];
        if (c == '"' || c == '\\') {
            char e[2] = {'\\', (char)c};
            fb_put(b, e, 2);
        } else if (c < 0x20 || c == 0x7f || c == '<' || c == '>' || c == '&') {
            char e[6] = {'\\', 'u', '0', '0', hex[c >> 4], hex[c & 15]};
            fb_put(b, e, 6);
        } else {
            fb_put(b, &s[i], 1);
        }
    }
    fb_put(b, "\"", 1);
}

void fb_raw(fj_buf *b, const fj_node *n) { fb_put(b, n->raw, n->rawlen); }

const char *fb_cstr(fj_buf *b) {
    if (b->oom) return NULL;
    if (!b->p) fb_put(b, "", 0);
    return b->oom ? NULL : b->p;
}

void fb_free(fj_buf *b) {
    free(b->p);
    memset(b, 0, sizeof *b);
}

/* ---------------- parser ---------------- */

typedef struct {
    const char *p, *end;
    int depth;
} fj_parser;

static void ws(fj_parser *j) {
    while (j->p < j->end && (*j->p == ' ' || *j->p == '\t' || *j->p == '\n' || *j->p == '\r')) j->p++;
}

static int hexv(char c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

static int read_u4(fj_parser *j, unsigned *out) {
    if (j->end - j->p < 4) return -1;
    unsigned v = 0;
    for (int i = 0; i < 4; i++) {
        int h = hexv(j->p[i]);
        if (h < 0) return -1;
        v = v * 16 + (unsigned)h;
    }
    j->p += 4;
    *out = v;
    return 0;
}

static void put_utf8(fj_buf *b, unsigned cp) {
    unsigned char u[4];
    size_t n;
    if (cp < 0x80) { u[0] = (unsigned char)cp; n = 1; }
    else if (cp < 0x800) { u[0] = (unsigned char)(0xc0 | (cp >> 6)); u[1] = (unsigned char)(0x80 | (cp & 0x3f)); n = 2; }
    else if (cp < 0x10000) {
        u[0] = (unsigned char)(0xe0 | (cp >> 12)); u[1] = (unsigned char)(0x80 | ((cp >> 6) & 0x3f));
        u[2] = (unsigned char)(0x80 | (cp & 0x3f)); n = 3;
    } else {
        u[0] = (unsigned char)(0xf0 | (cp >> 18)); u[1] = (unsigned char)(0x80 | ((cp >> 12) & 0x3f));
        u[2] = (unsigned char)(0x80 | ((cp >> 6) & 0x3f)); u[3] = (unsigned char)(0x80 | (cp & 0x3f)); n = 4;
    }
    fb_put(b, u, n);
}

static char *parse_string(fj_parser *j, size_t *outlen) {
    if (j->p >= j->end || *j->p != '"') return NULL;
    j->p++;
    fj_buf b = {0};
    while (j->p < j->end && *j->p != '"') {
        unsigned char c = (unsigned char)*j->p;
        if (c < 0x20) goto bad;
        if (c == '\\') {
            j->p++;
            if (j->p >= j->end) goto bad;
            char e = *j->p++;
            switch (e) {
            case '"': fb_put(&b, "\"", 1); break;
            case '\\': fb_put(&b, "\\", 1); break;
            case '/': fb_put(&b, "/", 1); break;
            case 'b': fb_put(&b, "\b", 1); break;
            case 'f': fb_put(&b, "\f", 1); break;
            case 'n': fb_put(&b, "\n", 1); break;
            case 'r': fb_put(&b, "\r", 1); break;
            case 't': fb_put(&b, "\t", 1); break;
            case 'u': {
                unsigned v;
                if (read_u4(j, &v)) goto bad;
                if (v >= 0xd800 && v <= 0xdbff) {
                    unsigned lo;
                    if (j->end - j->p < 2 || j->p[0] != '\\' || j->p[1] != 'u') goto bad;
                    j->p += 2;
                    if (read_u4(j, &lo) || lo < 0xdc00 || lo > 0xdfff) goto bad;
                    v = 0x10000 + ((v - 0xd800) << 10) + (lo - 0xdc00);
                } else if (v >= 0xdc00 && v <= 0xdfff) {
                    goto bad;
                }
                if (v == 0) goto bad; /* strings are C strings */
                put_utf8(&b, v);
                break;
            }
            default: goto bad;
            }
        } else {
            size_t l = utf8_seq((const unsigned char *)j->p, (size_t)(j->end - j->p));
            if (!l) goto bad;
            fb_put(&b, j->p, l);
            j->p += l;
        }
    }
    if (j->p >= j->end) goto bad;
    j->p++;
    if (!fb_cstr(&b)) goto bad;
    *outlen = b.len;
    return b.p;
bad:
    fb_free(&b);
    return NULL;
}

static fj_node *node_new(fj_type t, const char *start) {
    fj_node *n = calloc(1, sizeof *n);
    if (n) { n->t = t; n->raw = start; }
    return n;
}

static fj_node *parse_value(fj_parser *j);

static fj_node *parse_container(fj_parser *j, int obj) {
    fj_node *n = node_new(obj ? FJ_OBJ : FJ_ARR, j->p), *last = NULL;
    if (!n) return NULL;
    j->p++;
    if (++j->depth > FJ_MAX_DEPTH) goto bad;
    ws(j);
    if (j->p < j->end && *j->p == (obj ? '}' : ']')) {
        j->p++;
        goto done;
    }
    for (;;) {
        char *key = NULL;
        size_t keylen = 0;
        ws(j);
        if (obj) {
            key = parse_string(j, &keylen);
            if (!key) goto bad;
            ws(j);
            if (j->p >= j->end || *j->p != ':') { free(key); goto bad; }
            j->p++;
        }
        fj_node *v = parse_value(j);
        if (!v) { free(key); goto bad; }
        v->key = key;
        if (last) last->next = v; else n->kids = v;
        last = v;
        if (++n->n > FJ_MAX_ITEMS) goto bad;
        ws(j);
        if (j->p >= j->end) goto bad;
        if (*j->p == ',') { j->p++; continue; }
        if (*j->p == (obj ? '}' : ']')) { j->p++; break; }
        goto bad;
    }
done:
    j->depth--;
    n->rawlen = (size_t)(j->p - n->raw);
    return n;
bad:
    fj_free(n);
    return NULL;
}

static int lit(fj_parser *j, const char *w) {
    size_t l = strlen(w);
    if ((size_t)(j->end - j->p) < l || memcmp(j->p, w, l)) return 0;
    j->p += l;
    return 1;
}

static fj_node *parse_value(fj_parser *j) {
    ws(j);
    if (j->p >= j->end) return NULL;
    const char *start = j->p;
    char c = *j->p;
    fj_node *n = NULL;
    if (c == '{' || c == '[') return parse_container(j, c == '{');
    if (c == '"') {
        size_t sl = 0;
        char *s = parse_string(j, &sl);
        if (!s) return NULL;
        n = node_new(FJ_STR, start);
        if (!n) { free(s); return NULL; }
        n->str = s;
        n->slen = sl;
    } else if (lit(j, "true")) {
        if ((n = node_new(FJ_BOOL, start))) n->b = 1;
    } else if (lit(j, "false")) {
        n = node_new(FJ_BOOL, start);
    } else if (lit(j, "null")) {
        n = node_new(FJ_NULL, start);
    } else if (c == '-' || (c >= '0' && c <= '9')) {
        if (*j->p == '-') j->p++;
        if (j->p >= j->end || *j->p < '0' || *j->p > '9') return NULL;
        if (*j->p == '0') j->p++;
        else while (j->p < j->end && *j->p >= '0' && *j->p <= '9') j->p++;
        if (j->p < j->end && *j->p == '.') {
            j->p++;
            if (j->p >= j->end || *j->p < '0' || *j->p > '9') return NULL;
            while (j->p < j->end && *j->p >= '0' && *j->p <= '9') j->p++;
        }
        if (j->p < j->end && (*j->p == 'e' || *j->p == 'E')) {
            j->p++;
            if (j->p < j->end && (*j->p == '+' || *j->p == '-')) j->p++;
            if (j->p >= j->end || *j->p < '0' || *j->p > '9') return NULL;
            while (j->p < j->end && *j->p >= '0' && *j->p <= '9') j->p++;
        }
        n = node_new(FJ_NUM, start);
    } else {
        return NULL;
    }
    if (n) n->rawlen = (size_t)(j->p - start);
    return n;
}

fj_node *fj_parse(const char *text, size_t len) {
    fj_parser j = {text, text + len, 0};
    fj_node *n = parse_value(&j);
    if (n) {
        ws(&j);
        if (j.p != j.end) { fj_free(n); n = NULL; }
    }
    return n;
}

void fj_free(fj_node *n) {
    while (n) {
        fj_node *next = n->next;
        fj_free(n->kids);
        free(n->str);
        free(n->key);
        free(n);
        n = next;
    }
}

const fj_node *fj_get(const fj_node *obj, const char *key) {
    if (!obj || obj->t != FJ_OBJ) return NULL;
    const fj_node *found = NULL;
    for (const fj_node *k = obj->kids; k; k = k->next)
        if (k->key && !strcmp(k->key, key)) found = k;
    return found;
}

const char *fj_str(const fj_node *obj, const char *key) {
    const fj_node *n = fj_get(obj, key);
    return n && n->t == FJ_STR ? n->str : NULL;
}

int fj_bool_true(const fj_node *obj, const char *key) {
    const fj_node *n = fj_get(obj, key);
    return n && n->t == FJ_BOOL && n->b;
}

int fj_int(const fj_node *n, long long *out) {
    if (!n || n->t != FJ_NUM || n->rawlen == 0 || n->rawlen > 20) return -1;
    char tmp[24];
    memcpy(tmp, n->raw, n->rawlen);
    tmp[n->rawlen] = 0;
    for (size_t i = (tmp[0] == '-'); tmp[i]; i++)
        if (tmp[i] < '0' || tmp[i] > '9') return -1;
    errno = 0;
    char *end = NULL;
    long long v = strtoll(tmp, &end, 10);
    if (errno || !end || *end) return -1;
    *out = v;
    return 0;
}
