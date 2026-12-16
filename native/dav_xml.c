/* dav_xml.c - see dav_xml.h. */
#include "dav_xml.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define DX_MAX_DEPTH 32
#define DX_MAX_NS 64
#define DX_MAX_ELEMS 4096

typedef struct {
    int depth;
    dx_name name;
} dx_elem;

typedef struct {
    const char *p, *end;
    struct { char prefix[64]; char uri[256]; int depth; } ns[DX_MAX_NS];
    int nns;
    char open[DX_MAX_DEPTH][192]; /* raw qnames of the open elements */
    int depth;
    dx_elem *el;
    int nel;
} xr;

static int starts(xr *x, const char *s) {
    size_t n = strlen(s);
    return (size_t)(x->end - x->p) >= n && !memcmp(x->p, s, n);
}

static int skip_to(xr *x, const char *s) {
    size_t n = strlen(s);
    for (; x->end - x->p >= (long)n; x->p++)
        if (!memcmp(x->p, s, n)) {
            x->p += n;
            return 0;
        }
    return -1;
}

static int is_ws(char c) { return c == ' ' || c == '\t' || c == '\r' || c == '\n'; }

static void skip_ws(xr *x) {
    while (x->p < x->end && is_ws(*x->p)) x->p++;
}

static int name_char(unsigned char c) {
    return c >= 0x80 || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' ||
           c == '-' || c == '.' || c == ':';
}

static int read_name(xr *x, char *out, size_t cap) {
    const char *s = x->p;
    while (x->p < x->end && name_char((unsigned char)*x->p)) x->p++;
    size_t n = (size_t)(x->p - s);
    if (n == 0 || n >= cap || (s[0] >= '0' && s[0] <= '9') || s[0] == '-' || s[0] == '.') return -1;
    memcpy(out, s, n);
    out[n] = 0;
    return 0;
}

/* Decode an attribute value (only the five predefined entities and numeric ASCII references). */
static int attr_value(const char *s, size_t n, char *out, size_t cap) {
    size_t o = 0;
    for (size_t i = 0; i < n; i++) {
        char c = s[i];
        if (c == '<') return -1;
        if (c == '&') {
            static const struct { const char *e; char c; } ents[] = {
                {"&amp;", '&'}, {"&lt;", '<'}, {"&gt;", '>'}, {"&quot;", '"'}, {"&apos;", '\''}};
            size_t k;
            for (k = 0; k < 5; k++) {
                size_t l = strlen(ents[k].e);
                if (n - i >= l && !memcmp(s + i, ents[k].e, l)) {
                    c = ents[k].c;
                    i += l - 1;
                    break;
                }
            }
            if (k == 5) return -1;
        }
        if (o + 1 >= cap) return -1;
        out[o++] = c;
    }
    out[o] = 0;
    return 0;
}

static const char *lookup_ns(xr *x, const char *prefix) {
    for (int i = x->nns - 1; i >= 0; i--)
        if (!strcmp(x->ns[i].prefix, prefix)) return x->ns[i].uri;
    return *prefix ? NULL : "";
}

static int start_tag(xr *x) {
    char qname[192];
    x->p++; /* '<' */
    if (read_name(x, qname, sizeof qname)) return 400;
    if (x->depth >= DX_MAX_DEPTH || x->nel >= DX_MAX_ELEMS) return 400;
    int empty = 0;
    for (;;) {
        int had_ws = x->p < x->end && is_ws(*x->p);
        skip_ws(x);
        if (x->p >= x->end) return 400;
        if (*x->p == '>') { x->p++; break; }
        if (starts(x, "/>")) { x->p += 2; empty = 1; break; }
        if (!had_ws) return 400;
        char an[192], val[256];
        if (read_name(x, an, sizeof an)) return 400;
        skip_ws(x);
        if (x->p >= x->end || *x->p != '=') return 400;
        x->p++;
        skip_ws(x);
        if (x->p >= x->end || (*x->p != '"' && *x->p != '\'')) return 400;
        char q = *x->p++;
        const char *vs = x->p;
        while (x->p < x->end && *x->p != q) x->p++;
        if (x->p >= x->end) return 400;
        size_t vn = (size_t)(x->p - vs);
        x->p++;
        if (!strcmp(an, "xmlns") || !strncmp(an, "xmlns:", 6)) {
            const char *pfx = an[5] ? an + 6 : "";
            if (x->nns >= DX_MAX_NS || attr_value(vs, vn, val, sizeof val) || strlen(pfx) >= sizeof x->ns[0].prefix)
                return 400;
            memcpy(x->ns[x->nns].prefix, pfx, strlen(pfx) + 1);
            if (an[5] && (!*val || !x->ns[x->nns].prefix[0])) return 400; /* no prefix undeclaring */
            memcpy(x->ns[x->nns].uri, val, strlen(val) + 1); /* val < sizeof uri by attr_value */
            x->ns[x->nns].depth = x->depth + 1;
            x->nns++;
        }
    }
    char *colon = strchr(qname, ':');
    const char *prefix = "", *local = qname;
    if (colon) {
        *colon = 0;
        prefix = qname;
        local = colon + 1;
        if (!*prefix || !*local || strchr(local, ':')) return 400;
    }
    const char *uri = lookup_ns(x, prefix);
    if (!uri) return 400;
    dx_elem *e = &x->el[x->nel++];
    e->depth = x->depth + 1;
    if (strlen(uri) >= sizeof e->name.ns || strlen(local) >= sizeof e->name.local) return 400;
    memcpy(e->name.ns, uri, strlen(uri) + 1);
    memcpy(e->name.local, local, strlen(local) + 1);
    if (colon) *colon = ':';
    if (empty) {
        while (x->nns > 0 && x->ns[x->nns - 1].depth == x->depth + 1) x->nns--;
    } else {
        snprintf(x->open[x->depth], sizeof x->open[0], "%s", qname);
        x->depth++;
    }
    return 0;
}

