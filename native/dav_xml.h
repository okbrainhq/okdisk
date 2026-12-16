/* dav_xml.h - the XML half of the native DAV methods: a small namespace-aware reader for PROPFIND
 * and PROPPATCH bodies (no DTDs, no entities beyond the five predefined ones, bounded depth) and
 * the 207 multistatus writer. */
#ifndef NATIVE_DAV_XML_H
#define NATIVE_DAV_XML_H

#include "dav_util.h"
#include <stdint.h>

#define DX_MAX_PROPS 64

typedef struct {
    char ns[256];   /* namespace URI ("" for none) */
    char local[128];
} dx_name;

enum { DX_ALLPROP, DX_PROPNAME, DX_PROP };

typedef struct {
    int kind;
    dx_name props[DX_MAX_PROPS];
    int n;
} dx_request;

/* PROPFIND body (n == 0 means allprop). 0, or an HTTP status (400, 413). */
int dx_parse_propfind(const char *body, size_t n, dx_request *out);
/* PROPPATCH body: every property named under set/prop and remove/prop. 0 or an HTTP status. */
int dx_parse_proppatch(const char *body, size_t n, dx_request *out);

/* One resource of a multistatus. */
typedef struct {
    const char *href_path;   /* decoded path, e.g. "/dav/photos/2024" (encoded by the writer) */
    int collection;
    const char *displayname; /* NULL for none */
    uint64_t size;
    const char *sha;         /* files: 64 hex, used for getetag */
} dx_res;

void dx_begin(dbuf *b);
void dx_add(dbuf *b, const dx_request *rq, const dx_res *r);
/* PROPPATCH answer: every named property refused with 403. */
void dx_add_refused(dbuf *b, const char *href_path, int collection, const dx_request *rq);
void dx_end(dbuf *b);

#endif
