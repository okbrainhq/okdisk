/* dav_util.c - see dav_util.h. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "dav_util.h"
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/random.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#include <time.h>
#include <unistd.h>

/* ---------------- buffer ---------------- */

void db_init(dbuf *b) { memset(b, 0, sizeof *b); }

void db_free(dbuf *b) {
    free(b->p);
    db_init(b);
}

static int db_grow(dbuf *b, size_t extra) {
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

void db_put(dbuf *b, const void *data, size_t n) {
    if (db_grow(b, n)) return;
    if (n) memcpy(b->p + b->len, data, n);
    b->len += n;
    b->p[b->len] = 0;
}

void db_puts(dbuf *b, const char *s) { db_put(b, s, strlen(s)); }

void db_printf(dbuf *b, const char *fmt, ...) {
    char tmp[512];
    va_list ap;
    va_start(ap, fmt);
    int n = vsnprintf(tmp, sizeof tmp, fmt, ap);
    va_end(ap);
    if (n < 0) { b->oom = 1; return; }
    if ((size_t)n < sizeof tmp) { db_put(b, tmp, (size_t)n); return; }
    if (db_grow(b, (size_t)n)) return;
    va_start(ap, fmt);
    vsnprintf(b->p + b->len, (size_t)n + 1, fmt, ap);
    va_end(ap);
    b->len += (size_t)n;
}

void db_xml(dbuf *b, const char *s) {
    for (; *s; s++) {
        switch (*s) {
        case '&': db_puts(b, "&amp;"); break;
        case '<': db_puts(b, "&lt;"); break;
        case '>': db_puts(b, "&gt;"); break;
        case '"': db_puts(b, "&quot;"); break;
        case '\'': db_puts(b, "&apos;"); break;
        default: db_put(b, s, 1);
        }
    }
}

/* Go's encoding/json: <, >, & and U+2028/U+2029 escaped too (HTML-safe). Input is valid UTF-8. */
void db_json_str(dbuf *b, const char *s) {
    static const char hex[] = "0123456789abcdef";
    db_puts(b, "\"");
    for (const unsigned char *p = (const unsigned char *)s; *p; p++) {
        unsigned char c = *p;
        if (c == '"') db_puts(b, "\\\"");
        else if (c == '\\') db_puts(b, "\\\\");
        else if (c == '\n') db_puts(b, "\\n");
        else if (c == '\r') db_puts(b, "\\r");
        else if (c == '\t') db_puts(b, "\\t");
        else if (c < 0x20 || c == '<' || c == '>' || c == '&') {
            char e[7] = {'\\', 'u', '0', '0', hex[c >> 4], hex[c & 15], 0};
            db_puts(b, e);
        } else if (c == 0xe2 && p[1] == 0x80 && (p[2] == 0xa8 || p[2] == 0xa9)) {
            db_puts(b, p[2] == 0xa8 ? "\\u2028" : "\\u2029");
            p += 2;
        } else db_put(b, p, 1);
    }
    db_puts(b, "\"");
}

static void pct(dbuf *b, unsigned char c) {
    static const char hex[] = "0123456789ABCDEF";
    char e[3] = {'%', hex[c >> 4], hex[c & 15]};
    db_put(b, e, 3);
}

static int unreserved(unsigned char c) {
    return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' ||
           c == '.' || c == '_' || c == '~';
}

void db_href(dbuf *b, const char *path) {
    for (const unsigned char *p = (const unsigned char *)path; *p; p++)
        if (unreserved(*p) || *p == '/') db_put(b, p, 1);
        else pct(b, *p);
}

void db_path_escape(dbuf *b, const char *s) {
    for (const unsigned char *p = (const unsigned char *)s; *p; p++)
        if (unreserved(*p) || *p == '$' || *p == '&' || *p == '+' || *p == ':' || *p == '=' || *p == '@')
            db_put(b, p, 1);
        else pct(b, *p);
}

/* ---------------- text and path rules ---------------- */

/* Decode one UTF-8 sequence at s[0..n); returns its length or 0 if invalid. */
static size_t utf8_one(const unsigned char *s, size_t n, uint32_t *cp) {
    unsigned char c = s[0];
    if (c < 0x80) { *cp = c; return 1; }
    size_t len;
    uint32_t v, min;
    if ((c & 0xe0) == 0xc0) { len = 2; v = c & 0x1f; min = 0x80; }
    else if ((c & 0xf0) == 0xe0) { len = 3; v = c & 0x0f; min = 0x800; }
    else if ((c & 0xf8) == 0xf0) { len = 4; v = c & 0x07; min = 0x10000; }
    else return 0;
    if (len > n) return 0;
    for (size_t i = 1; i < len; i++) {
        if ((s[i] & 0xc0) != 0x80) return 0;
        v = (v << 6) | (s[i] & 0x3f);
    }
    if (v < min || v > 0x10ffff || (v >= 0xd800 && v <= 0xdfff)) return 0;
    *cp = v;
    return len;
}

int du_utf8_valid(const char *s, size_t n) {
    const unsigned char *p = (const unsigned char *)s;
    for (size_t i = 0; i < n;) {
        uint32_t cp;
        size_t k = utf8_one(p + i, n - i, &cp);
        if (!k) return 0;
        i += k;
    }
    return 1;
}

int du_valid_segment(const char *s, size_t n) {
    if (n == 0 || n > DU_MAX_SEGMENT) return 0;
    if ((n == 1 && s[0] == '.') || (n == 2 && s[0] == '.' && s[1] == '.')) return 0;
    const unsigned char *p = (const unsigned char *)s;
    for (size_t i = 0; i < n;) {
        if (p[i] < 0x80) {
            if (p[i] < 32 || p[i] == 127 || p[i] == '/' || p[i] == '\\') return 0;
            i++;
            continue;
        }
        uint32_t cp;
        size_t k = utf8_one(p + i, n - i, &cp);
        if (!k || cp == 0xfffe || cp == 0xffff) return 0;
        i += k;
    }
    return 1;
}

int du_valid_rel(const char *p) {
    size_t n = strlen(p);
    if (n == 0 || n > DU_MAX_PATH || !du_utf8_valid(p, n)) return 0;
    const char *s = p;
    for (;;) {
        const char *e = strchr(s, '/');
        size_t k = e ? (size_t)(e - s) : strlen(s);
        if (k == 0 || k > DU_MAX_SEGMENT || (k == 1 && s[0] == '.') || (k == 2 && s[0] == '.' && s[1] == '.'))
            return 0;
        for (size_t i = 0; i < k; i++) {
            unsigned char c = (unsigned char)s[i];
            if (c < 0x20 || c == 0x7f || c == '\\') return 0;
        }
        if (!e) break;
        s = e + 1;
    }
    return 1;
}

static int hexval(int c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

int du_pct_decode(const char *src, size_t n, char *out, size_t cap, size_t *outn) {
    size_t o = 0;
    for (size_t i = 0; i < n; i++) {
        int c = (unsigned char)src[i];
        if (c == '%') {
            if (i + 2 >= n) return -1;
            int h = hexval(src[i + 1]), l = hexval(src[i + 2]);
            if (h < 0 || l < 0) return -1;
            c = h * 16 + l;
            i += 2;
        }
        if (o + 1 >= cap) return -1;
        out[o++] = (char)c;
    }
    out[o] = 0;
    if (outn) *outn = o;
    return 0;
}

void du_split(const char *rel, char *parent, size_t pcap, const char **name) {
    const char *slash = strrchr(rel, '/');
    if (!slash) {
        if (pcap) parent[0] = 0;
        *name = rel;
        return;
    }
    size_t n = (size_t)(slash - rel);
    if (n >= pcap) n = pcap ? pcap - 1 : 0;
    memcpy(parent, rel, n);
    parent[n] = 0;
    *name = slash + 1;
}

int du_join(char *out, size_t cap, const char *a, const char *b) {
    int n = *a ? snprintf(out, cap, "%s/%s", a, b) : snprintf(out, cap, "%s", b);
    return n < 0 || (size_t)n >= cap ? -1 : 0;
}

int du_casefold_eq(const char *a, const char *b) {
    for (;; a++, b++) {
        unsigned char x = (unsigned char)*a, y = (unsigned char)*b;
        if (x >= 'A' && x <= 'Z') x += 32;
        if (y >= 'A' && y <= 'Z') y += 32;
        if (x != y) return 0;
        if (!x) return 1;
    }
}

int du_is_hex(const char *s, size_t n) {
    if (strlen(s) != n) return 0;
    for (size_t i = 0; i < n; i++)
        if (!((s[i] >= '0' && s[i] <= '9') || (s[i] >= 'a' && s[i] <= 'f'))) return 0;
    return 1;
}

int du_has_header(const ok_request *req, const char *name) {
    char v[8];
    return ok_req_header(req, name, v, sizeof v) != OK_PARAM_MISSING;
}

/* ---------------- staging ---------------- */

/* RUN/dav, where RUN is this process's own mkdtemp directory (a->run_tmp): nothing in it
 * predates this run, so an engine output name chosen here can never replace someone's file. */
static int stage_dir(app *a, char *out, size_t cap) {
    if (!du_state_ok(a) || !a->run_tmp || a->run_tmp[0] != '/') return -1;
    int n = snprintf(out, cap, "%s/dav", a->run_tmp);
    if (n < 0 || (size_t)n >= cap) return -1;
    if (mkdir(out, 0700) != 0 && errno != EEXIST) return -1;
    struct stat st;
    if (lstat(out, &st) != 0 || !S_ISDIR(st.st_mode) || st.st_uid != geteuid() || (st.st_mode & 077)) return -1;
    return 0;
}

static unsigned long long stage_seq(void) {
    static unsigned long long seq;
    return __atomic_add_fetch(&seq, 1, __ATOMIC_RELAXED);
}

int du_stage_name(app *a, char *path_out, size_t cap) {
    char dir[PATH_MAX];
    if (stage_dir(a, dir, sizeof dir)) return -1;
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    for (int i = 0; i < 16; i++) {
        int n = snprintf(path_out, cap, "%s/o.%ld.%llu.%lld%ld", dir, (long)getpid(), stage_seq(),
                         (long long)ts.tv_sec, ts.tv_nsec);
        if (n < 0 || (size_t)n >= cap) return -1;
        struct stat st;
        if (lstat(path_out, &st) != 0 && errno == ENOENT) return 0;
    }
    return -1;
}

int du_stage_file(app *a, char *path_out, size_t cap) {
    char dir[PATH_MAX];
    if (stage_dir(a, dir, sizeof dir)) return -1;
    int n = snprintf(path_out, cap, "%s/i.XXXXXX", dir);
    if (n < 0 || (size_t)n >= cap) return -1;
    int fd = mkostemp(path_out, O_CLOEXEC);
    return fd;
}

int du_staging_room(app *a, uint64_t n) {
    char dir[PATH_MAX];
    if (stage_dir(a, dir, sizeof dir)) return 0;
    struct statvfs sv;
    if (statvfs(dir, &sv) != 0) return 0;
    unsigned long long bs = sv.f_frsize ? sv.f_frsize : sv.f_bsize;
    unsigned long long avail =
        bs && sv.f_bavail > ULLONG_MAX / bs ? ULLONG_MAX : (unsigned long long)sv.f_bavail * bs;
    unsigned long long res = (unsigned long long)app_disk_reserve(a);
    return n <= avail && avail - n >= res;
}

int du_random(void *buf, size_t n) {
    size_t got = 0;
    while (got < n) {
        ssize_t r = getrandom((char *)buf + got, n - got, 0);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) return -1;
        got += (size_t)r;
    }
    return 0;
}

int du_copy_fd(int in, int out, uint64_t n) {
    char buf[1 << 16];
    uint64_t off = 0;
    while (off < n) {
        size_t want = n - off < sizeof buf ? (size_t)(n - off) : sizeof buf;
        ssize_t r = pread(in, buf, want, (off_t)off);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) return -1;
        for (ssize_t done = 0; done < r;) {
            ssize_t w = write(out, buf + done, (size_t)(r - done));
            if (w < 0 && errno == EINTR) continue;
            if (w <= 0) return -1;
            done += w;
        }
        off += (uint64_t)r;
    }
    return 0;
}

