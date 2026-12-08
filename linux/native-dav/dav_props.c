#define _POSIX_C_SOURCE 200809L
#include "dav_internal.h"
#include "nd_meta.h"

#include <expat.h>
#include <inttypes.h>
#include <stddef.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>

/* The request and its possible amplification into a listing are independently
 * bounded. Return an error before starting the 207, never truncate XML. */
#define BODY_LIMIT (64u * 1024u)
#define PROP_LIMIT 64
#define QNAME_LIMIT 1024
#define RESPONSE_LIMIT (32u * 1024u * 1024u)
#define SEP "\x1f"
#define DAV "DAV:" SEP
#define XML_NS "http://www.w3.org/XML/1998/namespace"
#define XML_TYPE "application/xml; charset=utf-8"

struct buf { char *p; size_t len, cap; int error; };
static void bytes(struct buf *b, const char *s, size_t n)
{
    if (b->error || !n) return;
    if (n > RESPONSE_LIMIT - b->len) { b->error = 507; return; }
    size_t need = b->len + n;
    if (need > b->cap) {
        size_t cap = b->cap ? b->cap : 256;
        while (cap < need) cap *= 2;
        char *p = realloc(b->p, cap);
        if (!p) { b->error = 503; return; }
        b->p = p; b->cap = cap;
    }
    memcpy(b->p + b->len, s, n); b->len = need;
}
static void text(struct buf *b, const char *s) { bytes(b,s,strlen(s)); }
static void xml(struct buf *b, const char *s, size_t n)
{
    size_t base = 0;
    for (size_t i = 0; i < n; ++i) {
        const char *esc;
        switch (s[i]) {
        case '&': esc = "&amp;"; break;
        case '<': esc = "&lt;"; break;
        case '>': esc = "&gt;"; break;
        case '"': esc = "&quot;"; break;
        case '\'': esc = "&apos;"; break;
        case '\t': esc = "&#9;"; break;
        case '\n': esc = "&#10;"; break;
        case '\r': esc = "&#13;"; break;
        default: continue;
        }
        bytes(b,s+base,i-base); text(b,esc); base = i+1;
    }
    bytes(b,s+base,n-base);
}
/* Only unreserved octets and actual path separators may occur in output. */
static void uri(struct buf *b, const char *s)
{
    static const char digits[] = "0123456789ABCDEF";
    for (; *s; ++s) {
        unsigned char c = (unsigned char)*s;
        if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
            strchr("-._~/",c)) bytes(b,s,1);
        else { char pct[] = {'%',digits[c>>4],digits[c&15]}; bytes(b,pct,3); }
    }
}

enum property { DISPLAY, RESOURCE, LENGTH, TYPE, MODIFIED, ETAG, SUPPORTEDLOCK, LOCKDISCOVERY, PRIVILEGES, NPROPS };
static const char *const names[NPROPS] = {"displayname","resourcetype","getcontentlength",
    "getcontenttype","getlastmodified","getetag","supportedlock","lockdiscovery","current-user-privilege-set"};
#define BIT(p) (1u << (p))

enum mode { UNSET, ALL, NAMES, NAMED };
struct qualified {
    char *storage;
    const char *ns, *local;
};
struct query {
    XML_Parser parser;
    enum mode mode;
    int level, include, collecting, count, error;
    unsigned wanted;
    struct qualified unknown[PROP_LIMIT];
    size_t nunknown;
};

static void reject(struct query *q, int status)
{
    q->error = status;
    XML_StopParser(q->parser, XML_FALSE);
}

/* Preserve the expanded XML name, not the caller's prefix. Expat has already
 * validated the local NCName; only the namespace URI needs attribute escaping. */
static void unknown_xml(struct buf *b, const struct qualified *name)
{
    text(b,"<");
    if (!*name->ns) text(b,name->local);
    else if (!strcmp(name->ns,"DAV:")) { text(b,"D:"); text(b,name->local); }
    else if (!strcmp(name->ns,XML_NS)) { text(b,"xml:"); text(b,name->local); }
    else {
        text(b,"P:"); text(b,name->local); text(b," xmlns:P=\"");
        xml(b,name->ns,strlen(name->ns)); text(b,"\"");
    }
    text(b,"/>");
}

