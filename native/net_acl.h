/* net_acl.h - IP literals and the ordered WebDAV access rules of linux/dav/acl.go (Go netip and
 * dav.ParseACL / Eval / MayAccessAny / RootSummary), for the network share of okdisk-native.
 *
 * Pure functions on caller-owned memory: no globals, no I/O, thread-safe. A compiled list is
 * immutable once net_acl_parse returned it; share it between threads freely. */
#ifndef OKDISK_NATIVE_NET_ACL_H
#define OKDISK_NATIVE_NET_ACL_H

#include <stddef.h>

#define NET_ACL_MAX_RULES 256      /* dav.MaxACLRules */
#define NET_ACL_MAX_NOTE_RUNES 120 /* dav.MaxACLNoteRune */
#define NET_IP_TEXT 64             /* an address text with a short zone, NUL included */
#define NET_ZONE_MAX 15

/* Access levels (dav.AccessLevel): ordered, so "at least read" is level >= NET_RO. */
typedef enum { NET_NONE = 0, NET_RO = 1, NET_RW = 2 } net_access;

/* An IP address as Go's netip.Addr: v4 (4 bytes in a[12..15]) or v6 (16 bytes), plus a zone for v6. */
typedef struct net_ip {
    int valid;
    int is4;            /* 1 = IPv4 (z4); 0 = IPv6 (z6) */
    unsigned char a[16]; /* IPv4 in a[12..15], a[0..11] = 0 */
    char zone[NET_ZONE_MAX + 1];
} net_ip;

/* netip.ParseAddr: dotted IPv4 without leading zeros, or IPv6 (embedded IPv4 allowed) with an
 * optional non-empty "%zone". 0 = ok, -1 = not an IP literal. s[0..len) may contain NUL (refused). */
int net_ip_parse(const char *s, size_t len, net_ip *out);
/* Addr.Unmap: ::ffff:a.b.c.d becomes the IPv4 a.b.c.d (zone dropped); everything else unchanged. */
net_ip net_ip_unmap(net_ip ip);
/* Addr.String (RFC 5952 as Go writes it; Is4In6 as ::ffff:a.b.c.d; "%zone" appended). */
void net_ip_format(const net_ip *ip, char out[NET_IP_TEXT]);
int net_ip_is_loopback(const net_ip *ip);    /* 127.0.0.0/8, ::1 (callers unmap first, as Go) */
int net_ip_is_unspecified(const net_ip *ip); /* 0.0.0.0, :: */
int net_ip_is_4in6(const net_ip *ip);

/* netip.Prefix after Masked(). */
typedef struct net_prefix {
    net_ip ip;
    int bits;
} net_prefix;
/* netip.ParsePrefix: ADDR/BITS, no zone, BITS decimal without sign or leading zero, within the
 * family's width. 0 or -1. */
int net_prefix_parse(const char *s, size_t len, net_prefix *out);
void net_prefix_mask(net_prefix *p);
int net_prefix_contains(const net_prefix *p, const net_ip *ip);

/* One rule as stored and shown (canonical after parsing). */
typedef struct net_acl_rule {
    char client[NET_IP_TEXT + 8]; /* "*", an address or ADDR/BITS */
    char dir[33];                 /* "*" or a 32-character lowercase hex directory or pool id */
    char access[5];               /* "none", "ro" or "rw" */
    char *note;                   /* "" when none (owned by the list) */
} net_acl_rule;

typedef struct net_acl net_acl; /* compiled, immutable */

/* An input rule: strings exactly as received (may contain NUL; lengths given). NULL = absent. */
typedef struct net_acl_input {
    const char *client, *dir, *access, *note;
    size_t client_len, dir_len, access_len, note_len;
} net_acl_input;

/* dav.ParseACL. n == 0 gives *out = NULL (no ACL: the share falls back to its writable flag).
 * 0 = ok; -1 = invalid with Go's exact message in err (e.g. "ACL rule 2: invalid CIDR \"x\""),
 * or out of memory ("out of memory"). */
int net_acl_parse(const net_acl_input *in, size_t n, net_acl **out, char *err, size_t errcap);
void net_acl_free(net_acl *a);
size_t net_acl_len(const net_acl *a);                    /* 0 for NULL */
const net_acl_rule *net_acl_rule_at(const net_acl *a, size_t i);
int net_acl_has_any_write(const net_acl *a);             /* HasAnyWrite */
int net_acl_equal(const net_acl *a, const net_acl *b);   /* Equal (both NULL = equal) */

/* Eval: rules top to bottom, the last match wins, no match = NET_NONE. dir "*" asks for the
 * default (only "*" rules match). An invalid ip is NET_NONE. NULL acl = NET_NONE (as Go). */
net_access net_acl_eval(const net_acl *a, const net_ip *ip, const char *dir);
/* MayAccessAny: NULL acl = 1; else read on "*" or on any directory the rules name. */
int net_acl_may_access_any(const net_acl *a, const net_ip *ip);
/* RootSummary over the live top-level ids (32 hex + NUL each). NULL acl or invalid ip: 0, 0. */
void net_acl_root_summary(const net_acl *a, const net_ip *ip, const char (*ids)[33], size_t n, int *can_read,
                          int *can_write);

/* Go strings.TrimSpace on UTF-8 bytes (ASCII and Unicode White_Space). Returns the trimmed span. */
const char *net_trim_space(const char *s, size_t len, size_t *out_len);
/* 1 if s[0..len) is exactly 32 lowercase hex digits (dav.isHexLen(s, 32)). */
int net_is_dir_id(const char *s, size_t len);

#endif