/* ---------------- write gate ---------------- */

int du_state_ok(const app *a) {
    /* existing mode (EXISTING.md): okdiskd's --state, re-checked by the caller per request */
    if (a && a->existing) return a->state && a->state[0] == '/';
    if (!a || !a->root || !a->state || a->root[0] != '/') return 0;
    size_t n = strlen(a->root);
    return !strncmp(a->state, a->root, n) && !strcmp(a->state + n, "/state");
}

/* The write gate is the daemon's (common.c): one opt-in for /v1, /dav and /_okdisk/v1 writes. */
int du_writes_enabled(const app *a) { return app_writes_enabled(a); }

/* ---------------- SHA-256 (FIPS 180-4) ---------------- */

static const uint32_t K[64] = {
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2};

#define ROR(x, n) (((x) >> (n)) | ((x) << (32 - (n))))

static void sha_block(du_sha *s, const unsigned char *p) {
    uint32_t w[64];
    for (int i = 0; i < 16; i++)
        w[i] = (uint32_t)p[4 * i] << 24 | (uint32_t)p[4 * i + 1] << 16 | (uint32_t)p[4 * i + 2] << 8 | p[4 * i + 3];
    for (int i = 16; i < 64; i++) {
        uint32_t s0 = ROR(w[i - 15], 7) ^ ROR(w[i - 15], 18) ^ (w[i - 15] >> 3);
        uint32_t s1 = ROR(w[i - 2], 17) ^ ROR(w[i - 2], 19) ^ (w[i - 2] >> 10);
        w[i] = w[i - 16] + s0 + w[i - 7] + s1;
    }
    uint32_t a = s->h[0], b = s->h[1], c = s->h[2], d = s->h[3], e = s->h[4], f = s->h[5], g = s->h[6], h = s->h[7];
    for (int i = 0; i < 64; i++) {
        uint32_t t1 = h + (ROR(e, 6) ^ ROR(e, 11) ^ ROR(e, 25)) + ((e & f) ^ (~e & g)) + K[i] + w[i];
        uint32_t t2 = (ROR(a, 2) ^ ROR(a, 13) ^ ROR(a, 22)) + ((a & b) ^ (a & c) ^ (b & c));
        h = g; g = f; f = e; e = d + t1; d = c; c = b; b = a; a = t1 + t2;
    }
    s->h[0] += a; s->h[1] += b; s->h[2] += c; s->h[3] += d;
    s->h[4] += e; s->h[5] += f; s->h[6] += g; s->h[7] += h;
}