static void XMLCALL start_element(void *data, const char *name, const char **attrs)
{
    struct query *q = data;
    (void)attrs;
    switch (++q->level) {
    case 1:
        if (strcmp(name, DAV "propfind")) reject(q,400);
        break;
    case 2:
        q->collecting = 0;
        if (!strcmp(name, DAV "include") && !q->include && (q->mode == ALL || q->mode == UNSET)) {
            q->include = q->collecting = 1;
        } else if (q->mode != UNSET) reject(q,400);
        else if (!strcmp(name, DAV "allprop")) q->mode = ALL;
        else if (!q->include && !strcmp(name, DAV "prop")) { q->mode = NAMED; q->collecting = 1; }
        else if (!q->include && !strcmp(name, DAV "propname")) q->mode = NAMES;
        else reject(q,400);
        break;
    case 3:
        if (!q->collecting) { reject(q,400); break; }
        if (++q->count > PROP_LIMIT || strlen(name) > QNAME_LIMIT) { reject(q,413); break; }
        if (!strncmp(name,DAV,sizeof(DAV)-1)) for (int i = 0; i < NPROPS; ++i) {
            if (!strcmp(name + sizeof(DAV)-1, names[i])) { q->wanted |= BIT(i); return; }
        }
        char *copy = strdup(name);
        if (!copy) { reject(q,503); return; }
        char *sep = strchr(copy,'\x1f');
        if (sep) *sep = 0;
        struct qualified key = {copy, sep ? copy : "", sep ? sep+1 : copy};
        for (size_t i = 0; i < q->nunknown; ++i) {
            if (!strcmp(key.ns,q->unknown[i].ns) && !strcmp(key.local,q->unknown[i].local)) {
                free(copy);
                return;
            }
        }
        q->unknown[q->nunknown++] = key;
        break;
    default: reject(q,400);
    }
}
static void XMLCALL end_element(void *data, const char *name)
{
    (void)name;
    --((struct query *)data)->level;
}
static void XMLCALL characters(void *data, const char *s, int n)
{
    for (int i = 0; i < n; ++i) if (!strchr(" \t\n\r",s[i])) { reject(data,400); return; }
}
static void XMLCALL doctype(void *data, const char *name, const char *sysid, const char *pubid, int subset)
{
    (void)name; (void)sysid; (void)pubid; (void)subset;
    reject(data,400);
}
/* Expat may expand qualified attribute names before calling start_element.
 * Bound its allocation arena too, not just the input and callback output.
 * One synchronous parser per dispatch thread; Expat's allocator has no ctx. */
#define XML_HEAP_LIMIT (2u * 1024u * 1024u)
union allocation { max_align_t align; size_t size; };
static _Thread_local size_t xml_used;
static _Thread_local int xml_limited;
static void *xml_resize(void *ptr, size_t n)
{
    union allocation *a = ptr ? (union allocation *)ptr - 1 : NULL;
    size_t others = xml_used - (a ? a->size : 0);
    if (!n) { free(a); xml_used = others; return NULL; }
    if (n > XML_HEAP_LIMIT - sizeof *a || n + sizeof *a > XML_HEAP_LIMIT - others) {
        xml_limited = 1; return NULL;
    }
    size_t needed = sizeof *a + n;
    a = realloc(a, needed);
    if (!a) return NULL;
    a->size = needed; xml_used = others + needed;
    return a + 1;
}
static void *xml_alloc(size_t n) { return xml_resize(NULL,n); }
static void xml_release(void *p) { (void)xml_resize(p,0); }
static int parse_query(struct query *q, const nd_request *req)
{
    if (!req->body_len) { q->mode = ALL; return 0; }
    if (req->body_len > BODY_LIMIT) return 413;
    static const XML_Memory_Handling_Suite allocator = {xml_alloc,xml_resize,xml_release};
    xml_limited = 0;
    q->parser = XML_ParserCreate_MM(NULL, &allocator, SEP);
    if (!q->parser) return 503;
    XML_SetUserData(q->parser,q);
    XML_SetElementHandler(q->parser,start_element,end_element);
    XML_SetCharacterDataHandler(q->parser,characters);
    XML_SetStartDoctypeDeclHandler(q->parser,doctype);
    enum XML_Status status = XML_Parse(q->parser,(const char *)req->body,(int)req->body_len,1);
    int oom = XML_GetErrorCode(q->parser) == XML_ERROR_NO_MEMORY;
    XML_ParserFree(q->parser);
    if (xml_limited) return 413;
    if (q->error) return q->error;
    if (status != XML_STATUS_OK || q->mode == UNSET) return oom ? 503 : 400;
    return 0;
}

