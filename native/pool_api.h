/* pool_api.h - entry points of the shared-directory (pool) module of the native OKDisk app.
 *
 *   pool_recover  once at startup, before any request is served: loads <root>/service/pools.json
 *                 and pool-ops.json (never overwriting a file it cannot use), settles an
 *                 interrupted drain, converges whole-pool operations, replays pending journal
 *                 steps and resumes drains as jobs. 0 when pools can be served, -1 when they are
 *                 refused (the reason is logged; every pool route then answers 500).
 *   pool_handle   for every request: 1 = not a pool route (the caller serves it), 0 = handled
 *                 (the response is set), -1 = internal failure (no response was set).
 *   pool_registered_member  1 when DIR_ID is a member directory of a registered shared directory
 *                 (any state), 0 when it is not, -1 when the registry or journal cannot be used
 *                 (then nothing can be told apart: callers fail closed). admin.c's /admin/bin
 *                 mutations use it with the reserved member name.
 *
 * Both take a->mu themselves where they need it; call them without holding it. */
#ifndef OKDISK_POOL_API_H
#define OKDISK_POOL_API_H

#include "app.h"

int pool_handle(app *a, const ok_request *req, ok_response *res);
int pool_recover(app *a);
int pool_registered_member(const char *dir_id);

#endif
