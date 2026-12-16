/* dav_json.c - see dav_json.h. */
#include "dav_json.h"
#include "dav_util.h"
#include <errno.h>
#include <limits.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

typedef struct {
    const char *p, *end;
    int depth;
} jp;

static void ws(jp *j) {
    while (j->p < j->end && (*j->p == ' ' || *j->p == '\t' || *j->p == '\n' || *j->p == '\r')) j->p++;
}

static int hex4(const char *p, uint32_t *v) {
    *v = 0;
    for (int i = 0; i < 4; i++) {
        char c = p[i];
        int d = c >= '0' && c <= '9' ? c - '0' : c >= 'a' && c <= 'f' ? c - 'a' + 10 : c >= 'A' && c <= 'F' ? c - 'A' + 10 : -1;
        if (d < 0) return -1;
        *v = *v << 4 | (uint32_t)d;
    }
    return 0;
}

static void put_utf8(dbuf *b, uint32_t cp) {
    char o[4];
    if (cp < 0x80) { o[0] = (char)cp; db_put(b, o, 1); }
    else if (cp < 0x800) { o[0] = (char)(0xc0 | cp >> 6); o[1] = (char)(0x80 | (cp & 63)); db_put(b, o, 2); }
    else if (cp < 0x10000) {
        o[0] = (char)(0xe0 | cp >> 12); o[1] = (char)(0x80 | ((cp >> 6) & 63)); o[2] = (char)(0x80 | (cp & 63));
        db_put(b, o, 3);
    } else {
        o[0] = (char)(0xf0 | cp >> 18); o[1] = (char)(0x80 | ((cp >> 12) & 63));
        o[2] = (char)(0x80 | ((cp >> 6) & 63)); o[3] = (char)(0x80 | (cp & 63));
        db_put(b, o, 4);
    }
}

/* At '"'. Decodes into a malloc'd string. */
static int str(jp *j, char **out, size_t *len, int *has_nul) {
    j->p++;
    dbuf b;
    db_init(&b);
    db_put(&b, "", 0);
    *has_nul = 0;
    const char *run = j->p;
    while (j->p < j->end) {
        unsigned char c = (unsigned char)*j->p;
        if (c == '"') {
            if (!du_utf8_valid(run, (size_t)(j->p - run))) break;
            db_put(&b, run, (size_t)(j->p - run));
            j->p++;
            if (b.oom) break;
            *out = b.p;
            *len = b.len;
            return 0;
        }
        if (c < 0x20) break;
        if (c != '\\') { j->p++; continue; }
        if (!du_utf8_valid(run, (size_t)(j->p - run))) break;
        db_put(&b, run, (size_t)(j->p - run));
        if (j->end - j->p < 2) break;
        char e = j->p[1];
        j->p += 2;
        const char *simple = strchr("\"\\/bfnrt", e);
        if (e && simple) {
            static const char map[] = "\"\\/\b\f\n\r\t";
            db_put(&b, &map[simple - "\"\\/bfnrt"], 1);
        } else if (e == 'u') {
            uint32_t cp, lo;
            if (j->end - j->p < 4 || hex4(j->p, &cp)) break;
            j->p += 4;
            if (cp >= 0xdc00 && cp <= 0xdfff) break;
            if (cp >= 0xd800 && cp <= 0xdbff) {
                if (j->end - j->p < 6 || j->p[0] != '\\' || j->p[1] != 'u' || hex4(j->p + 2, &lo) || lo < 0xdc00 || lo > 0xdfff)
                    break;
                j->p += 6;
                cp = 0x10000 + ((cp - 0xd800) << 10) + (lo - 0xdc00);
            }
            if (cp == 0) *has_nul = 1;
            put_utf8(&b, cp);
        } else break;
        run = j->p;
    }
    db_free(&b);
    return -1;
}

