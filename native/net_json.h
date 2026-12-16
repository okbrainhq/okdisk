/* net_json.h - Go-compatible text helpers of the net_* modules: encoding/json string escaping
 * (HTML-safe, � for invalid UTF-8,  / ) and strconv.Quote for error messages. */
#ifndef OKDISK_NATIVE_NET_JSON_H
#define OKDISK_NATIVE_NET_JSON_H

#include <stddef.h>

struct app_buf;
/* A JSON string literal exactly as Go's json.Marshal writes s[0..len). */
void net_json_str(struct app_buf *b, const char *s, size_t len);
/* strconv.Quote(s) (printable runes kept; see net_json.c for the non-printing set covered). */
void net_go_quote(struct app_buf *b, const char *s, size_t len);
/* Same into out[cap] (truncated, always NUL-terminated when cap > 0). */
void net_go_quote_to(char *out, size_t cap, const char *s, size_t len);
/* One UTF-8 sequence at s (len > 0): the rune, or -1 for an invalid byte; *n = bytes used (1 when
 * invalid). Strict: no overlongs, surrogates or values above U+10FFFF. */
long net_utf8_rune(const unsigned char *s, size_t len, size_t *n);

#endif
