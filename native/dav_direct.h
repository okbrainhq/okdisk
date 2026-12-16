/* dav_direct.h - the OKPhotos direct API (/_okdisk/v1/<op>, linux/server/API.md "OKPhotos direct
 * API") on the native engine. Called by dav_handle once the raw path and X-OKDisk-API: 1 matched. */
#ifndef NATIVE_DAV_DIRECT_H
#define NATIVE_DAV_DIRECT_H

#include "app.h"

#define DAV_DIRECT_PREFIX "/_okdisk/v1/"

/* guard: 0, or the HTTP status the shared request guard refused with (mapped to a direct code).
 * writable: the result of du_writes_enabled for this request (/dav), or the share's isWritable.
 * nr: the network share's request (dav_handle_share), else NULL: the root's top-level directory
 * is then authorised by net_share_authorize (writable flag, peer ACL, read-only fallback) and a
 * write re-checks the policy under a->data_mu before it commits. Returns 0 (response set) or -1. */
struct net_req;
int dav_direct(app *a, const ok_request *req, ok_response *res, const char *op, int guard, int writable,
               const struct net_req *nr);

#endif
