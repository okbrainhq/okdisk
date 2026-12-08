#ifndef ND_DAV_INTERNAL_H
#define ND_DAV_INTERNAL_H

#include <stdint.h>
#include <stdio.h>
#include "http.h"
#include "store.h"

/* Private interface shared by method dispatch and PROPFIND. */
int nd_dav_propfind(nd_conn *, const nd_request *, const char *path, int trailing);
int nd_dav_segment(const char *, size_t);
void nd_dav_etag(const nd_item *, char out[67]);
void nd_dav_date(int64_t, char out[30]);
const char *nd_dav_type(const nd_item *);

#endif
