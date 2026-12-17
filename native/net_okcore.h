/* net_okcore.h - the OkCore 0.4.1 features the user/share listeners use. Private to net_service.c.
 *
 *   bind      every listener is an OkCore service listener (ok_config.service_listener =
 *             OK_SERVICE_FILES) bound explicitly to the configured numeric IPv4 address
 *             (ok_config.bind_ipv4, also for 127.0.0.1). Such an app gets every method through
 *             write_handler only (no routes, assets or fallback), the host checks only the syntax
 *             of Host/Origin (the app applies okdiskd's Host policy) and refuses any Origin or
 *             Sec-Fetch-* header itself (403). An address that is not on this host fails in bind
 *             (EADDRNOTAVAIL -> bind_failed); IPv6 cannot be bound (bind_ipv4 is IPv4 only).
 *   peer      ok_req_peer_ipv4(req): numeric IPv4 of the TCP peer from accept(2), never from a
 *             header; "" when unknown. Valid until the handler returns (workers get their own
 *             copy); net_service copies it into the per-request net_req. Without a peer an ACL
 *             never matches and a share with ACL rules refuses the request (403, as Go's
 *             remoteIP failure), the safe direction.
 *
 * Nothing here trusts a request header for the peer address. */
#ifndef OKDISK_NATIVE_NET_OKCORE_H
#define OKDISK_NATIVE_NET_OKCORE_H

#include "net_acl.h"

#include <errno.h>
#include <ok/ok.h>
#include <string.h>

#if OK_VERSION_MAJOR == 0 && (OK_VERSION_MINOR < 4 || (OK_VERSION_MINOR == 4 && OK_VERSION_PATCH < 1))
#error "the native listeners need OkCore 0.4.1 (ok_req_peer_ipv4, service_listener, bind_ipv4)"
#endif

/* Fill the bind fields. 0, or -1 with *why (static text) when host cannot be bound. host_text is
 * borrowed by ok_app_open only. */
static inline int net_ok_bind(ok_config *cfg, const char *host_text, const net_ip *ip, const char **why)
{
    if (!ip->valid || !ip->is4) {
        *why = "this daemon binds only IPv4 addresses (OkCore bind_ipv4)";
        return -1;
    }
    cfg->bind_ipv4 = host_text;
    cfg->service_listener = OK_SERVICE_FILES;
    return 0;
}

/* 1 and *out (unmapped) when the host reports the TCP peer; 0 otherwise. */
static inline int net_ok_peer(const ok_request *req, net_ip *out)
{
    const char *t = ok_req_peer_ipv4(req);
    memset(out, 0, sizeof *out);
    if (!t || !t[0] || net_ip_parse(t, strlen(t), out) != 0) {
        memset(out, 0, sizeof *out);
        return 0;
    }
    *out = net_ip_unmap(*out);
    return 1;
}

/* Enable bounded HTTP/1.1 connection reuse on macOS share listeners when the OkCore SDK supports
 * it. Must be called after ok_app_open and before ok_app_run, for NET_SHARE only (never admin or
 * user). Older SDKs without OK_HAS_SERVICE_KEEPALIVE and non-Apple builds remain no-ops.
 * Returns 0, or -1 with errno on failure. */
static inline int net_ok_enable_share_keepalive(ok_app *app)
{
#if defined(__APPLE__) && defined(OK_HAS_SERVICE_KEEPALIVE) && OK_HAS_SERVICE_KEEPALIVE
    return ok_app_set_service_keepalive(app, 1);
#else
    (void)app;
    return 0;
#endif
}

#endif
