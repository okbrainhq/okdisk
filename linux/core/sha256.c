/* sha256.c - portable FIPS 180-4 SHA-256 (no external dependency). */
#include "okd.h"
#include <string.h>

#if defined(__APPLE__) && defined(__aarch64__) && defined(__ARM_FEATURE_SHA2) && !defined(OKD_PORTABLE_SHA)
#include <arm_neon.h>
#define OKD_ARM_SHA2 1
#elif defined(__x86_64__) && !defined(OKD_PORTABLE_SHA) && \
    ((defined(__clang__) && __clang_major__ >= 7) || __GNUC__ >= 6)
#include <cpuid.h>
#include <immintrin.h>
#include <stdatomic.h>
#define OKD_SHA_NI 1
#endif

static const uint32_t K[64] = {
    0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
    0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
    0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
    0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
    0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
    0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
    0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
    0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2};

#ifdef OKD_ARM_SHA2
static void blocks(okd_sha *s, const unsigned char *p, size_t count) {
    uint32x4_t abcd = vld1q_u32(s->h), efgh = vld1q_u32(s->h + 4);
    for (; count; count--, p += 64) {
        uint32x4_t saved_abcd = abcd, saved_efgh = efgh;
        uint32x4_t w[4];
        for (int i = 0; i < 4; i++)
            w[i] = vreinterpretq_u32_u8(vrev32q_u8(vld1q_u8(p + 16 * i)));
        /* Unroll to keep the rotating 16-word schedule in registers. */
#ifdef __clang__
#pragma clang loop unroll(full)
#endif
        for (int i = 0; i < 16; i++) {
            int j = i & 3;
            if (i >= 4) {
                uint32x4_t next = vsha256su0q_u32(w[j], w[(j + 1) & 3]);
                w[j] = vsha256su1q_u32(next, w[(j + 2) & 3], w[(j + 3) & 3]);
            }
            uint32x4_t wk = vaddq_u32(w[j], vld1q_u32(K + 4 * i));
            /* Both instructions consume the same pre-round ABCD. */
            uint32x4_t prev = abcd;
            abcd = vsha256hq_u32(abcd, efgh, wk);
            efgh = vsha256h2q_u32(efgh, prev, wk);
        }
        abcd = vaddq_u32(abcd, saved_abcd);
        efgh = vaddq_u32(efgh, saved_efgh);
    }
    vst1q_u32(s->h, abcd);
    vst1q_u32(s->h + 4, efgh);
}
#else
#define ROR(x, n) (((x) >> (n)) | ((x) << (32 - (n))))

static void portable_block(okd_sha *s, const unsigned char *p) {
    uint32_t w[64], a, b, c, d, e, f, g, h;
    for (int i = 0; i < 16; i++)
        w[i] = (uint32_t)p[4 * i] << 24 | (uint32_t)p[4 * i + 1] << 16 | (uint32_t)p[4 * i + 2] << 8 |
               (uint32_t)p[4 * i + 3];
    for (int i = 16; i < 64; i++) {
        uint32_t s0 = ROR(w[i - 15], 7) ^ ROR(w[i - 15], 18) ^ (w[i - 15] >> 3);
        uint32_t s1 = ROR(w[i - 2], 17) ^ ROR(w[i - 2], 19) ^ (w[i - 2] >> 10);
        w[i] = w[i - 16] + s0 + w[i - 7] + s1;
    }
    a = s->h[0]; b = s->h[1]; c = s->h[2]; d = s->h[3];
    e = s->h[4]; f = s->h[5]; g = s->h[6]; h = s->h[7];
    for (int i = 0; i < 64; i++) {
        uint32_t S1 = ROR(e, 6) ^ ROR(e, 11) ^ ROR(e, 25);
        uint32_t ch = (e & f) ^ (~e & g);
        uint32_t t1 = h + S1 + ch + K[i] + w[i];
        uint32_t S0 = ROR(a, 2) ^ ROR(a, 13) ^ ROR(a, 22);
        uint32_t mj = (a & b) ^ (a & c) ^ (b & c);
        uint32_t t2 = S0 + mj;
        h = g; g = f; f = e; e = d + t1; d = c; c = b; b = a; a = t1 + t2;
    }
    s->h[0] += a; s->h[1] += b; s->h[2] += c; s->h[3] += d;
    s->h[4] += e; s->h[5] += f; s->h[6] += g; s->h[7] += h;
}

#ifdef OKD_SHA_NI
/* Accelerate only full-block compression, keeping the state and padding
 * identical. Never require -march=native for packaged binaries. */
static int have_sha_ni(void) {
    static atomic_int cached; /* 0 unknown, 1 yes, -1 no; no other data published */
    int result = atomic_load_explicit(&cached, memory_order_relaxed);
    if (!result) {
        unsigned a, b, c, d;
        int supported = __get_cpuid(1, &a, &b, &c, &d) && (c & bit_SSSE3) &&
                        __get_cpuid_count(7, 0, &a, &b, &c, &d) && (b & (1u << 29));
        result = supported ? 1 : -1;
        atomic_store_explicit(&cached, result, memory_order_relaxed);
    }
    return result > 0;
}