static void prop(struct buf *b, enum property p, const nd_item *item, const char *display,
                 const char *tag, const char *date, int empty)
{
    text(b,"<D:"); text(b,names[p]);
    if (empty || p == SUPPORTEDLOCK || p == LOCKDISCOVERY || (p == RESOURCE && !item->collection)) { text(b,"/>"); return; }
    text(b,">");
    char size[24];
    switch (p) {
    case DISPLAY: xml(b,display,strlen(display)); break;
    case RESOURCE: text(b,"<D:collection/>"); break;
    case LENGTH: snprintf(size,sizeof size,"%"PRIu64,item->size); text(b,size); break;
    case TYPE: text(b,nd_dav_type(item)); break;
    case ETAG: text(b,tag); break;        /* hex and literal quotes in element text */
    case MODIFIED: text(b,date); break;
    case PRIVILEGES: text(b,"<D:privilege><D:read/></D:privilege>"); break;
    default: break;
    }
    text(b,"</D:"); text(b,names[p]); text(b,">");
}

/* Peer-owned fragments have already been escaped and include their namespaces.
 * Keep successful fragments in the bounded 207 arena; abort before sending on error. */
static int meta_property(struct buf *b, const char *path, const char *ns, const char *local,
                         int names_only, int emit)
{
    char *fragment = NULL;
    if (b->error) return 0;
    int found = nd_meta_property(path,ns,local,names_only,&fragment);
    if (found < 0 || (found && !fragment)) b->error = 500;
    else if (found && emit) text(b,fragment);
    free(fragment);
    return found == 1;
}

/* base is the decoded lookup key; prefix is its encoded absolute href. Never
 * use nd_item.path as a metadata key: it is relative to its storage directory. */