static int end_tag(xr *x) {
    char qname[192];
    x->p += 2;
    if (read_name(x, qname, sizeof qname)) return 400;
    skip_ws(x);
    if (x->p >= x->end || *x->p != '>' || x->depth == 0 || strcmp(x->open[x->depth - 1], qname)) return 400;
    x->p++;
    while (x->nns > 0 && x->ns[x->nns - 1].depth == x->depth) x->nns--;
    x->depth--;
    return 0;
}

/* Flatten the document into its start elements (depth, namespace, local name). */
static int scan(const char *body, size_t n, dx_elem *el, int *nel) {
    xr x;
    memset(&x, 0, sizeof x);
    x.p = body;
    x.end = body + n;
    x.el = el;
    int roots = 0;
    if (n >= 3 && !memcmp(body, "\xef\xbb\xbf", 3)) x.p += 3;
    while (x.p < x.end) {
        if (*x.p != '<') {
            if (x.depth == 0 && !is_ws(*x.p)) return 400; /* text outside the root */
            x.p++;
            continue;
        }
        int st = 0;
        if (starts(&x, "<?")) st = skip_to(&x, "?>") ? 400 : 0;
        else if (starts(&x, "<!--")) st = skip_to(&x, "-->") ? 400 : 0;
        else if (starts(&x, "<![CDATA[")) st = x.depth == 0 || skip_to(&x, "]]>") ? 400 : 0;
        else if (starts(&x, "<!")) st = 400; /* DOCTYPE and friends: never */
        else if (starts(&x, "</")) st = end_tag(&x);
        else {
            if (x.depth == 0 && roots++) return 400;
            st = start_tag(&x);
        }
        if (st) return st;
    }
    if (x.depth != 0 || roots != 1) return 400;
    *nel = x.nel;
    return 0;
}

static int is_dav(const dx_name *n, const char *local) { return !strcmp(n->ns, "DAV:") && !strcmp(n->local, local); }

static int propfind_of(const dx_elem *el, int nel, dx_request *out);
static int proppatch_of(const dx_elem *el, int nel, dx_request *out);

int dx_parse_propfind(const char *body, size_t n, dx_request *out) {
    memset(out, 0, sizeof *out);
    out->kind = DX_ALLPROP;
    if (n == 0) return 0;
    dx_elem *el = malloc(sizeof *el * DX_MAX_ELEMS);
    if (!el) return 500;
    int nel = 0, st = scan(body, n, el, &nel);
    if (!st) st = propfind_of(el, nel, out);
    free(el);
    return st;
}

static int propfind_of(const dx_elem *el, int nel, dx_request *out) {
    if (nel == 0 || !is_dav(&el[0].name, "propfind")) return 400;
    int in_prop = 0, kinds = 0;
    for (int i = 1; i < nel; i++) {
        if (el[i].depth == 2) {
            in_prop = 0;
            if (is_dav(&el[i].name, "allprop")) { out->kind = DX_ALLPROP; kinds++; }
            else if (is_dav(&el[i].name, "propname")) { out->kind = DX_PROPNAME; kinds++; }
            else if (is_dav(&el[i].name, "prop")) { out->kind = DX_PROP; kinds++; in_prop = 1; }
            /* "include" and foreign elements are ignored */
        } else if (el[i].depth == 3 && in_prop) {
            if (out->n >= DX_MAX_PROPS) return 400;
            out->props[out->n++] = el[i].name;
        }
    }
    return kinds == 1 ? 0 : 400;
}

int dx_parse_proppatch(const char *body, size_t n, dx_request *out) {
    memset(out, 0, sizeof *out);
    out->kind = DX_PROP;
    dx_elem *el = malloc(sizeof *el * DX_MAX_ELEMS);
    if (!el) return 500;
    int nel = 0, st = scan(body, n, el, &nel);
    if (!st) st = proppatch_of(el, nel, out);
    free(el);
    return st;
}

