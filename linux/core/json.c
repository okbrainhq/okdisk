/* json.c - bounded JSON writer and a small DOM parser for untrusted store records. */
#include "okd.h"
#include <stdlib.h>
#include <string.h>
#include <errno.h>

/* ---------------- writer ---------------- */

void json_escape(okd_buf *b, const char *s) {
    static const char hx[] = "0123456789abcdef";
    buf_put(b, "\"", 1);
    for (const unsigned char *p = (const unsigned char *)s; *p; p++) {
        unsigned char ch = *p;
        if (ch == '"') buf_puts(b, "\\\"");
        else if (ch == '\\') buf_puts(b, "\\\\");
        else if (ch == '\n') buf_puts(b, "\\n");
        else if (ch == '\r') buf_puts(b, "\\r");
        else if (ch == '\t') buf_puts(b, "\\t");
        else if (ch < 0x20 || ch == 0x7f) {
            char u[7] = {'\\', 'u', '0', '0', hx[ch >> 4], hx[ch & 15], 0};
            buf_puts(b, u);
        } else buf_put(b, &ch, 1);
    }
    buf_put(b, "\"", 1);
}

void jw_init(okd_jw *w) {
    buf_init(&w->b);
    w->depth = 0;
    memset(w->comma, 0, sizeof w->comma);
}
void jw_free(okd_jw *w) { buf_free(&w->b); }

static void jw_pre(okd_jw *w, const char *key) {
    if (w->comma[w->depth]) buf_put(&w->b, ",", 1);
    w->comma[w->depth] = 1;
    if (key) {
        json_escape(&w->b, key);
        buf_put(&w->b, ":", 1);
    }
}
void jw_obj(okd_jw *w, const char *key) {
    jw_pre(w, key);
    buf_put(&w->b, "{", 1);
    if (w->depth < 63) w->depth++;
    w->comma[w->depth] = 0;
}
void jw_end_obj(okd_jw *w) {
    buf_put(&w->b, "}", 1);
    if (w->depth > 0) w->depth--;
}
void jw_arr(okd_jw *w, const char *key) {
    jw_pre(w, key);
    buf_put(&w->b, "[", 1);
    if (w->depth < 63) w->depth++;
    w->comma[w->depth] = 0;
}
void jw_end_arr(okd_jw *w) {
    buf_put(&w->b, "]", 1);
    if (w->depth > 0) w->depth--;
}
void jw_str(okd_jw *w, const char *key, const char *v) {
    jw_pre(w, key);
    if (v) json_escape(&w->b, v);
    else buf_puts(&w->b, "null");
}
void jw_int(okd_jw *w, const char *key, long long v) {
    jw_pre(w, key);
    buf_printf(&w->b, "%lld", v);
}
void jw_bool(okd_jw *w, const char *key, int v) {
    jw_pre(w, key);
    buf_puts(&w->b, v ? "true" : "false");
}
void jw_null(okd_jw *w, const char *key) {
    jw_pre(w, key);
    buf_puts(&w->b, "null");
}
void jw_raw(okd_jw *w, const char *key, const char *raw) {
    jw_pre(w, key);
    buf_puts(&w->b, raw);
}

/* ---------------- parser ---------------- */

typedef struct {
    const char *p, *end;
    int depth;
    okd_err *e;
} jp;

static void ws(jp *j) {
    while (j->p < j->end && (*j->p == ' ' || *j->p == '\n' || *j->p == '\r' || *j->p == '\t')) j->p++;
}

static jnode *jn_new(jn_type t) {
    jnode *n = calloc(1, sizeof *n);
    if (n) n->t = t;
    return n;
}

void json_free(jnode *n) {
    while (n) {
        jnode *next = n->next;
        json_free(n->kids);
        free(n->s);
        free(n->key);
        free(n);
        n = next;
    }
}