static void response(struct buf *b, const struct query *q, const nd_item *item, const struct buf *prefix,
                     const char *base, size_t base_len, int child, int writable)
{
    int root = !child && base_len == 1;
    const char *display = item->name, *path = base;
    char child_path[ND_DAV_TARGET_LIMIT + 257]; /* base + slash + longest segment + NUL */
    if (root && (!display || !*display || !strcmp(display,"/"))) display = "OKDisk";
    size_t name_len = display ? strlen(display) : 0;
    if (!display || !nd_dav_segment(display,name_len)) { b->error = 500; return; }
    text(b,"<D:response><D:href>"); bytes(b,prefix->p,prefix->len);
    if (child) {
        size_t len = base_len;
        memcpy(child_path,base,len);
        if (len != 1) { child_path[len++] = '/'; text(b,"/"); }
        memcpy(child_path+len,display,name_len+1);
        path = child_path;
        uri(b,display);
    }
    if (item->collection && !root) text(b,"/");
    text(b,"</D:href>");

    char tag[67], date[30];
    nd_dav_etag(item,tag); nd_dav_date(item->mtime,date);
    unsigned live = BIT(DISPLAY)|BIT(RESOURCE)|BIT(SUPPORTEDLOCK)|BIT(LOCKDISCOVERY)|BIT(PRIVILEGES);
    if (!item->collection) live |= BIT(LENGTH)|BIT(TYPE);
    if (tag[0]) live |= BIT(ETAG);
    if (date[0]) live |= BIT(MODIFIED);
    unsigned ok = q->wanted & live, missing = q->wanted & ~live;
    int names_only = q->mode == NAMES;
    if (names_only) ok = live;
    if (q->mode == ALL) ok |= live & ~BIT(PRIVILEGES);
    size_t start = b->len;
    text(b,"<D:propstat><D:prop>");
    size_t values = b->len;
    for (int i = 0; i < NPROPS; ++i) if (ok & BIT(i)) {
        if (i == LOCKDISCOVERY || (i == SUPPORTEDLOCK && writable)) {
            if (!meta_property(b,path,"DAV:",names[i],names_only,1) && (q->wanted & BIT(i))) missing |= BIT(i);
        } else prop(b,i,item,display,tag,date,names_only);
    }
    if ((q->mode == ALL || names_only) && !b->error) {
        char *fragment = NULL;
        if (nd_meta_all(path,names_only,&fragment) || !fragment) b->error = 500;
        else text(b,fragment);
        free(fragment);
    }
    uint64_t missing_unknown = 0;
    for (size_t i = 0; i < q->nunknown && !b->error; ++i) {
        const struct qualified *key = &q->unknown[i];
        /* allprop already returned any matching dead property. An explicit
         * include must still report a requested property that is absent. */
        if (!meta_property(b,path,key->ns,key->local,0,q->mode != ALL)) missing_unknown |= UINT64_C(1) << i;
    }
    if (b->len != values || (!missing && !missing_unknown))
        text(b,"</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>");
    else b->len = start;
    if (missing || missing_unknown) {
        text(b,"<D:propstat><D:prop>");
        for (int i = 0; i < NPROPS; ++i) if (missing & BIT(i)) prop(b,i,item,display,tag,date,1);
        for (size_t i = 0; i < q->nunknown; ++i) if (missing_unknown & (UINT64_C(1) << i)) unknown_xml(b,&q->unknown[i]);
        text(b,"</D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>");
    }
    text(b,"</D:response>");
}

int nd_dav_propfind(nd_conn *c, const nd_request *req, const char *path, int trailing)
{
    const char *depth = nd_header(req,"Depth");
    if (!depth || !strcasecmp(depth,"infinity")) {
        static const char msg[] = "<D:error xmlns:D=\"DAV:\"><D:propfind-finite-depth/></D:error>";
        if (nd_begin(c,403,XML_TYPE,sizeof msg-1,NULL)) return -1;
        return nd_write(c,msg,sizeof msg-1);
    }
    if (strcmp(depth,"0") && strcmp(depth,"1")) return nd_begin(c,400,NULL,0,NULL);
    int children = depth[0] == '1';
    struct query q = {0};
    nd_listing list = {0};
    struct buf doc = {0}, prefix = {0};
    int error = parse_query(&q,req), loaded = 0;
    if (!error) {
        error = nd_lookup(path,children,&list);
        loaded = !error;
        if (loaded) error = trailing && !list.self.collection ? 404 : nd_dav_http_conditions(req,&list.self,0);
    }
    if (!error) {
        uri(&prefix,path);
        if (prefix.error) error = prefix.error;
        else {
            text(&doc,"<?xml version=\"1.0\" encoding=\"utf-8\"?><D:multistatus xmlns:D=\"DAV:\">");
            size_t path_len = strlen(path);
            int writable = nd_is_writable();
            response(&doc,&q,&list.self,&prefix,path,path_len,0,writable);
            for (size_t i = 0; children && i < list.count && !doc.error; ++i)
                response(&doc,&q,&list.children[i],&prefix,path,path_len,1,writable);
            text(&doc,"</D:multistatus>"); error = doc.error;
        }
    }
    if (loaded) nd_free(&list);
    free(prefix.p);
    for (size_t i = 0; i < q.nunknown; ++i) free(q.unknown[i].storage);
    int rc = error ? nd_begin(c,error,NULL,0,NULL) : nd_begin(c,207,XML_TYPE,doc.len,NULL);
    if (!error && !rc) rc = nd_write(c,doc.p,doc.len);
    free(doc.p);
    return rc;
}
