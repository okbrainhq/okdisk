/* pool_util.c - see pool_util.h. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_util.h"

#include <errno.h>
#include <fcntl.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/random.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

int pool_valid_id(const char *s)
{
    if (!s) return 0;
    for (int i = 0; i < POOL_ID_LEN; i++)
        if (!((s[i] >= '0' && s[i] <= '9') || (s[i] >= 'a' && s[i] <= 'f'))) return 0;
    return s[POOL_ID_LEN] == '\0';
}

int pool_new_id(char out[POOL_ID_LEN + 1])
{
    static const char hex[] = "0123456789abcdef";
    unsigned char r[16];
    size_t got = 0;
    while (got < sizeof r) {
        ssize_t n = getrandom(r + got, sizeof r - got, 0);
        if (n < 0) {
            if (errno == EINTR) continue;
            return -1;
        }
        got += (size_t)n;
    }
    for (int i = 0; i < 16; i++) {
        out[2 * i] = hex[r[i] >> 4];
        out[2 * i + 1] = hex[r[i] & 15];
    }
    out[POOL_ID_LEN] = '\0';
    return 0;
}

int pool_valid_path(const char *p)
{
    size_t n = p ? strlen(p) : 0;
    if (n == 0 || n > POOL_MAX_PATH) return 0;
    size_t seg = 0;
    for (size_t i = 0; i <= n; i++) {
        unsigned char c = (unsigned char)p[i];
        if (c == '/' || c == '\0') {
            const char *s = p + i - seg;
            if (seg == 0 || seg > POOL_MAX_SEGMENT || (seg == 1 && s[0] == '.') || (seg == 2 && s[0] == '.' && s[1] == '.'))
                return 0;
            seg = 0;
            continue;
        }
        if (c < 0x20 || c == 0x7f || c == '\\') return 0;
        seg++;
    }
    return 1;
}

/* Decodes one UTF-8 rune; 0 for an invalid sequence. */
static size_t rune(const unsigned char *s, size_t n, unsigned *cp)
{
    unsigned c = s[0];
    size_t len;
    unsigned min;
    if (c < 0x80) {
        *cp = c;
        return 1;
    }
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

const char *pool_name_problem(const char *name)
{
    size_t n = name ? strlen(name) : 0;
    if (n == 0) return "pool name is empty";
    if (n > POOL_MAX_NAME) return "pool name is longer than 180 bytes";
    if (!strcmp(name, ".") || !strcmp(name, "..")) return "pool name must not be \".\" or \"..\"";
    const unsigned char *u = (const unsigned char *)name;
    for (size_t i = 0; i < n;) {
        unsigned cp;
        size_t k = rune(u + i, n - i, &cp);
        if (!k) return "pool name is not valid UTF-8";
        if (cp < 0x20 || cp == 0x7f) return "pool name contains a control character";
        if (cp == '/' || cp == '\\') return "pool name contains '/' or '\\'";
        if (cp == 0xfffe || cp == 0xffff) return "pool name contains a non-character";
        i += k;
    }
    return NULL;
}

int pool_reserved_name(const char *name)
{
    return name && !strncmp(name, POOL_RESERVED_PREFIX, sizeof POOL_RESERVED_PREFIX - 1);
}

const char *pool_split(const char *path, char *parent, size_t cap)
{
    const char *slash = strrchr(path, '/');
    if (!slash) {
        if (cap) parent[0] = '\0';
        return path;
    }
    size_t n = (size_t)(slash - path);
    if (n >= cap) n = cap ? cap - 1 : 0;
    if (cap) {
        memcpy(parent, path, n);
        parent[n] = '\0';
    }
    return slash + 1;
}

size_t pool_stem_len(const char *name)
{
    const char *dot = strchr(name, '.');
    if (dot && dot > name) return (size_t)(dot - name);
    return strlen(name);
}

void pool_first_segments(const char *folder, int n, char *out, size_t cap)
{
    size_t len = strlen(folder);
    if (n > 0) {
        for (size_t i = 0; i < len; i++) {
            if (folder[i] == '/' && --n == 0) {
                len = i;
                break;
            }
        }
    }
    if (len >= cap) len = cap ? cap - 1 : 0;
    if (cap) {
        memcpy(out, folder, len);
        out[len] = '\0';
    }
}

int pool_path_covers(const char *prefix, const char *path)
{
    size_t n = strlen(prefix);
    if (n == 0) return 1;
    return !strncmp(path, prefix, n) && (path[n] == '\0' || path[n] == '/');
}

int pool_path_within(const char *path, const char *folder)
{
    size_t n = strlen(folder);
    return !strncmp(path, folder, n) && path[n] == '/';
}

/* ---------------- SHA-256 ---------------- */

static const uint32_t K[64] = {
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
};

#define ROR(x, n) (((x) >> (n)) | ((x) << (32 - (n))))

static void sha_block(uint32_t h[8], const unsigned char *p)
{
    uint32_t w[64], a, b, c, d, e, f, g, hh;
    for (int i = 0; i < 16; i++)
        w[i] = (uint32_t)p[4 * i] << 24 | (uint32_t)p[4 * i + 1] << 16 | (uint32_t)p[4 * i + 2] << 8 | p[4 * i + 3];
    for (int i = 16; i < 64; i++) {
        uint32_t s0 = ROR(w[i - 15], 7) ^ ROR(w[i - 15], 18) ^ (w[i - 15] >> 3);
        uint32_t s1 = ROR(w[i - 2], 17) ^ ROR(w[i - 2], 19) ^ (w[i - 2] >> 10);
        w[i] = w[i - 16] + s0 + w[i - 7] + s1;
    }
    a = h[0], b = h[1], c = h[2], d = h[3], e = h[4], f = h[5], g = h[6], hh = h[7];
    for (int i = 0; i < 64; i++) {
        uint32_t S1 = ROR(e, 6) ^ ROR(e, 11) ^ ROR(e, 25);
        uint32_t ch = (e & f) ^ (~e & g);
        uint32_t t1 = hh + S1 + ch + K[i] + w[i];
        uint32_t S0 = ROR(a, 2) ^ ROR(a, 13) ^ ROR(a, 22);
        uint32_t mj = (a & b) ^ (a & c) ^ (b & c);
        uint32_t t2 = S0 + mj;
        hh = g, g = f, f = e, e = d + t1, d = c, c = b, b = a, a = t1 + t2;
    }
    h[0] += a, h[1] += b, h[2] += c, h[3] += d, h[4] += e, h[5] += f, h[6] += g, h[7] += hh;
}

void pool_sha_init(pool_sha_ctx *c)
{
    static const uint32_t iv[8] = { 0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
                                    0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19 };
    memcpy(c->h, iv, sizeof iv);
    c->blen = 0;
    c->total = 0;
}

void pool_sha_update(pool_sha_ctx *c, const void *data, size_t n)
{
    const unsigned char *p = data;
    c->total += n;
    if (c->blen) {
        size_t take = 64 - c->blen < n ? 64 - c->blen : n;
        memcpy(c->buf + c->blen, p, take);
        c->blen += take;
        p += take;
        n -= take;
        if (c->blen == 64) {
            sha_block(c->h, c->buf);
            c->blen = 0;
        }
    }
    while (n >= 64) {
        sha_block(c->h, p);
        p += 64;
        n -= 64;
    }
    if (n) {
        memcpy(c->buf, p, n);
        c->blen = n;
    }
}

void pool_sha_final(pool_sha_ctx *c, unsigned char out[32])
{
    unsigned char tail[128];
    size_t rest = c->blen;
    memset(tail, 0, sizeof tail);
    memcpy(tail, c->buf, rest);
    tail[rest] = 0x80;
    size_t tl = rest + 1 + 8 <= 64 ? 64 : 128;
    uint64_t bits = c->total * 8;
    for (int i = 0; i < 8; i++) tail[tl - 1 - i] = (unsigned char)(bits >> (8 * i));
    sha_block(c->h, tail);
    if (tl == 128) sha_block(c->h, tail + 64);
    for (int i = 0; i < 8; i++) {
        out[4 * i] = (unsigned char)(c->h[i] >> 24);
        out[4 * i + 1] = (unsigned char)(c->h[i] >> 16);
        out[4 * i + 2] = (unsigned char)(c->h[i] >> 8);
        out[4 * i + 3] = (unsigned char)c->h[i];
    }
}

void pool_sha256(const void *data, size_t n, unsigned char out[32])
{
    pool_sha_ctx c;
    pool_sha_init(&c);
    pool_sha_update(&c, data, n);
    pool_sha_final(&c, out);
}

int pool_sha256_fd(int fd, char hex[65], long long *size)
{
    static const char hx[] = "0123456789abcdef";
    unsigned char buf[65536], sum[32];
    pool_sha_ctx c;
    long long total = 0;
    off_t off = 0;
    pool_sha_init(&c);
    for (;;) {
        ssize_t r = pread(fd, buf, sizeof buf, off);
        if (r < 0) {
            if (errno == EINTR) continue;
            return -1;
        }
        if (r == 0) break;
        pool_sha_update(&c, buf, (size_t)r);
        off += r;
        total += r;
    }
    pool_sha_final(&c, sum);
    for (int i = 0; i < 32; i++) {
        hex[2 * i] = hx[sum[i] >> 4];
        hex[2 * i + 1] = hx[sum[i] & 15];
    }
    hex[64] = '\0';
    if (size) *size = total;
    return 0;
}

uint64_t pool_spread_score(const char *key, const char *dir_id)
{
    size_t kl = strlen(key), dl = strlen(dir_id);
    unsigned char *buf = malloc(kl + 1 + dl), sum[32];
    uint64_t v = 0;
    if (!buf) return 0;
    memcpy(buf, key, kl);
    buf[kl] = 0;
    memcpy(buf + kl + 1, dir_id, dl);
    pool_sha256(buf, kl + 1 + dl, sum);
    free(buf);
    for (int i = 0; i < 8; i++) v = v << 8 | sum[i];
    return v;
}

long long pool_now(void) { return (long long)time(NULL); }

/* ---------------- files ---------------- */

int pool_atomic_write(const char *path, const char *data, size_t n, int *replaced)
{
    char dir[4096], tmp[4200];
    const char *slash = strrchr(path, '/');
    int fd = -1, e;
    if (replaced) *replaced = 0;
    if (!slash || (size_t)(slash - path) >= sizeof dir) {
        errno = EINVAL;
        return -1;
    }
    memcpy(dir, path, (size_t)(slash - path));
    dir[slash - path] = '\0';
    if (!dir[0]) strcpy(dir, "/");
    snprintf(tmp, sizeof tmp, "%s/.tmp-XXXXXX", dir);
    if ((fd = mkostemp(tmp, O_CLOEXEC)) < 0) return -1;
    if (fchmod(fd, 0600) != 0) goto fail;
    for (size_t off = 0; off < n;) {
        ssize_t w = write(fd, data + off, n - off);
        if (w < 0) {
            if (errno == EINTR) continue;
            goto fail;
        }
        off += (size_t)w;
    }
    if (fsync(fd) != 0) goto fail;
    if (close(fd) != 0) {
        fd = -1;
        goto fail;
    }
    fd = -1;
    if (rename(tmp, path) != 0) goto fail;
    int dfd = open(dir, O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    if (dfd < 0 || fsync(dfd) != 0) {
        e = errno;
        if (dfd >= 0) close(dfd);
        if (replaced) *replaced = 1;
        errno = e;
        return -1;
    }
    close(dfd);
    return 0;
fail:
    e = errno;
    if (fd >= 0) close(fd);
    unlink(tmp);
    errno = e;
    return -1;
}

int pool_read_file(const char *path, size_t max, char **out, size_t *len)
{
    int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
    struct stat st;
    char *buf = NULL;
    size_t got = 0;
    if (fd < 0) return -1;
    if (fstat(fd, &st) != 0) goto fail;
    if (!S_ISREG(st.st_mode)) {
        errno = EINVAL;
        goto fail;
    }
    if ((unsigned long long)st.st_size > max) {
        errno = EFBIG;
        goto fail;
    }
    if (!(buf = malloc((size_t)st.st_size + 1))) goto fail;
    for (;;) {
        if (got > (size_t)st.st_size) break;
        ssize_t r = read(fd, buf + got, (size_t)st.st_size + 1 - got);
        if (r < 0) {
            if (errno == EINTR) continue;
            goto fail;
        }
        if (r == 0) break;
        got += (size_t)r;
        if (got > (size_t)st.st_size) {
            errno = EAGAIN; /* the file grew while it was read */
            goto fail;
        }
    }
    close(fd);
    buf[got] = '\0';
    *out = buf;
    *len = got;
    return 0;
fail: {
    int e = errno;
    free(buf);
    close(fd);
    errno = e;
    return -1;
}
}

void pool_log(const char *level, const char *fmt, ...)
{
    char line[2048];
    va_list ap;
    va_start(ap, fmt);
    vsnprintf(line, sizeof line, fmt, ap);
    va_end(ap);
    fprintf(stderr, "%s okdisk.pools: %s\n", level, line);
}

int pool_cpy(char *dst, size_t cap, const char *src)
{
    size_t n = strlen(src);
    if (!cap) return -1;
    if (n >= cap) {
        memcpy(dst, src, cap - 1);
        dst[cap - 1] = '\0';
        return -1;
    }
    memcpy(dst, src, n + 1);
    return 0;
}
