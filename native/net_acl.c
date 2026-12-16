/* net_acl.c - Go netip literals and the WebDAV ACL of linux/dav/acl.go (see net_acl.h). */
#include "net_acl.h"

#include "net_json.h"

#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

struct net_acl {
    size_t n;
    struct crule {
        net_acl_rule raw;
        int any_client, any_dir;
        net_prefix prefix;
        net_access level;
    } *rules;
    char (*dirs)[33]; /* specific directories in first-seen order */
    size_t ndirs;
    int has_write;
};

/* ---- IP literals (net/netip) ----------------------------------------------------------------- */

static int parse_v4_fields(const char *s, size_t len, unsigned char f[4])
{
    int val = 0, pos = 0, dig = 0;
    for (size_t i = 0; i < len; i++) {
        char c = s[i];
        if (c >= '0' && c <= '9') {
            if (dig == 1 && val == 0) return -1; /* leading zero */
            val = val * 10 + (c - '0');
            dig++;
            if (val > 255) return -1;
        } else if (c == '.') {
            if (i == 0 || i == len - 1 || s[i - 1] == '.') return -1;
            if (pos == 3) return -1;
            f[pos++] = (unsigned char)val;
            val = 0;
            dig = 0;
        } else {
            return -1;
        }
    }
    if (pos < 3) return -1;
    f[3] = (unsigned char)val;
    return 0;
}

static int parse_v6(const char *in, size_t inlen, net_ip *out)
{
    const char *s = in;
    size_t len = inlen, zlen = 0;
    const char *zone = memchr(in, '%', inlen);
    memset(out, 0, sizeof *out);
    if (zone) {
        len = (size_t)(zone - in);
        zone++;
        zlen = inlen - len - 1;
        if (zlen == 0 || zlen > NET_ZONE_MAX || memchr(zone, 0, zlen)) return -1;
    }
    unsigned char ip[16] = {0};
    int ellipsis = -1, i = 0;
    if (len >= 2 && s[0] == ':' && s[1] == ':') {
        ellipsis = 0;
        s += 2;
        len -= 2;
        if (len == 0) goto done;
    }
    while (i < 16) {
        size_t off = 0;
        uint32_t acc = 0;
        for (; off < len; off++) {
            char c = s[off];
            if (c >= '0' && c <= '9') acc = (acc << 4) + (uint32_t)(c - '0');
            else if (c >= 'a' && c <= 'f') acc = (acc << 4) + (uint32_t)(c - 'a' + 10);
            else if (c >= 'A' && c <= 'F') acc = (acc << 4) + (uint32_t)(c - 'A' + 10);
            else break;
            if (off > 3 || acc > 0xffff) return -1;
        }
        if (off == 0) return -1;
        if (off < len && s[off] == '.') {
            if (ellipsis < 0 && i != 12) return -1;
            if (i + 4 > 16) return -1;
            if (parse_v4_fields(s, len, ip + i) != 0) return -1;
            len = 0;
            i += 4;
            break;
        }
        ip[i] = (unsigned char)(acc >> 8);
        ip[i + 1] = (unsigned char)acc;
        i += 2;
        s += off;
        len -= off;
        if (len == 0) break;
        if (s[0] != ':' || len == 1) return -1;
        s++;
        len--;
        if (s[0] == ':') {
            if (ellipsis >= 0) return -1;
            ellipsis = i;
            s++;
            len--;
            if (len == 0) break;
        }
    }
    if (len != 0) return -1;
    if (i < 16) {
        if (ellipsis < 0) return -1;
        int n = 16 - i;
        for (int j = i - 1; j >= ellipsis; j--) ip[j + n] = ip[j];
        memset(ip + ellipsis, 0, (size_t)n);
    } else if (ellipsis >= 0) {
        return -1; /* "::" must stand for at least one zero field */
    }
    memcpy(out->a, ip, 16);
done:
    out->valid = 1;
    out->is4 = 0;
    if (zone) {
        memcpy(out->zone, zone, zlen);
        out->zone[zlen] = 0;
    }
    return 0;
}

