/* jsonv.c - see jsonv.h. */
#include "jsonv.h"

#include <string.h>

typedef struct {
    const unsigned char *p, *end;
} cur;

/* Length of the valid UTF-8 sequence at p (1..4), or 0. Rejects overlongs, surrogates and
 * code points above U+10FFFF. */
static size_t utf8_seq(const unsigned char *p, const unsigned char *end)
{
    size_t n = (size_t)(end - p);
    unsigned c = p[0];
    if (c < 0x80) return 1;
    if (c >= 0xC2 && c <= 0xDF) return n >= 2 && (p[1] & 0xC0) == 0x80 ? 2 : 0;
    if (c >= 0xE0 && c <= 0xEF) {
        unsigned lo = c == 0xE0 ? 0xA0 : 0x80, hi = c == 0xED ? 0x9F : 0xBF;
        return n >= 3 && p[1] >= lo && p[1] <= hi && (p[2] & 0xC0) == 0x80 ? 3 : 0;
    }
    if (c >= 0xF0 && c <= 0xF4) {
        unsigned lo = c == 0xF0 ? 0x90 : 0x80, hi = c == 0xF4 ? 0x8F : 0xBF;
        return n >= 4 && p[1] >= lo && p[1] <= hi && (p[2] & 0xC0) == 0x80 && (p[3] & 0xC0) == 0x80 ? 4 : 0;
    }
    return 0;
}

void utf8_sanitize(char *s, size_t len)
{
    unsigned char *p = (unsigned char *)s, *end = p + len;
    while (p < end) {
        size_t n = utf8_seq(p, end);
        if (n == 0) {
            *p++ = '?';
        } else {
            p += n;
        }
    }
}

static void skip_ws(cur *c)
{
    while (c->p < c->end && (*c->p == ' ' || *c->p == '\t' || *c->p == '\n' || *c->p == '\r')) c->p++;
}

static int is_hex(unsigned char ch)
{
    return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F');
}

static unsigned hex_val(unsigned char ch)
{
    return ch <= '9' ? ch - '0' : (ch | 0x20) - 'a' + 10;
}

/* Scan a string token at c->p (which is '"'). When key is non-NULL, *matches is set to whether the
 * decoded value equals that ASCII key. *empty is set when the string has no content. */
static int scan_string(cur *c, const char *key, int *matches, int *empty)
{
    size_t klen = key ? strlen(key) : 0, pos = 0;
    int same = key != NULL;
    c->p++;
    const unsigned char *start = c->p;
    while (c->p < c->end) {
        unsigned ch = *c->p, decoded;
        if (ch == '"') {
            if (empty) *empty = c->p == start;
            if (matches) *matches = same && pos == klen;
            c->p++;
            return 0;
        }
        if (ch < 0x20) return -1;
        if (ch == '\\') {
            if (c->end - c->p < 2) return -1;
            switch (c->p[1]) {
            case '"': case '\\': case '/': decoded = c->p[1]; c->p += 2; break;
            case 'b': case 'f': case 'n': case 'r': case 't': decoded = 0x100; c->p += 2; break;
            case 'u':
                if (c->end - c->p < 6 || !is_hex(c->p[2]) || !is_hex(c->p[3]) || !is_hex(c->p[4]) ||
                    !is_hex(c->p[5]))
                    return -1;
                decoded = hex_val(c->p[2]) << 12 | hex_val(c->p[3]) << 8 | hex_val(c->p[4]) << 4 | hex_val(c->p[5]);
                c->p += 6;
                break;
            default: return -1;
            }
            if (same && (pos >= klen || decoded != (unsigned char)key[pos])) same = 0;
            pos++;
            continue;
        }
        size_t n = utf8_seq(c->p, c->end);
        if (n == 0) return -1;
        if (same && (n != 1 || pos >= klen || ch != (unsigned char)key[pos])) same = 0;
        pos++;
        c->p += n;
    }
    return -1;
}

static int scan_number(cur *c)
{
    if (c->p < c->end && *c->p == '-') c->p++;
    if (c->p >= c->end) return -1;
    if (*c->p == '0') {
        c->p++;
    } else if (*c->p >= '1' && *c->p <= '9') {
        while (c->p < c->end && *c->p >= '0' && *c->p <= '9') c->p++;
    } else {
        return -1;
    }
    if (c->p < c->end && *c->p == '.') {
        c->p++;
        if (c->p >= c->end || *c->p < '0' || *c->p > '9') return -1;
        while (c->p < c->end && *c->p >= '0' && *c->p <= '9') c->p++;
    }
    if (c->p < c->end && (*c->p == 'e' || *c->p == 'E')) {
        c->p++;
        if (c->p < c->end && (*c->p == '+' || *c->p == '-')) c->p++;
        if (c->p >= c->end || *c->p < '0' || *c->p > '9') return -1;
        while (c->p < c->end && *c->p >= '0' && *c->p <= '9') c->p++;
    }
    return 0;
}

static int scan_literal(cur *c, const char *lit)
{
    size_t n = strlen(lit);
    if ((size_t)(c->end - c->p) < n || memcmp(c->p, lit, n) != 0) return -1;
    c->p += n;
    return 0;
}

/* has_error is non-NULL only for the top-level object. */
static int scan_value(cur *c, int depth, int *has_error);

static int scan_container(cur *c, int depth, int *has_error)
{
    int object = *c->p == '{';
    unsigned char close = object ? '}' : ']';
    if (depth >= JSONV_MAX_DEPTH) return -1;
    c->p++;
    skip_ws(c);
    if (c->p < c->end && *c->p == close) {
        c->p++;
        return 0;
    }
    for (;;) {
        int is_error_key = 0;
        if (object) {
            if (c->p >= c->end || *c->p != '"') return -1;
            if (scan_string(c, has_error ? "error" : NULL, &is_error_key, NULL) != 0) return -1;
            skip_ws(c);
            if (c->p >= c->end || *c->p != ':') return -1;
            c->p++;
            skip_ws(c);
        }
        if (is_error_key) {
            /* A later "error" member replaces an earlier one. */
            *has_error = 0;
            if (c->p < c->end && *c->p == '"') {
                int empty = 1;
                if (scan_string(c, NULL, NULL, &empty) != 0) return -1;
                *has_error = !empty;
            } else if (scan_value(c, depth + 1, NULL) != 0) {
                return -1;
            }
        } else if (scan_value(c, depth + 1, NULL) != 0) {
            return -1;
        }
        skip_ws(c);
        if (c->p >= c->end) return -1;
        if (*c->p == close) {
            c->p++;
            return 0;
        }
        if (*c->p != ',') return -1;
        c->p++;
        skip_ws(c);
    }
}

static int scan_value(cur *c, int depth, int *has_error)
{
    if (c->p >= c->end) return -1;
    switch (*c->p) {
    case '{': case '[': return scan_container(c, depth, has_error);
    case '"': return scan_string(c, NULL, NULL, NULL);
    case 't': return scan_literal(c, "true");
    case 'f': return scan_literal(c, "false");
    case 'n': return scan_literal(c, "null");
    default: return scan_number(c);
    }
}

int jsonv_object(const char *s, size_t len, int *has_error)
{
    int err = 0;
    cur c = { (const unsigned char *)s, (const unsigned char *)s + len };
    if (has_error) *has_error = 0;
    skip_ws(&c);
    if (c.p >= c.end || *c.p != '{') return -1;
    if (scan_container(&c, 0, &err) != 0) return -1;
    skip_ws(&c);
    if (c.p != c.end) return -1;
    if (has_error) *has_error = err;
    return 0;
}