__attribute__((target("sha,ssse3")))
static void sha_ni_blocks(okd_sha *s, const unsigned char *p, size_t count) {
    const __m128i swap = _mm_setr_epi8(3,2,1,0, 7,6,5,4, 11,10,9,8, 15,14,13,12);
    /* SHA256RNDS2 uses ABEF and CDGH (most significant lane first). */
    __m128i abcd = _mm_shuffle_epi32(_mm_loadu_si128((const __m128i *)s->h), 0x1b);
    __m128i efgh = _mm_shuffle_epi32(_mm_loadu_si128((const __m128i *)(s->h + 4)), 0x1b);
    __m128i abef = _mm_unpackhi_epi64(efgh, abcd);
    __m128i cdgh = _mm_unpacklo_epi64(efgh, abcd);
    for (; count; count--, p += 64) {
        __m128i saved_abef = abef, saved_cdgh = cdgh;
        __m128i w[4];
        for (int i = 0; i < 4; i++)
            w[i] = _mm_shuffle_epi8(_mm_loadu_si128((const __m128i *)(p + i * 16)), swap);
        for (int i = 0; i < 16; i++) {
            int j = i & 3;
            if (i >= 4) {
                /* Roll the 16-word schedule four words at a time. ALIGNR
                 * supplies W[t-7..t-4] between the two SHA instructions. */
                __m128i last = w[(j + 3) & 3];
                __m128i next = _mm_sha256msg1_epu32(w[j], w[(j + 1) & 3]);
                next = _mm_add_epi32(next, _mm_alignr_epi8(last, w[(j + 2) & 3], 4));
                w[j] = _mm_sha256msg2_epu32(next, last);
            }
            __m128i wk = _mm_add_epi32(w[j], _mm_loadu_si128((const __m128i *)(K + 4 * i)));
            cdgh = _mm_sha256rnds2_epu32(cdgh, abef, wk);
            abef = _mm_sha256rnds2_epu32(abef, cdgh, _mm_srli_si128(wk, 8));
        }
        abef = _mm_add_epi32(abef, saved_abef);
        cdgh = _mm_add_epi32(cdgh, saved_cdgh);
    }
    abcd = _mm_unpackhi_epi64(cdgh, abef);
    efgh = _mm_unpacklo_epi64(cdgh, abef);
    _mm_storeu_si128((__m128i *)s->h, _mm_shuffle_epi32(abcd, 0x1b));
    _mm_storeu_si128((__m128i *)(s->h + 4), _mm_shuffle_epi32(efgh, 0x1b));
}
#endif

static void blocks(okd_sha *s, const unsigned char *p, size_t count) {
#ifdef OKD_SHA_NI
    if (have_sha_ni()) {
        sha_ni_blocks(s, p, count);
        return;
    }
#endif
    for (; count; count--, p += 64) portable_block(s, p);
}
#endif /* OKD_ARM_SHA2 */

void sha_init(okd_sha *s) {
    static const uint32_t iv[8] = {0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
                                   0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19};
    memcpy(s->h, iv, sizeof iv);
    s->len = 0;
    s->used = 0;
}

void sha_update(okd_sha *s, const void *d, size_t n) {
    const unsigned char *p = d;
    s->len += n;
    if (s->used) {
        size_t take = 64 - s->used;
        if (take > n) take = n;
        memcpy(s->buf + s->used, p, take);
        s->used += take; p += take; n -= take;
        if (s->used == 64) { blocks(s, s->buf, 1); s->used = 0; }
    }
    if (n >= 64) {
        blocks(s, p, n / 64);
        p += n - n % 64;
        n %= 64;
    }
    if (n) { memcpy(s->buf, p, n); s->used = n; }
}

void sha_final(okd_sha *s, unsigned char out[32]) {
    uint64_t bits = s->len * 8;
    /* One padding update per digest, including short proof rows and Merkle nodes. */
    static const unsigned char pad[64] = {0x80};
    unsigned char lenb[8];
    sha_update(s, pad, (s->used < 56 ? 56 : 120) - s->used);
    for (int i = 0; i < 8; i++) lenb[i] = (unsigned char)(bits >> (56 - 8 * i));
    sha_update(s, lenb, 8);
    for (int i = 0; i < 8; i++)
        for (int j = 0; j < 4; j++) out[i * 4 + j] = (unsigned char)(s->h[i] >> (24 - 8 * j));
}

void sha_final_hex(okd_sha *s, char out[OKD_SHA_HEX + 1]) {
    unsigned char digest[32];
    sha_final(s, digest);
    static const char hx[] = "0123456789abcdef";
    for (int i = 0; i < 32; i++) {
        out[i * 2] = hx[digest[i] >> 4];
        out[i * 2 + 1] = hx[digest[i] & 15];
    }
    out[OKD_SHA_HEX] = 0;
}

void sha_hex(const void *d, size_t n, char out[OKD_SHA_HEX + 1]) {
    okd_sha s;
    sha_init(&s);
    sha_update(&s, d, n);
    sha_final_hex(&s, out);
}