int net_ip_parse(const char *s, size_t len, net_ip *out)
{
    memset(out, 0, sizeof *out);
    for (size_t i = 0; i < len; i++) {
        if (s[i] == '.') {
            unsigned char f[4];
            if (parse_v4_fields(s, len, f) != 0) return -1;
            out->valid = 1;
            out->is4 = 1;
            memcpy(out->a + 12, f, 4);
            return 0;
        }
        if (s[i] == ':') return parse_v6(s, len, out) == 0 ? 0 : (memset(out, 0, sizeof *out), -1);
        if (s[i] == '%') return -1;
    }
    return -1;
}

int net_ip_is_4in6(const net_ip *ip)
{
    static const unsigned char pre[12] = {0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff};
    return ip->valid && !ip->is4 && !memcmp(ip->a, pre, 12);
}

net_ip net_ip_unmap(net_ip ip)
{
    if (net_ip_is_4in6(&ip)) {
        ip.is4 = 1;
        memset(ip.a, 0, 12);
        ip.zone[0] = 0;
    }
    return ip;
}

int net_ip_is_loopback(const net_ip *ip)
{
    static const unsigned char lo6[16] = {0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1};
    if (!ip->valid) return 0;
    return ip->is4 ? ip->a[12] == 127 : !memcmp(ip->a, lo6, 16);
}

int net_ip_is_unspecified(const net_ip *ip)
{
    static const unsigned char z[16] = {0};
    if (!ip->valid) return 0;
    return ip->is4 ? !memcmp(ip->a + 12, z, 4) : !memcmp(ip->a, z, 16);
}

void net_ip_format(const net_ip *ip, char out[NET_IP_TEXT])
{
    if (!ip->valid) {
        snprintf(out, NET_IP_TEXT, "invalid IP");
        return;
    }
    const unsigned char *a = ip->a;
    if (ip->is4) {
        snprintf(out, NET_IP_TEXT, "%u.%u.%u.%u", a[12], a[13], a[14], a[15]);
        return;
    }
    size_t n = 0;
    if (net_ip_is_4in6(ip)) {
        n = (size_t)snprintf(out, NET_IP_TEXT, "::ffff:%u.%u.%u.%u", a[12], a[13], a[14], a[15]);
    } else {
        int zs = 255, ze = 255;
        for (int i = 0; i < 8; i++) {
            int j = i;
            while (j < 8 && a[2 * j] == 0 && a[2 * j + 1] == 0) j++;
            if (j - i >= 2 && j - i > ze - zs) {
                zs = i;
                ze = j;
            }
        }
        for (int i = 0; i < 8; i++) {
            if (i == zs) {
                out[n++] = ':';
                out[n++] = ':';
                i = ze;
                if (i >= 8) break;
            } else if (i > 0) {
                out[n++] = ':';
            }
            n += (size_t)snprintf(out + n, NET_IP_TEXT - n, "%x", (unsigned)(a[2 * i] << 8 | a[2 * i + 1]));
        }
        out[n] = 0;
    }
    if (ip->zone[0]) snprintf(out + n, NET_IP_TEXT - n, "%%%s", ip->zone);
}

int net_prefix_parse(const char *s, size_t len, net_prefix *out)
{
    memset(out, 0, sizeof *out);
    size_t i = len;
    while (i > 0 && s[i - 1] != '/') i--;
    if (i == 0) return -1;
    i--; /* s[i] == '/' */
    net_ip ip;
    if (net_ip_parse(s, i, &ip) != 0) return -1;
    if (!ip.is4 && ip.zone[0]) return -1;
    const char *b = s + i + 1;
    size_t bl = len - i - 1;
    if (bl > 1 && (b[0] < '1' || b[0] > '9')) return -1;
    if (bl == 0 || bl > 3) return -1; /* Atoi: digits only here (sign refused above), <= 128 */
    int bits = 0;
    for (size_t k = 0; k < bl; k++) {
        if (b[k] < '0' || b[k] > '9') return -1;
        bits = bits * 10 + (b[k] - '0');
    }
    if (bits > (ip.is4 ? 32 : 128)) return -1;
    out->ip = ip;
    out->bits = bits;
    return 0;
}