void du_sha_init(du_sha *s) {
    static const uint32_t iv[8] = {0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
                                   0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19};
    memcpy(s->h, iv, sizeof iv);
    s->n = 0;
    s->used = 0;
}

void du_sha_update(du_sha *s, const void *data, size_t n) {
    const unsigned char *p = data;
    s->n += n;
    while (n) {
        size_t take = 64 - s->used < n ? 64 - s->used : n;
        memcpy(s->buf + s->used, p, take);
        s->used += take;
        p += take;
        n -= take;
        if (s->used == 64) {
            sha_block(s, s->buf);
            s->used = 0;
        }
    }
}

void du_sha_hex(du_sha *s, char out[65]) {
    uint64_t bits = s->n * 8;
    unsigned char pad = 0x80, zero = 0;
    du_sha_update(s, &pad, 1);
    while (s->used != 56) du_sha_update(s, &zero, 1);
    unsigned char len[8];
    for (int i = 0; i < 8; i++) len[i] = (unsigned char)(bits >> (56 - 8 * i));
    du_sha_update(s, len, 8);
    static const char hex[] = "0123456789abcdef";
    for (int i = 0; i < 8; i++)
        for (int j = 0; j < 4; j++) {
            unsigned char byte = (unsigned char)(s->h[i] >> (24 - 8 * j));
            out[8 * i + 2 * j] = hex[byte >> 4];
            out[8 * i + 2 * j + 1] = hex[byte & 15];
        }
    out[64] = 0;
}

int du_sha_fd(int fd, uint64_t n, char out[65]) {
    du_sha s;
    du_sha_init(&s);
    char buf[1 << 16];
    uint64_t off = 0;
    while (off < n) {
        size_t want = n - off < sizeof buf ? (size_t)(n - off) : sizeof buf;
        ssize_t r = pread(fd, buf, want, (off_t)off);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) return -1;
        du_sha_update(&s, buf, (size_t)r);
        off += (uint64_t)r;
    }
    char extra;
    if (pread(fd, &extra, 1, (off_t)n) != 0) return -1; /* longer than expected */
    du_sha_hex(&s, out);
    return 0;
}