static int proppatch_of(const dx_elem *el, int nel, dx_request *out) {
    if (nel == 0 || !is_dav(&el[0].name, "propertyupdate")) return 400;
    int in_op = 0, in_prop = 0;
    for (int i = 1; i < nel; i++) {
        if (el[i].depth == 2) {
            in_op = is_dav(&el[i].name, "set") || is_dav(&el[i].name, "remove");
            in_prop = 0;
        } else if (el[i].depth == 3) {
            in_prop = in_op && is_dav(&el[i].name, "prop");
        } else if (el[i].depth == 4 && in_prop) {
            if (out->n >= DX_MAX_PROPS) return 400;
            out->props[out->n++] = el[i].name;
        }
    }
    return out->n ? 0 : 400;
}

/* ---------------- multistatus ---------------- */

void dx_begin(dbuf *b) {
    db_puts(b, "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n<D:multistatus xmlns:D=\"DAV:\">");
}

void dx_end(dbuf *b) { db_puts(b, "</D:multistatus>\n"); }

static void href(dbuf *b, const char *path, int collection) {
    db_puts(b, "<D:href>");
    dbuf h;
    db_init(&h);
    db_href(&h, path);
    if (collection && (h.len == 0 || h.p[h.len - 1] != '/')) db_puts(&h, "/");
    db_xml(b, h.p ? h.p : "/");
    db_free(&h);
    db_puts(b, "</D:href>");
}

static void empty_elem(dbuf *b, const dx_name *n) {
    if (!strcmp(n->ns, "DAV:")) {
        db_printf(b, "<D:%s/>", n->local);
    } else {
        db_printf(b, "<ns0:%s xmlns:ns0=\"", n->local);
        db_xml(b, n->ns);
        db_puts(b, "\"/>");
    }
}

static const char *const LIVE[] = {"displayname", "resourcetype", "getcontentlength", "getcontenttype", "getetag"};

/* Writes the value element of a known property, or returns 0 when r does not have it. */
static int live_prop(dbuf *b, const dx_res *r, const char *local, int names_only) {
    if (!strcmp(local, "displayname")) {
        if (!r->displayname) return 0;
        if (names_only) { db_puts(b, "<D:displayname/>"); return 1; }
        db_puts(b, "<D:displayname>");
        db_xml(b, r->displayname);
        db_puts(b, "</D:displayname>");
        return 1;
    }
    if (!strcmp(local, "resourcetype")) {
        db_puts(b, r->collection && !names_only ? "<D:resourcetype><D:collection/></D:resourcetype>" : "<D:resourcetype/>");
        return 1;
    }
    if (r->collection) return 0;
    if (!strcmp(local, "getcontentlength")) {
        if (names_only) db_puts(b, "<D:getcontentlength/>");
        else db_printf(b, "<D:getcontentlength>%llu</D:getcontentlength>", (unsigned long long)r->size);
        return 1;
    }
    if (!strcmp(local, "getcontenttype")) {
        db_puts(b, names_only ? "<D:getcontenttype/>" : "<D:getcontenttype>application/octet-stream</D:getcontenttype>");
        return 1;
    }
    if (!strcmp(local, "getetag")) {
        if (!r->sha) return 0;
        if (names_only) db_puts(b, "<D:getetag/>");
        else db_printf(b, "<D:getetag>\"%s\"</D:getetag>", r->sha);
        return 1;
    }
    return 0;
}

void dx_add(dbuf *b, const dx_request *rq, const dx_res *r) {
    db_puts(b, "<D:response>");
    href(b, r->href_path, r->collection);
    dbuf found;
    db_init(&found);
    int missing = 0;
    if (rq->kind != DX_PROP) {
        for (size_t i = 0; i < sizeof LIVE / sizeof LIVE[0]; i++) live_prop(&found, r, LIVE[i], rq->kind == DX_PROPNAME);
    } else {
        for (int i = 0; i < rq->n; i++)
            if (strcmp(rq->props[i].ns, "DAV:") || !live_prop(&found, r, rq->props[i].local, 0)) missing++;
    }
    if (found.len) {
        db_puts(b, "<D:propstat><D:prop>");
        db_put(b, found.p, found.len);
        db_puts(b, "</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>");
    }
    if (found.oom) b->oom = 1;
    db_free(&found);
    if (missing) {
        dbuf scratch;
        db_init(&scratch);
        db_puts(b, "<D:propstat><D:prop>");
        for (int i = 0; i < rq->n; i++)
            if (strcmp(rq->props[i].ns, "DAV:") || !live_prop(&scratch, r, rq->props[i].local, 0))
                empty_elem(b, &rq->props[i]);
        db_free(&scratch);
        db_puts(b, "</D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>");
    }
    db_puts(b, "</D:response>");
}

void dx_add_refused(dbuf *b, const char *href_path, int collection, const dx_request *rq) {
    db_puts(b, "<D:response>");
    href(b, href_path, collection);
    db_puts(b, "<D:propstat><D:prop>");
    for (int i = 0; i < rq->n; i++) empty_elem(b, &rq->props[i]);
    db_puts(b, "</D:prop><D:status>HTTP/1.1 403 Forbidden</D:status></D:propstat></D:response>");
}