void net_prefix_mask(net_prefix *p)
{
    int off = p->ip.is4 ? 12 : 0, bits = p->bits;
    for (int k = off; k < 16; k++) {
        int keep = bits >= 8 ? 8 : bits < 0 ? 0 : bits;
        p->ip.a[k] &= (unsigned char)(0xff00u >> keep);
        bits -= 8;
    }
}

int net_prefix_contains(const net_prefix *p, const net_ip *ip)
{
    if (!ip->valid || !p->ip.valid || ip->is4 != p->ip.is4) return 0;
    if (strcmp(ip->zone, p->ip.zone) != 0) return 0; /* Go: ip.z != p.ip.z (zones differ) */
    int off = ip->is4 ? 12 : 0, bits = p->bits;
    for (int k = off; k < 16 && bits > 0; k++, bits -= 8) {
        unsigned char m = (unsigned char)(0xff00u >> (bits >= 8 ? 8 : bits));
        if ((ip->a[k] & m) != (p->ip.a[k] & m)) return 0;
    }
    return 1;
}

/* ---- strings ------------------------------------------------------------------------------------ */

static int go_space(long r)
{
    switch (r) {
    case '\t': case '\n': case '\v': case '\f': case '\r': case ' ': case 0x85: case 0xa0: case 0x1680:
    case 0x2028: case 0x2029: case 0x202f: case 0x205f: case 0x3000:
        return 1;
    }
    return r >= 0x2000 && r <= 0x200a;
}

/* Last rune of s[0..len): its start in *start; -1 when the tail is not valid UTF-8. */
static long utf8_last(const unsigned char *s, size_t len, size_t *start)
{
    size_t b = len - 1, lim = len >= 4 ? len - 4 : 0;
    while (b > lim && (s[b] & 0xc0) == 0x80) b--;
    size_t n;
    long r = net_utf8_rune(s + b, len - b, &n);
    if (r < 0 || b + n != len) {
        *start = len - 1;
        return -1;
    }
    *start = b;
    return r;
}

const char *net_trim_space(const char *s, size_t len, size_t *out_len)
{
    const unsigned char *u = (const unsigned char *)s;
    size_t a = 0, e = len, n;
    while (a < e) {
        long r = net_utf8_rune(u + a, e - a, &n);
        if (r < 0 || !go_space(r)) break;
        a += n;
    }
    while (e > a) {
        size_t st;
        long r = utf8_last(u + a, e - a, &st);
        if (r < 0 || !go_space(r)) break;
        e = a + st;
    }
    *out_len = e - a;
    return s + a;
}

int net_is_dir_id(const char *s, size_t len)
{
    if (len != 32) return 0;
    for (size_t i = 0; i < 32; i++)
        if (!((s[i] >= '0' && s[i] <= '9') || (s[i] >= 'a' && s[i] <= 'f'))) return 0;
    return 1;
}

/* ---- ACL ------------------------------------------------------------------------------------- */

void net_acl_free(net_acl *a)
{
    if (!a) return;
    for (size_t i = 0; i < a->n; i++) free(a->rules[i].raw.note);
    free(a->rules);
    free(a->dirs);
    free(a);
}

#define FAIL(...) do { snprintf(err, errcap, __VA_ARGS__); net_acl_free(a); return -1; } while (0)

