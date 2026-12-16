/* net_json.c - Go-compatible string escaping for the net_* modules (see net_json.h). */
#include "net_json.h"

#include "app.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* Decode one UTF-8 sequence at s (len > 0); *n = bytes used; -1 for an invalid byte (n = 1). */
long net_utf8_rune(const unsigned char *s, size_t len, size_t *n)
{
    *n = 1;
    if (s[0] < 0x80) return s[0];
    int need;
    long r, min;
    if ((s[0] & 0xe0) == 0xc0) need = 1, r = s[0] & 0x1f, min = 0x80;
    else if ((s[0] & 0xf0) == 0xe0) need = 2, r = s[0] & 0x0f, min = 0x800;
    else if ((s[0] & 0xf8) == 0xf0) need = 3, r = s[0] & 0x07, min = 0x10000;
    else return -1;
    if ((size_t)need >= len) return -1;
    for (int k = 1; k <= need; k++) {
        if ((s[k] & 0xc0) != 0x80) return -1;
        r = r << 6 | (s[k] & 0x3f);
    }
    if (r < min || r > 0x10ffff || (r >= 0xd800 && r <= 0xdfff)) return -1;
    *n = (size_t)need + 1;
    return r;
}

/* Go strconv.Quote for the error messages (printable ASCII and other valid runes kept; controls,
 * invalid bytes and the common non-printing runes escaped as Go does). */
void net_go_quote_to(char *out, size_t cap, const char *s, size_t len)
{
    size_t o = 0;
#define PUT(...) do { int w_ = snprintf(out + o, o < cap ? cap - o : 0, __VA_ARGS__); if (w_ > 0) o += (size_t)w_; } while (0)
    PUT("\"");
    for (size_t i = 0; i < len;) {
        size_t n;
        long r = net_utf8_rune((const unsigned char *)s + i, len - i, &n);
        if (r < 0) PUT("\\x%02x", (unsigned char)s[i]);
        else if (r == '"' || r == '\\') PUT("\\%c", (int)r);
        else if (r == '\a') PUT("\\a");
        else if (r == '\b') PUT("\\b");
        else if (r == '\f') PUT("\\f");
        else if (r == '\n') PUT("\\n");
        else if (r == '\r') PUT("\\r");
        else if (r == '\t') PUT("\\t");
        else if (r == '\v') PUT("\\v");
        else if (r < 0x20 || r == 0x7f) PUT("\\x%02x", (unsigned)r);
        else if ((r >= 0x80 && r < 0xa1) || r == 0xad || (r >= 0x2000 && r <= 0x200f) || (r >= 0x2028 && r <= 0x202f) ||
                 (r >= 0x205f && r <= 0x206f) || r == 0x3000 || r == 0xfeff || r == 0x1680 || (r >= 0xfff9 && r <= 0xfffb))
            PUT("\\u%04lx", r);
        else if (r >= 0xe000 && r <= 0xf8ff) PUT("\\u%04lx", r);       /* private use: not printable */
        else if (r >= 0xf0000) PUT("\\U%08lx", r);
        else PUT("%.*s", (int)n, s + i);
        i += n;
    }
    PUT("\"");
#undef PUT
    if (cap) out[o < cap ? o : cap - 1] = 0;
}


void net_go_quote(app_buf *b, const char *s, size_t len)
{
    size_t cap = len * 10 + 3;
    char *t = malloc(cap);
    if (!t) {
        b->failed = 1;
        return;
    }
    net_go_quote_to(t, cap, s, len);
    app_buf_puts(b, t);
    free(t);
}

void net_json_str(app_buf *b, const char *s, size_t len)
{
    static const char hex[] = "0123456789abcdef";
    const unsigned char *u = (const unsigned char *)s;
    size_t start = 0, i = 0;
    app_buf_put(b, "\"", 1);
    while (i < len) {
        unsigned char c = u[i];
        if (c < 0x80) {
            if (c >= 0x20 && c != '"' && c != '\\' && c != '<' && c != '>' && c != '&') {
                i++;
                continue;
            }
            app_buf_put(b, s + start, i - start);
            char e[7] = {'\\', 0, 0, 0, 0, 0, 0};
            size_t el = 2;
            switch (c) {
            case '\\': case '"': e[1] = (char)c; break;
            case '\b': e[1] = 'b'; break;
            case '\f': e[1] = 'f'; break;
            case '\n': e[1] = 'n'; break;
            case '\r': e[1] = 'r'; break;
            case '\t': e[1] = 't'; break;
            default:
                e[1] = 'u', e[2] = '0', e[3] = '0', e[4] = hex[c >> 4], e[5] = hex[c & 15];
                el = 6;
            }
            app_buf_put(b, e, el);
            start = ++i;
            continue;
        }
        size_t n;
        long r = net_utf8_rune(u + i, len - i, &n);
        if (r < 0 || r == 0x2028 || r == 0x2029) {
            app_buf_put(b, s + start, i - start);
            app_buf_puts(b, r < 0 ? "\\ufffd" : r == 0x2028 ? "\\u2028" : "\\u2029");
            i += n;
            start = i;
            continue;
        }
        i += n;
    }
    app_buf_put(b, s + start, len - start);
    app_buf_put(b, "\"", 1);
}
