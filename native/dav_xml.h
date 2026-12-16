/* dav_xml.h - the XML half of the native WebDAV share, after linux/dav/meta.go and propfind.go:
 * a strict, namespace-aware tree reader for request bodies (no DTD, only the five predefined
 * entities and character references, bounded depth and size; what Go's encoding/xml with
 * Strict and an empty Entity map accepts for these bodies), the serializer of dead properties
 * and LOCK owners (serializeXMLElem), and the PROPFIND body parser (parsePropfind). */
#ifndef NATIVE_DAV_XML_H
#define NATIVE_DAV_XML_H

#include "dav_util.h"
#include <stdint.h>

#define DX_NS_DAV "DAV:"
#define DX_NS_XML "http://www.w3.org/XML/1998/namespace"
#define DX_NS_WIN "urn:schemas-microsoft-com:"
#define DX_BODY_CAP (64 * 1024)

typedef struct dx_attr {
    char *ns;    /* "" none, "xmlns" for a declaration, a URI, or an undeclared prefix (as Go) */
    char *local;
    char *value; /* decoded */
    struct dx_attr *next;
} dx_attr;

typedef struct dx_node {
    char *ns;    /* element namespace ("" none); NULL for a text node */
    char *local; /* element local name; NULL for a text node */
    char *text;  /* text node: decoded character data (CDATA included) */
    dx_attr *attrs;
    struct dx_node *child, *last, *next;
} dx_node;

/* Parse body[n] into one element tree (parseXMLTree). limits: 1 = Go's tree limits (1024
 * elements, 2048 nodes, depth 32); 0 = none beyond depth 32 (the PROPFIND reader counts
 * itself). 0 and *root, or an HTTP status (400, 413). */
int dx_parse(const char *body, size_t n, int limits, dx_node **root);
void dx_free(dx_node *n);
int dx_is(const dx_node *n, const char *ns, const char *local);
int dx_blank(const char *s); /* only XML whitespace */
/* text of an element with only text children (elemTextOnly): malloc'd, or NULL when it has an
 * element child. */
char *dx_text_only(const dx_node *n);
/* serializeXMLElem */
void dx_serialize(dbuf *b, const dx_node *n, int is_root);
/* writePropNameEmpty */
void dx_prop_name_empty(dbuf *b, const char *ns, const char *local);

/* ---- PROPFIND (propfind.go) ---- */
enum { DX_PF_ALL = 1, DX_PF_NAMES, DX_PF_NAMED };
enum {
    DX_P_DISPLAY = 1 << 0,
    DX_P_RESOURCE = 1 << 1,
    DX_P_LENGTH = 1 << 2,
    DX_P_TYPE = 1 << 3,
    DX_P_MODIFIED = 1 << 4,
    DX_P_CREATION = 1 << 5,
    DX_P_ETAG = 1 << 6,
    DX_P_SUPPORTEDLOCK = 1 << 7,
    DX_P_LOCKDISCOVERY = 1 << 8,
    DX_P_PRIVILEGES = 1 << 9,
};
#define DX_LIVE_COUNT 10
extern const char *const dx_live_names[DX_LIVE_COUNT]; /* by bit index */
unsigned dx_live_bit(const char *ns, const char *local);

typedef struct {
    char *ns, *local;
} dx_key;

typedef struct {
    int mode;
    unsigned wanted;
    dx_key unknown[64];
    int nunknown;
} dx_propfind;

/* 0, or an HTTP status (400, 413). An empty body is allprop. Free with dx_propfind_free. */
int dx_parse_propfind(const char *body, size_t n, dx_propfind *q);
void dx_propfind_free(dx_propfind *q);

#endif