int net_acl_parse(const net_acl_input *in, size_t n, net_acl **out, char *err, size_t errcap)
{
    *out = NULL;
    if (errcap) err[0] = 0;
    if (n == 0) return 0;
    net_acl *a = NULL;
    if (n > NET_ACL_MAX_RULES) FAIL("too many ACL rules (max %d)", NET_ACL_MAX_RULES);
    a = calloc(1, sizeof *a);
    if (!a || !(a->rules = calloc(n, sizeof *a->rules)) || !(a->dirs = calloc(n, sizeof *a->dirs))) FAIL("out of memory");
    for (size_t i = 0; i < n; i++) {
        size_t idx = i + 1, cl, dl, al, nl;
        struct crule *cr = &a->rules[a->n];
        const char *client = net_trim_space(in[i].client ? in[i].client : "", in[i].client ? in[i].client_len : 0, &cl);
        if (cl == 0) FAIL("ACL rule %zu: client is required (use '*' or an IP/CIDR)", idx);
        char q[600];
        if (cl == 1 && client[0] == '*') {
            cr->any_client = 1;
            strcpy(cr->raw.client, "*");
        } else if (memchr(client, '/', cl)) {
            net_prefix p;
            if (net_prefix_parse(client, cl, &p) != 0) {
                net_go_quote_to(q, sizeof q, client, cl);
                FAIL("ACL rule %zu: invalid CIDR %s", idx, q);
            }
            if (net_ip_is_4in6(&p.ip)) {
                net_go_quote_to(q, sizeof q, client, cl);
                FAIL("ACL rule %zu: use IPv4 CIDR notation instead of %s", idx, q);
            }
            net_prefix_mask(&p);
            cr->prefix = p;
            char t[NET_IP_TEXT];
            net_ip_format(&p.ip, t);
            snprintf(cr->raw.client, sizeof cr->raw.client, "%s/%d", t, p.bits);
        } else {
            net_ip ip;
            if (net_ip_parse(client, cl, &ip) != 0) {
                net_go_quote_to(q, sizeof q, client, cl);
                FAIL("ACL rule %zu: invalid IP address %s", idx, q);
            }
            if (!ip.is4 && ip.zone[0]) {
                net_go_quote_to(q, sizeof q, client, cl);
                FAIL("ACL rule %zu: IPv6 zone is not allowed in %s", idx, q);
            }
            ip = net_ip_unmap(ip);
            cr->prefix.ip = ip;
            cr->prefix.bits = ip.is4 ? 32 : 128;
            net_ip_format(&ip, cr->raw.client);
        }

        const char *dir = net_trim_space(in[i].dir ? in[i].dir : "", in[i].dir ? in[i].dir_len : 0, &dl);
        if (dl == 0) FAIL("ACL rule %zu: directory is required (use '*' or a directory id)", idx);
        if (dl == 1 && dir[0] == '*') {
            cr->any_dir = 1;
            strcpy(cr->raw.dir, "*");
        } else {
            if (!net_is_dir_id(dir, dl)) FAIL("ACL rule %zu: directory must be '*' or a 32-character lowercase hex id", idx);
            memcpy(cr->raw.dir, dir, 32);
            cr->raw.dir[32] = 0;
            size_t k = 0;
            while (k < a->ndirs && strcmp(a->dirs[k], cr->raw.dir)) k++;
            if (k == a->ndirs) memcpy(a->dirs[a->ndirs++], cr->raw.dir, 33);
        }

        const char *acc = net_trim_space(in[i].access ? in[i].access : "", in[i].access ? in[i].access_len : 0, &al);
        char low[5] = {0};
        if (al <= 4)
            for (size_t k = 0; k < al; k++) low[k] = (char)(acc[k] >= 'A' && acc[k] <= 'Z' ? acc[k] + 32 : acc[k]);
        if (al <= 4 && !memchr(acc, 0, al) && !strcmp(low, "none")) cr->level = NET_NONE;
        else if (al <= 4 && !memchr(acc, 0, al) && !strcmp(low, "ro")) cr->level = NET_RO;
        else if (al <= 4 && !memchr(acc, 0, al) && !strcmp(low, "rw")) cr->level = NET_RW;
        else FAIL("ACL rule %zu: access must be 'none', 'ro', or 'rw'", idx);
        strcpy(cr->raw.access, low);

        const char *note = net_trim_space(in[i].note ? in[i].note : "", in[i].note ? in[i].note_len : 0, &nl);
        if (nl) {
            size_t runes = 0, k = 0, used;
            int bad = 0;
            while (k < nl) {
                if (net_utf8_rune((const unsigned char *)note + k, nl - k, &used) < 0) bad = 1;
                k += used;
                runes++;
            }
            if (bad || runes > NET_ACL_MAX_NOTE_RUNES)
                FAIL("ACL rule %zu: note must be valid UTF-8 and at most %d characters", idx, NET_ACL_MAX_NOTE_RUNES);
            for (k = 0; k < nl; k++)
                if ((unsigned char)note[k] < 32 || note[k] == 127) FAIL("ACL rule %zu: note must not contain control characters", idx);
        }
        if (!(cr->raw.note = malloc(nl + 1))) FAIL("out of memory");
        memcpy(cr->raw.note, note, nl);
        cr->raw.note[nl] = 0;
        a->n++;
    }
    for (size_t k = a->n; k-- > 0;) {
        if (a->rules[k].level == NET_RW) {
            a->has_write = 1;
            break;
        }
        if (a->rules[k].any_client && a->rules[k].any_dir) break; /* a catch-all overrides all above */
    }
    *out = a;
    return 0;
}
#undef FAIL