static int num(jp *j, dj *v) {
    const char *s = j->p;
    if (j->p < j->end && *j->p == '-') j->p++;
    if (j->p >= j->end) return -1;
    if (*j->p == '0') j->p++;
    else if (*j->p >= '1' && *j->p <= '9') while (j->p < j->end && *j->p >= '0' && *j->p <= '9') j->p++;
    else return -1;
    if (j->p < j->end && *j->p == '.') {
        j->p++;
        if (j->p >= j->end || *j->p < '0' || *j->p > '9') return -1;
        while (j->p < j->end && *j->p >= '0' && *j->p <= '9') j->p++;
    }
    if (j->p < j->end && (*j->p == 'e' || *j->p == 'E')) {
        j->p++;
        if (j->p < j->end && (*j->p == '+' || *j->p == '-')) j->p++;
        if (j->p >= j->end || *j->p < '0' || *j->p > '9') return -1;
        while (j->p < j->end && *j->p >= '0' && *j->p <= '9') j->p++;
    }
    v->len = (size_t)(j->p - s);
    v->s = malloc(v->len + 1);
    if (!v->s) return -1;
    memcpy(v->s, s, v->len);
    v->s[v->len] = 0;
    return 0;
}

static dj *value(jp *j);

static int lit(jp *j, const char *w) {
    size_t n = strlen(w);
    if ((size_t)(j->end - j->p) < n || memcmp(j->p, w, n)) return -1;
    j->p += n;
    return 0;
}

static dj *value(jp *j) {
    ws(j);
    if (j->p >= j->end) return NULL;
    dj *v = calloc(1, sizeof *v);
    if (!v) return NULL;
    char c = *j->p;
    int bad = 0;
    if (c == '{' || c == '[') {
        if (++j->depth > DJ_MAX_DEPTH) { free(v); return NULL; }
        v->t = c == '{' ? DJ_OBJ : DJ_ARR;
        char close = c == '{' ? '}' : ']';
        j->p++;
        ws(j);
        dj **tail = &v->child;
        if (j->p < j->end && *j->p == close) j->p++;
        else
            for (;;) {
                char *key = NULL;
                size_t klen = 0;
                int knul = 0;
                if (v->t == DJ_OBJ) {
                    ws(j);
                    if (j->p >= j->end || *j->p != '"' || str(j, &key, &klen, &knul)) { bad = 1; break; }
                    ws(j);
                    if (j->p >= j->end || *j->p != ':') { free(key); bad = 1; break; }
                    j->p++;
                }
                dj *kid = value(j);
                if (!kid) { free(key); bad = 1; break; }
                kid->key = key;
                kid->key_nul = knul;
                *tail = kid;
                tail = &kid->next;
                v->n++;
                ws(j);
                if (j->p < j->end && *j->p == ',') { j->p++; continue; }
                if (j->p < j->end && *j->p == close) { j->p++; break; }
                bad = 1;
                break;
            }
        j->depth--;
    } else if (c == '"') {
        v->t = DJ_STR;
        bad = str(j, &v->s, &v->len, &v->has_nul);
    } else if (c == 't' || c == 'f') {
        v->t = DJ_BOOL;
        v->b = c == 't';
        bad = lit(j, c == 't' ? "true" : "false");
    } else if (c == 'n') {
        v->t = DJ_NULL;
        bad = lit(j, "null");
    } else {
        v->t = DJ_NUM;
        bad = num(j, v);
    }
    if (bad) {
        dj_free(v);
        return NULL;
    }
    return v;
}

dj *dj_parse(const char *text, size_t n) {
    jp j = {text, text + n, 0};
    dj *v = value(&j);
    if (!v) return NULL;
    ws(&j);
    if (j.p != j.end) {
        dj_free(v);
        return NULL;
    }
    return v;
}

void dj_free(dj *v) {
    while (v) {
        dj *next = v->next;
        dj_free(v->child);
        free(v->s);
        free(v->key);
        free(v);
        v = next;
    }
}

const dj *dj_get(const dj *obj, const char *key) {
    if (!obj || obj->t != DJ_OBJ) return NULL;
    for (const dj *k = obj->child; k; k = k->next)
        if (!k->key_nul && !strcmp(k->key, key)) return k;
    return NULL;
}

const char *dj_str(const dj *v) { return v && v->t == DJ_STR && !v->has_nul ? v->s : NULL; }

int dj_int(const dj *v, long long *out) {
    if (!v || v->t != DJ_NUM || strpbrk(v->s, ".eE")) return -1;
    errno = 0;
    char *e;
    long long x = strtoll(v->s, &e, 10);
    if (errno || *e) return -1;
    *out = x;
    return 0;
}

int dj_true(const dj *v) { return v && v->t == DJ_BOOL && v->b; }