static int hexv(char c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

static char *parse_string(jp *j) {
    if (j->p >= j->end || *j->p != '"') return NULL;
    j->p++;
    okd_buf b;
    buf_init(&b);
    while (j->p < j->end && *j->p != '"') {
        unsigned char ch = (unsigned char)*j->p++;
        if (ch < 0x20) goto bad;
        if (ch == '\\') {
            if (j->p >= j->end) goto bad;
            char esc = *j->p++;
            switch (esc) {
            case '"': buf_put(&b, "\"", 1); break;
            case '\\': buf_put(&b, "\\", 1); break;
            case '/': buf_put(&b, "/", 1); break;
            case 'b': buf_put(&b, "\b", 1); break;
            case 'f': buf_put(&b, "\f", 1); break;
            case 'n': buf_put(&b, "\n", 1); break;
            case 'r': buf_put(&b, "\r", 1); break;
            case 't': buf_put(&b, "\t", 1); break;
            case 'u': {
                if (j->end - j->p < 4) goto bad;
                int v = 0;
                for (int i = 0; i < 4; i++) {
                    int h = hexv(j->p[i]);
                    if (h < 0) goto bad;
                    v = v * 16 + h;
                }
                j->p += 4;
                /* records only contain \u00XX escapes for control chars; reject NUL and surrogates */
                if (v == 0 || (v >= 0xd800 && v <= 0xdfff)) goto bad;
                unsigned char u[3];
                if (v < 0x80) { u[0] = (unsigned char)v; buf_put(&b, u, 1); }
                else if (v < 0x800) {
                    u[0] = (unsigned char)(0xc0 | (v >> 6)); u[1] = (unsigned char)(0x80 | (v & 0x3f));
                    buf_put(&b, u, 2);
                } else {
                    u[0] = (unsigned char)(0xe0 | (v >> 12)); u[1] = (unsigned char)(0x80 | ((v >> 6) & 0x3f));
                    u[2] = (unsigned char)(0x80 | (v & 0x3f));
                    buf_put(&b, u, 3);
                }
                break;
            }
            default: goto bad;
            }
        } else buf_put(&b, &ch, 1);
    }
    if (j->p >= j->end) goto bad;
    j->p++;
    return buf_take(&b);
bad:
    buf_free(&b);
    return NULL;
}

static jnode *parse_value(jp *j);

static jnode *parse_container(jp *j, int obj) {
    jnode *n = jn_new(obj ? JN_OBJ : JN_ARR), *last = NULL;
    if (!n) return NULL;
    j->p++;
    if (++j->depth > 32) goto bad;
    ws(j);
    if (j->p < j->end && *j->p == (obj ? '}' : ']')) { j->p++; j->depth--; return n; }
    for (;;) {
        char *key = NULL;
        ws(j);
        if (obj) {
            key = parse_string(j);
            if (!key) goto bad;
            ws(j);
            if (j->p >= j->end || *j->p != ':') { free(key); goto bad; }
            j->p++;
        }
        jnode *v = parse_value(j);
        if (!v) { free(key); goto bad; }
        v->key = key;
        if (last) last->next = v; else n->kids = v;
        last = v;
        if (++n->n > 100000) goto bad;
        ws(j);
        if (j->p >= j->end) goto bad;
        if (*j->p == ',') { j->p++; continue; }
        if (*j->p == (obj ? '}' : ']')) { j->p++; break; }
        goto bad;
    }
    j->depth--;
    return n;
bad:
    json_free(n);
    return NULL;
}

static jnode *parse_value(jp *j) {
    ws(j);
    if (j->p >= j->end) return NULL;
    char c = *j->p;
    if (c == '{') return parse_container(j, 1);
    if (c == '[') return parse_container(j, 0);
    if (c == '"') {
        char *s = parse_string(j);
        if (!s) return NULL;
        jnode *n = jn_new(JN_STR);
        if (!n) { free(s); return NULL; }
        n->s = s;
        return n;
    }
    if (c == 't' && j->end - j->p >= 4 && !memcmp(j->p, "true", 4)) {
        j->p += 4; jnode *n = jn_new(JN_BOOL); if (n) n->b = 1; return n;
    }
    if (c == 'f' && j->end - j->p >= 5 && !memcmp(j->p, "false", 5)) {
        j->p += 5; return jn_new(JN_BOOL);
    }
    if (c == 'n' && j->end - j->p >= 4 && !memcmp(j->p, "null", 4)) {
        j->p += 4; return jn_new(JN_NULL);
    }
    if (c == '-' || (c >= '0' && c <= '9')) {
        const char *s = j->p;
        if (*j->p == '-') j->p++;
        int digits = 0, isint = 1;
        while (j->p < j->end && *j->p >= '0' && *j->p <= '9') { j->p++; digits++; }
        if (!digits || digits > 19) return NULL;
        if (j->p < j->end && (*j->p == '.' || *j->p == 'e' || *j->p == 'E')) {
            isint = 0;
            j->p++;
            while (j->p < j->end && ((*j->p >= '0' && *j->p <= '9') || *j->p == '+' || *j->p == '-' ||
                                     *j->p == 'e' || *j->p == 'E'))
                j->p++;
        }
        char tmp[64];
        size_t len = (size_t)(j->p - s);
        if (len >= sizeof tmp) return NULL;
        memcpy(tmp, s, len);
        tmp[len] = 0;
        jnode *n = jn_new(JN_NUM);
        if (!n) return NULL;
        n->is_int = isint;
        errno = 0;
        n->num = isint ? strtoll(tmp, NULL, 10) : 0;
        if (errno) { free(n); return NULL; }
        return n;
    }
    return NULL;
}

jnode *json_parse(const char *text, size_t len, okd_err *e) {
    jp j = {text, text + len, 0, e};
    jnode *n = parse_value(&j);
    if (n) {
        ws(&j);
        if (j.p != j.end) { json_free(n); n = NULL; }
    }
    if (!n && e) okd_fail(e, "corrupt", "malformed JSON");
    return n;
}

const jnode *jget(const jnode *obj, const char *key) {
    if (!obj || obj->t != JN_OBJ) return NULL;
    const jnode *found = NULL;
    for (const jnode *k = obj->kids; k; k = k->next)
        if (k->key && !strcmp(k->key, key)) {
            if (found) return NULL; /* duplicate keys are rejected (ambiguous) */
            found = k;
        }
    return found;
}

const char *jstr(const jnode *obj, const char *key) {
    const jnode *n = jget(obj, key);
    return n && n->t == JN_STR ? n->s : NULL;
}

int jint(const jnode *obj, const char *key, long long *out) {
    const jnode *n = jget(obj, key);
    if (!n || n->t != JN_NUM || !n->is_int) return -1;
    *out = n->num;
    return 0;
}