size_t net_acl_len(const net_acl *a) { return a ? a->n : 0; }
const net_acl_rule *net_acl_rule_at(const net_acl *a, size_t i) { return a && i < a->n ? &a->rules[i].raw : NULL; }
int net_acl_has_any_write(const net_acl *a) { return a ? a->has_write : 0; }

int net_acl_equal(const net_acl *a, const net_acl *b)
{
    if (!a && !b) return 1;
    if (!a || !b || a->n != b->n) return 0;
    for (size_t i = 0; i < a->n; i++) {
        const net_acl_rule *x = &a->rules[i].raw, *y = &b->rules[i].raw;
        if (strcmp(x->client, y->client) || strcmp(x->dir, y->dir) || strcmp(x->access, y->access) ||
            strcmp(x->note, y->note))
            return 0;
    }
    return 1;
}

net_access net_acl_eval(const net_acl *a, const net_ip *ip_in, const char *dir)
{
    if (!a || !ip_in || !ip_in->valid) return NET_NONE;
    net_ip ip = net_ip_unmap(*ip_in);
    int def = !dir || !strcmp(dir, "*");
    net_access level = NET_NONE;
    for (size_t i = 0; i < a->n; i++) {
        const struct crule *cr = &a->rules[i];
        if (!cr->any_client && !net_prefix_contains(&cr->prefix, &ip)) continue;
        if (!cr->any_dir && (def || strcmp(cr->raw.dir, dir))) continue;
        level = cr->level;
    }
    return level;
}

int net_acl_may_access_any(const net_acl *a, const net_ip *ip)
{
    if (!a) return 1;
    if (!ip || !ip->valid) return 0;
    if (net_acl_eval(a, ip, "*") >= NET_RO) return 1;
    for (size_t k = 0; k < a->ndirs; k++)
        if (net_acl_eval(a, ip, a->dirs[k]) >= NET_RO) return 1;
    return 0;
}

void net_acl_root_summary(const net_acl *a, const net_ip *ip, const char (*ids)[33], size_t n, int *can_read,
                          int *can_write)
{
    *can_read = *can_write = 0;
    if (!a || !ip || !ip->valid) return;
    net_access def = net_acl_eval(a, ip, "*");
    if (def >= NET_RO) *can_read = 1;
    if (def == NET_RW) *can_write = 1;
    for (size_t k = 0; k < n; k++) {
        net_access l = net_acl_eval(a, ip, ids[k]);
        if (l >= NET_RO) *can_read = 1;
        if (l == NET_RW) *can_write = 1;
    }
}
