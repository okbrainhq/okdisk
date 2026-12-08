#ifndef ND_DAV_INTERNAL_H
#define ND_DAV_INTERNAL_H

#include <stdint.h>
#include <stdio.h>
#include "http.h"
#include "store.h"

#define ND_DAV_TARGET_LIMIT 8192

/* Private interface shared by dispatch, PROPFIND and DAV metadata. */
int nd_preflight(const nd_request *);
int nd_dav_propfind(nd_conn *, const nd_request *, const char *path, int trailing);
/* Decode an origin path or an absolute URI on this request's HTTP authority.
 * The canonical key has no trailing slash (except root); 502 means foreign. */
int nd_dav_path_from_uri(const nd_request *, const char *uri,
                         char path[ND_DAV_TARGET_LIMIT + 1], int *trailing);
/* item == NULL denotes a nonexistent representation; cache_read enables 304. */
int nd_dav_http_conditions(const nd_request *, const nd_item *item, int cache_read);
int nd_dav_segment(const char *, size_t);
void nd_dav_etag(const nd_item *, char out[67]);
void nd_dav_date(int64_t, char out[30]);
const char *nd_dav_type(const nd_item *);

#endif
