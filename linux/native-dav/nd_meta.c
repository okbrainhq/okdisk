#define _POSIX_C_SOURCE 200809L
#include "nd_meta.h"
#include "mutations.h"
#include "store.h"

#include <arpa/inet.h>
#include <errno.h>
#include <expat.h>
#include <fcntl.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <time.h>
#include <unistd.h>

#define PATH_MAX_BYTES 4096
#define XML_BODY_MAX (64 * 1024)
#define XML_VALUE_MAX (256 * 1024)
#define XML_OWNER_MAX (16 * 1024)
#define XML_DEPTH_MAX 32
#define XML_NODES_MAX 1024
#define XML_ATTR_MAX 1024
#define XML_NAME_MAX 1024
#define PROP_OP_MAX 128
#define PROP_MAX 2048
#define PROP_BYTES_MAX (8 * 1024 * 1024)
#define LOCK_MAX 256
#define TIME_DEFAULT 600
#define TIME_MAX 3600
#define IF_MAX (16 * 1024)
#define IF_TERMS_MAX 128
#define IF_TAGS_MAX 32
#define NS_SEP '\x1f'
#define XML_LANG "http://www.w3.org/XML/1998/namespace\x1f" "lang\x1fxml"
#define DAV_ROOT(name) "<D:" name " xmlns:D=\"DAV:\">"
#define DAV_CLOSE(name) "</D:" name ">"

/* A bounded builder with sticky errors. Copy nothing out until it succeeds. */
typedef struct { char *s; size_t n, cap, limit; int bad; } buffer;
static void bytes(buffer *b, const char *s, size_t n)
{
    if (b->bad) return;
    if (n > b->limit - b->n) { b->bad = 1; return; }
    if (b->n + n + 1 > b->cap) {
        size_t cap = b->cap ? b->cap * 2 : 128;
        if (cap < b->n + n + 1) cap = b->n + n + 1;
        if (cap > b->limit + 1) cap = b->limit + 1;
        char *p = realloc(b->s, cap);
        if (!p) { b->bad = 1; return; }
        b->s = p;
        b->cap = cap;
    }
    memcpy(b->s + b->n, s, n);
    b->n += n;
    b->s[b->n] = 0;
}
static void text(buffer *b, const char *s) { bytes(b, s, strlen(s)); }
static char *take(buffer *b)
{
    if (b->bad) { free(b->s); return NULL; }
    return b->s ? b->s : strdup("");
}
static void escape(buffer *b, const char *s, int attribute)
{
    const char *start = s;
    for (; *s; s++) {
        const char *entity = NULL;
        switch (*s) {
        case '&': entity = "&amp;"; break;
        case '<': entity = "&lt;"; break;
        case '>': entity = "&gt;"; break;
        case '"': if (attribute) entity = "&quot;"; break;
        case '\r': entity = "&#13;"; break;
        case '\n': if (attribute) entity = "&#10;"; break;
        case '\t': if (attribute) entity = "&#9;"; break;
        }
        if (entity) {
            bytes(b, start, (size_t)(s - start));
            text(b, entity);
            start = s + 1;
        }
    }
    bytes(b, start, (size_t)(s - start));
}
static int ows(char c) { return c == ' ' || c == '\t'; }
static int header_word(const char *s, const char *word, int fold)
{
    if (!s) return 0;
    while (ows(*s)) ++s;
    size_t n = strlen(word);
    if (fold ? strncasecmp(s, word, n) : strncmp(s, word, n)) return 0;
    s += n;
    while (ows(*s)) ++s;
    return !*s;
}
static int alpha(unsigned char c)
{
    return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z');
}
static int digit(unsigned char c) { return c >= '0' && c <= '9'; }
static int unreserved(unsigned char c)
{
    return alpha(c) || digit(c) || c == '-' || c == '.' || c == '_' || c == '~';
}
static void href(buffer *b, const char *path, int collection)
{
    static const char hex[] = "0123456789ABCDEF";
    text(b, "<D:href>");
    for (const unsigned char *p = (const unsigned char *)path; *p; ++p) {
        if (*p == '/' || unreserved(*p)) bytes(b, (const char *)p, 1);
        else {
            char enc[3] = { '%', hex[*p >> 4], hex[*p & 15] };
            bytes(b, enc, sizeof(enc));
        }
    }
    if (collection && strcmp(path, "/")) text(b, "/");
    text(b, "</D:href>");
}

/* Bounded namespace-aware tree. Expat resolves expanded names; retaining the
 * original prefixes and inherited declarations also preserves QName-valued XML. */
typedef struct pair { char *name, *value; struct pair *next; } pair;
typedef struct node {
    char *name;                 /* NULL for character data */
    buffer data;
    pair *attrs, *decls;
    struct node *parent, *child, *last, *next;
} node;
typedef struct {
    XML_Parser parser;
    node *root, *cur;
    pair *decls;
    unsigned depth, nodes, attrs;
    int error;
} xml_doc;
static void pairs_free(pair *p)
{
    while (p) { pair *next = p->next; free(p->name); free(p->value); free(p); p = next; }
}
static void nodes_free(node *n)
{
    while (n) {
        node *next = n->next;
        nodes_free(n->child);
        pairs_free(n->attrs);
        pairs_free(n->decls);
        free(n->name);
        free(n->data.s);
        free(n);
        n = next;
    }
}
static void xml_abort(xml_doc *d, int status)
{
    if (!d->error) { d->error = status; XML_StopParser(d->parser, XML_FALSE); }
}
static pair *xml_pair(xml_doc *d, pair *tail, const char *name, const char *value)
{
    if (d->error) return tail;
    if (++d->attrs > XML_ATTR_MAX || strlen(name) > XML_NAME_MAX) {
        xml_abort(d, 400);
        return tail;
    }
    pair *p = calloc(1, sizeof(*p));
    if (p) { p->name = strdup(name); p->value = strdup(value); }
    if (!p || !p->name || !p->value) {
        pairs_free(p);
        xml_abort(d, 507);
        return tail;
    }
    p->next = tail;
    return p;
}
static node *xml_node(xml_doc *d, const char *name)
{
    if (++d->nodes > XML_NODES_MAX || (name && strlen(name) > XML_NAME_MAX)) {
        xml_abort(d, 400);
        return NULL;
    }
    node *n = calloc(1, sizeof(*n));
    if (!n || (name && !(n->name = strdup(name)))) {
        free(n);
        xml_abort(d, 507);
        return NULL;
    }
    n->data.limit = XML_BODY_MAX * 2u; /* UTF-8 output from other accepted encodings */
    n->parent = d->cur;
    if (d->cur) {
        if (d->cur->last) d->cur->last->next = n;
        else d->cur->child = n;
        d->cur->last = n;
    } else d->root = n;
    return n;
}
static void XMLCALL xml_ns(void *arg, const char *prefix, const char *uri)
{
    xml_doc *d = arg;
    d->decls = xml_pair(d, d->decls, prefix ? prefix : "", uri ? uri : "");
}
static void XMLCALL xml_start(void *arg, const char *name, const char **attrs)
{
    xml_doc *d = arg;
    if (d->error) return;
    if (++d->depth > XML_DEPTH_MAX) { xml_abort(d, 400); return; }
    node *n = xml_node(d, name);
    if (!n) return;
    d->cur = n;
    n->decls = d->decls;
    d->decls = NULL;
    for (; *attrs && !d->error; attrs += 2) n->attrs = xml_pair(d, n->attrs, attrs[0], attrs[1]);
}
static void XMLCALL xml_end(void *arg, const char *name)
{
    xml_doc *d = arg;
    (void)name;
    if (!d->error) { d->cur = d->cur->parent; --d->depth; }
}
static void XMLCALL xml_chars(void *arg, const char *value, int len)
{
    xml_doc *d = arg;
    if (d->error || !d->cur) return;
    node *n = d->cur->last;
    if (!n || n->name) n = xml_node(d, NULL);
    if (n) {
        bytes(&n->data, value, (size_t)len);
        if (n->data.bad) xml_abort(d, 507);
    }
}
static void XMLCALL xml_dtd(void *arg, const char *name, const char *sysid,
                            const char *pubid, int internal)
{
    (void)name; (void)sysid; (void)pubid; (void)internal;
    xml_abort(arg, 400);
}
static int parse_xml(const nd_request *r, node **out)
{
    *out = NULL;
    if (!r->body_len || !r->body) return 400;
    if (r->body_len > XML_BODY_MAX) return 413;
    xml_doc d = {0};
    d.parser = XML_ParserCreateNS(NULL, NS_SEP);
    if (!d.parser) return 507;
    XML_SetUserData(d.parser, &d);
    XML_SetReturnNSTriplet(d.parser, 1);
    XML_SetNamespaceDeclHandler(d.parser, xml_ns, NULL);
    XML_SetElementHandler(d.parser, xml_start, xml_end);
    XML_SetCharacterDataHandler(d.parser, xml_chars);
    XML_SetStartDoctypeDeclHandler(d.parser, xml_dtd);
    XML_SetParamEntityParsing(d.parser, XML_PARAM_ENTITY_PARSING_NEVER);
    if (!XML_Parse(d.parser, (const char *)r->body, (int)r->body_len, XML_TRUE) && !d.error)
        d.error = XML_GetErrorCode(d.parser) == XML_ERROR_NO_MEMORY ? 507 : 400;
    XML_ParserFree(d.parser);
    pairs_free(d.decls);
    if (d.error) nodes_free(d.root);
    else *out = d.root;
    return d.error;
}

typedef struct { const char *ns, *local, *prefix; size_t ns_len, local_len; } qname;
static qname split_name(const char *name)
{
    qname q = { .ns = "", .local = name, .local_len = strlen(name) };
    const char *first = strchr(name, NS_SEP);
    if (first) {
        q.ns = name;
        q.ns_len = (size_t)(first - name);
        q.local = first + 1;
        const char *second = strchr(q.local, NS_SEP);
        q.prefix = second ? second + 1 : NULL;
        q.local_len = second ? (size_t)(second - q.local) : strlen(q.local);
    }
    return q;
}
static int equal_span(const char *s, size_t n, const char *lit)
{
    return n == strlen(lit) && !memcmp(s, lit, n);
}
static int dav(const node *n, const char *local)
{
    if (!n || !n->name) return 0;
    qname q = split_name(n->name);
    return equal_span(q.ns, q.ns_len, "DAV:") && equal_span(q.local, q.local_len, local);
}
static int whitespace_children(const node *n)
{
    for (const node *p = n->child; p; p = p->next)
        if (!p->name && p->data.s && strspn(p->data.s, " \t\r\n") != p->data.n) return 0;
    return 1;
}
static void qualified(buffer *b, const char *name)
{
    qname q = split_name(name);
    if (q.prefix) { text(b, q.prefix); text(b, ":"); }
    bytes(b, q.local, q.local_len);
}
static void declaration(buffer *b, const char *prefix, const char *uri)
{
    text(b, " xmlns");
    if (*prefix) { text(b, ":"); text(b, prefix); }
    text(b, "=\""); escape(b, uri, 1); text(b, "\"");
}
static const char *language(const node *n)
{
    for (const pair *p = n->attrs; p; p = p->next)
        if (!strcmp(p->name, XML_LANG)) return p->value;
    return NULL;
}
static void element(buffer *b, const node *n, int root)
{
    if (!n->name) { if (n->data.s) escape(b, n->data.s, 0); return; }
    text(b, "<"); qualified(b, n->name);
    if (root) {
        /* Emit only the nearest binding for each prefix, including the default. */
        int have_default = 0;
        for (const node *a = n; a; a = a->parent) {
            for (const pair *d = a->decls; d; d = d->next) {
                int shadowed = 0;
                for (const node *inner = n; inner != a && !shadowed; inner = inner->parent)
                    for (const pair *e = inner->decls; e; e = e->next)
                        if (!strcmp(e->name, d->name)) { shadowed = 1; break; }
                if (!shadowed) {
                    if (!*d->name) have_default = 1;
                    declaration(b, d->name, d->value);
                }
            }
        }
        if (!have_default) declaration(b, "", "");
        if (!language(n)) {
            for (const node *a = n->parent; a; a = a->parent) {
                const char *lang = language(a);
                if (lang) { text(b, " xml:lang=\""); escape(b, lang, 1); text(b, "\""); break; }
            }
        }
    } else {
        for (const pair *d = n->decls; d; d = d->next) declaration(b, d->name, d->value);
    }
    for (const pair *p = n->attrs; p; p = p->next) {
        text(b, " "); qualified(b, p->name); text(b, "=\"");
        escape(b, p->value, 1); text(b, "\"");
    }
    if (!n->child) { text(b, "/>"); return; }
    text(b, ">");
    for (const node *p = n->child; p; p = p->next) element(b, p, 0);
    text(b, "</"); qualified(b, n->name); text(b, ">");
}
static void property_name(buffer *b, const char *ns, const char *local)
{
    text(b, "<");
    if (!strcmp(ns, "http://www.w3.org/XML/1998/namespace")) {
        text(b, "xml:"); text(b, local);
    } else {
        text(b, local); declaration(b, "", ns);
    }
    text(b, "/>");
}

/* Metadata is process-local. Readers take meta_mu only to copy/serialize state;
 * the dispatcher is the sole writer, so it may also inspect state unlocked. */
typedef struct lock {
    char *path, *owner;
    char token[46];
    double until;
    int shared, infinite, collection;
    struct lock *next;
} lock;
typedef struct prop {
    char *path, *ns, *local, *value;
    size_t cost;
    struct prop *next;
} prop;
static pthread_mutex_t meta_mu = PTHREAD_MUTEX_INITIALIZER;
static lock *locks;
static unsigned lock_count;
static prop *props;
static size_t prop_count, prop_cost;
static struct {
    char src[PATH_MAX_BYTES + 1], dst[PATH_MAX_BYTES + 1];
    int move, depth_zero, valid;
    prop *items;
} pending;

static int within(const char *root, const char *path)
{
    size_t len = strlen(root);
    if (len == 1 && root[0] == '/') return path[0] == '/';
    return !strncmp(root, path, len) && (!path[len] || path[len] == '/');
}
static int covers(const lock *l, const char *path)
{
    return l->infinite && l->collection ? within(l->path, path) : !strcmp(l->path, path);
}
static int parent_path(const char *path, char *out)
{
    const char *slash = strrchr(path, '/');
    if (!slash || !strcmp(path, "/")) return 0;
    size_t n = slash == path ? 1u : (size_t)(slash - path);
    memcpy(out, path, n); out[n] = 0;
    return 1;
}
static double now_seconds(void)
{
    struct timespec t;
    if (clock_gettime(CLOCK_MONOTONIC, &t)) return 0;
    return (double)t.tv_sec + (double)t.tv_nsec / 1000000000.0;
}
static void lock_free(lock *l) { free(l->path); free(l->owner); free(l); }
static void lock_remove(lock **link)
{
    lock *old = *link;
    *link = old->next;
    --lock_count;
    lock_free(old);
}
static void prune(double now)
{
    pthread_mutex_lock(&meta_mu);
    lock **p = &locks;
    while (*p) {
        if ((*p)->until <= now) lock_remove(p);
        else p = &(*p)->next;
    }
    pthread_mutex_unlock(&meta_mu);
}
static void prop_free(prop *p)
{
    free(p->path); free(p->ns); free(p->local); free(p->value); free(p);
}
static void props_free(prop *p)
{
    while (p) { prop *next = p->next; prop_free(p); p = next; }
}
static void prop_remove(prop **p)
{
    prop *old = *p;
    *p = old->next;
    --prop_count; prop_cost -= old->cost;
    prop_free(old);
}
static void prop_add(prop *p)
{
    p->next = props; props = p;
    ++prop_count; prop_cost += p->cost;
}
static prop *prop_new(const char *path, const char *ns, const char *local, char *value)
{
    if (!value) return NULL;
    prop *p = calloc(1, sizeof(*p));
    if (!p) { free(value); return NULL; }
    p->value = value;
    p->path = strdup(path); p->ns = strdup(ns); p->local = strdup(local);
    if (!p->path || !p->ns || !p->local) { prop_free(p); return NULL; }
    p->cost = sizeof(*p) + strlen(path) + strlen(ns) + strlen(local) + strlen(value) + 4;
    return p;
}
static void pending_clear(void)
{
    props_free(pending.items);
    pending.items = NULL; pending.valid = 0;
}

static void active_xml(buffer *b, const lock *l, double now)
{
    text(b, "<D:activelock><D:locktype><D:write/></D:locktype><D:lockscope>");
    text(b, l->shared ? "<D:shared/>" : "<D:exclusive/>");
    text(b, "</D:lockscope><D:depth>");
    text(b, l->infinite ? "infinity" : "0");
    text(b, "</D:depth>");
    if (l->owner) text(b, l->owner);
    double left = l->until - now;
    unsigned remaining = left > 0 ? (unsigned)left : 0;
    if (left > remaining) ++remaining;
    char timeout[80];
    snprintf(timeout, sizeof(timeout), "<D:timeout>Second-%u</D:timeout>", remaining);
    text(b, timeout);
    text(b, "<D:locktoken><D:href>"); text(b, l->token);
    text(b, "</D:href></D:locktoken><D:lockroot>"); href(b, l->path, l->collection);
    text(b, "</D:lockroot></D:activelock>");
}
int nd_meta_property(const char *path, const char *ns, const char *local,
                     int names_only, char **xml)
{
    buffer b = { .limit = PROP_BYTES_MAX };
    *xml = NULL;
    if (!ns) ns = "";
    if (!strcmp(ns, "DAV:") && !strcmp(local, "supportedlock")) {
        if (names_only) property_name(&b, ns, local);
        else text(&b, DAV_ROOT("supportedlock")
              "<D:lockentry><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry>"
              "<D:lockentry><D:lockscope><D:shared/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockentry>"
              DAV_CLOSE("supportedlock"));
    } else if (!strcmp(ns, "DAV:") && !strcmp(local, "lockdiscovery")) {
        if (names_only) property_name(&b, ns, local);
        else {
            pthread_mutex_lock(&meta_mu);
            double now = now_seconds();
            text(&b, DAV_ROOT("lockdiscovery"));
            for (const lock *l = locks; l; l = l->next)
                if (l->until > now && covers(l, path)) active_xml(&b, l, now);
            text(&b, DAV_CLOSE("lockdiscovery"));
            pthread_mutex_unlock(&meta_mu);
        }
    } else {
        pthread_mutex_lock(&meta_mu);
        const prop *p = props;
        for (; p; p = p->next) {
            if (!strcmp(p->path, path) && !strcmp(p->ns, ns) && !strcmp(p->local, local)) {
                if (names_only) property_name(&b, ns, local);
                else text(&b, p->value);
                break;
            }
        }
        int found = p != NULL;
        pthread_mutex_unlock(&meta_mu);
        if (!found) return 0;
    }
    *xml = take(&b);
    return *xml ? 1 : -1;
}
int nd_meta_all(const char *path, int names_only, char **xml)
{
    buffer b = { .limit = PROP_BYTES_MAX };
    pthread_mutex_lock(&meta_mu);
    for (const prop *p = props; p; p = p->next) {
        if (strcmp(p->path, path)) continue;
        if (names_only) property_name(&b, p->ns, p->local);
        else text(&b, p->value);
    }
    pthread_mutex_unlock(&meta_mu);
    *xml = take(&b);
    return *xml ? 0 : -1;
}

/* If URI validation is local only: no DNS, forwarding headers or network IO.
 * Native transport is plain HTTP. Match Host including its effective port. */
typedef struct {
    const char *host;
    size_t len;
    unsigned port;
    int ipv6;
    struct in6_addr addr;
} authority;
static int parse_authority(const char *p, size_t n, authority *a)
{
    const char *end = p + n, *host_end;
    *a = (authority){ .host = p, .port = 80 };
    if (p == end) return 0;
    if (*p == '[') {
        ++p;
        host_end = memchr(p, ']', (size_t)(end - p));
        if (!host_end || (size_t)(host_end - p) >= INET6_ADDRSTRLEN) return 0;
        char addr[INET6_ADDRSTRLEN];
        memcpy(addr, p, (size_t)(host_end - p)); addr[host_end - p] = 0;
        if (inet_pton(AF_INET6, addr, &a->addr) != 1) return 0;
        a->ipv6 = 1;
        p = host_end + 1;
    } else {
        while (p != end && (alpha(*p) || digit(*p) || *p == '.' || *p == '-')) ++p;
        if (p == a->host) return 0;
        a->len = (size_t)(p - a->host);
    }
    if (p == end) return 1;
    if (*p++ != ':' || p == end) return 0;
    unsigned port = 0;
    while (p != end && digit(*p)) {
        port = port * 10 + (unsigned)(*p++ - '0');
        if (port > 65535) return 0;
    }
    if (p != end || !port) return 0;
    a->port = port;
    return 1;
}
static int origin(const nd_request *r, const char *p, size_t n)
{
    const char *host = nd_header(r, "Host");
    if (!host) return 0;
    while (ows(*host)) ++host;
    size_t len = strlen(host);
    while (len && ows(host[len - 1])) --len;
    authority a, b;
    if (!parse_authority(p, n, &a) || !parse_authority(host, len, &b) ||
        a.port != b.port || a.ipv6 != b.ipv6) return 0;
    if (a.ipv6) return !memcmp(&a.addr, &b.addr, sizeof(a.addr));
    return a.len == b.len && !strncasecmp(a.host, b.host, a.len);
}
static int hexval(unsigned char c)
{
    if (digit(c)) return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}
static int utf8_valid(const char *path, size_t n)
{
    const unsigned char *s = (const unsigned char *)path;
    for (size_t i = 0; i < n;) {
        unsigned c = s[i++];
        if (c < 0x80) continue;
        unsigned rest, low = 0x80, high = 0xbf;
        if (c >= 0xc2 && c <= 0xdf) rest = 1;
        else if (c >= 0xe0 && c <= 0xef) {
            rest = 2;
            if (c == 0xe0) low = 0xa0;
            if (c == 0xed) high = 0x9f;
        } else if (c >= 0xf0 && c <= 0xf4) {
            rest = 3;
            if (c == 0xf0) low = 0x90;
            if (c == 0xf4) high = 0x8f;
        } else return 0;
        if (rest > n - i || s[i] < low || s[i] > high) return 0;
        if (c == 0xef && s[i] == 0xbf && s[i + 1] >= 0xbe) return 0;
        for (i++; --rest; i++) if ((s[i] & 0xc0u) != 0x80u) return 0;
    }
    return 1;
}
static int dot_segment(const char *p, size_t n)
{
    return (n == 1 && p[0] == '.') || (n == 2 && p[0] == '.' && p[1] == '.');
}
static int pchar(unsigned char c)
{
    return c && (unreserved(c) || strchr("!$&'()*+,;=:@", c));
}
static int tagged_path(const nd_request *r, const char *p, size_t n, char *out)
{
    const char *end = p + n;
    if (n >= 7 && !strncasecmp(p, "http://", 7)) {
        p += 7;
        const char *start = p;
        while (p < end && *p != '/' && *p != '?' && *p != '#') ++p;
        if (!origin(r, start, (size_t)(p - start))) return 0;
        if (p == end || *p == '?') {
            out[0] = '/'; out[1] = 0;
            goto query;
        }
    }
    if (p == end || *p++ != '/') return 0;
    size_t len = 1, seg = 1;
    out[0] = '/';
    while (p < end && *p != '?') {
        unsigned char c = (unsigned char)*p++;
        if (c == '/') {
            if (len == seg || len - seg > 255 || dot_segment(out + seg, len - seg) || len == PATH_MAX_BYTES) return 0;
            out[len++] = '/'; seg = len;
            continue;
        }
        if (c == '%') {
            if (end - p < 2) return 0;
            int h = hexval(p[0]), l = hexval(p[1]);
            if (h < 0 || l < 0) return 0;
            c = (unsigned char)(h * 16 + l); p += 2;
        } else if (!pchar(c)) return 0;
        if (c < 0x20 || c == 0x7f || c == '/' || c == '\\' || len == PATH_MAX_BYTES) return 0;
        out[len++] = (char)c;
    }
    if (len - seg > 255 || dot_segment(out + seg, len - seg) || !utf8_valid(out, len)) return 0;
    if (len > 1 && out[len - 1] == '/') --len;
    out[len] = 0;
query:
    /* Like the dispatcher, validate query syntax but key by path only. */
    while (p < end) {
        unsigned char c = (unsigned char)*p++;
        if (c == '%') {
            if (end - p < 2 || hexval(p[0]) < 0 || hexval(p[1]) < 0) return 0;
            p += 2;
        } else if (c != '?' && c != '/' && !pchar(c)) return 0;
    }
    return 1;
}

/* RFC 4918 section 10.4: conditions AND within each list; lists OR, even
 * across tagged groups. Token submission is separate from list truth. */
typedef struct { const char *s; size_t n; int negated; } token;
typedef struct { token tokens[IF_TERMS_MAX]; unsigned count; } submission;
static void skip_ows(const char **p) { while (ows(**p)) ++*p; }
static int angle(const char **p, const char **value, size_t *len)
{
    if (**p != '<') return 0;
    *value = ++*p;
    while (**p && **p != '>') {
        unsigned char c = (unsigned char)**p;
        if (c <= 0x20 || c >= 0x7f || c == '<' || c == '"' || c == '\\') return 0;
        ++*p;
    }
    if (**p != '>' || *p == *value) return 0;
    *len = (size_t)(*p - *value); ++*p;
    return 1;
}
static int token_uri(const char *s, size_t n)
{
    size_t i = 1;
    if (!n || !alpha(s[0])) return 0;
    while (i < n && (alpha(s[i]) || digit(s[i]) || s[i] == '+' || s[i] == '-' || s[i] == '.')) ++i;
    return i < n && s[i] == ':';
}
static int entity_tag(const char **p, const char **value, size_t *len)
{
    if (**p != '[') return 0;
    ++*p;
    if (!strncmp(*p, "W/", 2)) *p += 2; /* weak comparison against native SHA ETags */
    if (**p != '"') return 0;
    *value = ++*p;
    while (**p && **p != '"') {
        unsigned char c = (unsigned char)**p;
        if (c <= 0x20 || c == 0x7f) return 0;
        ++*p;
    }
    if (**p != '"' || (*p)[1] != ']') return 0;
    *len = (size_t)(*p - *value); *p += 2;
    return 1;
}
static int lookup(const char *path, int *is_collection, char *sha)
{
    nd_listing l = {0};
    int status = nd_lookup(path, 0, &l);
    if (status) return status;
    if (is_collection) *is_collection = l.self.collection;
    if (sha) {
        const char *hash = l.self.sha;
        sha[0] = 0;
        if (!l.self.collection && hash && strlen(hash) == 64) {
            size_t i = 0;
            while (i < 64 && hexval(hash[i]) >= 0) ++i;
            if (i == 64) memcpy(sha, hash, 65);
        }
    }
    nd_free(&l);
    return 0;
}
static int check_if(const nd_request *r, const char *path, submission *sub)
{
    const char *p = nd_header(r, "If");
    sub->count = 0;
    if (!p) return 0;
    if (strlen(p) > IF_MAX) return 400;
    skip_ows(&p);
    int tagged = *p == '<', any = 0, lookup_error = 0;
    unsigned groups = 0, terms = 0;
    do {
        const char *resource = path;
        char decoded[PATH_MAX_BYTES + 1];
        if (tagged) {
            const char *raw;
            size_t n;
            if (++groups > IF_TAGS_MAX || !angle(&p, &raw, &n) || !tagged_path(r, raw, n, decoded)) return 400;
            resource = decoded;
            skip_ows(&p);
        }
        if (*p != '(') return 400;
        int queried = 0, exists = 0;
        char sha[65] = "";
        do {
            ++p; skip_ows(&p);
            int all = 1;
            do {
                if (++terms > IF_TERMS_MAX) return 400;
                int negated = !strncmp(p, "Not", 3) && (ows(p[3]) || p[3] == '<' || p[3] == '[');
                if (negated) { p += 3; skip_ows(&p); }
                const char *value;
                size_t len;
                int is_token = *p == '<';
                if (is_token) {
                    if (!angle(&p, &value, &len) || !token_uri(value, len)) return 400;
                    sub->tokens[sub->count++] = (token){ value, len, negated };
                } else if (!entity_tag(&p, &value, &len)) return 400;
                int match = 0;
                const lock *l = locks;
                if (is_token)
                    while (l && (!equal_span(value, len, l->token) || !covers(l, resource))) l = l->next;
                if (!queried && (!is_token || l)) {
                    queried = 1;
                    int status = lookup(resource, NULL, sha);
                    if (status && status != 404) lookup_error = status;
                    exists = !status;
                }
                if (exists) match = is_token ? l != NULL : *sha && equal_span(value, len, sha);
                if (match == negated) all = 0;
                skip_ows(&p);
            } while (*p && *p != ')');
            if (*p != ')') return 400;
            any |= all;
            ++p; skip_ows(&p);
        } while (*p == '(');
    } while (tagged && *p);
    if (*p) return 400;
    if (lookup_error) return lookup_error;
    return any ? 0 : 412;
}
static int submitted(const submission *sub, const lock *l)
{
    for (unsigned i = 0; i < sub->count; i++)
        if (equal_span(sub->tokens[i].s, sub->tokens[i].n, l->token)) return 1;
    return 0;
}
static int permitted(const submission *sub, const char *path, int direct)
{
    int locked = 0;
    for (const lock *l = locks; l; l = l->next) {
        if (direct ? strcmp(l->path, path) != 0 : !covers(l, path)) continue;
        locked = 1;
        if (submitted(sub, l)) return 1;
    }
    return !locked;
}
static int descendants_permitted(const submission *sub, const char *root)
{
    for (const lock *l = locks; l; l = l->next)
        if (strcmp(root, l->path) && within(root, l->path) && !permitted(sub, l->path, 1)) return 0;
    return 1;
}

/* Reserve property copies/renames before the store commits. after() has no error
 * return, so it must not allocate or silently drop properties on exhaustion. */
static int stage_transfer(const char *src, const char *dst, int move, int shallow)
{
    if (within(src, dst) || within(dst, src)) return 403;
    size_t len = strlen(dst), from = strlen(src);
    size_t count = prop_count, cost = prop_cost;
    for (const prop *p = props; p; p = p->next) {
        if (within(dst, p->path) || (move && within(src, p->path))) {
            --count; cost -= p->cost;
        }
    }
    for (const prop *p = props; p; p = p->next) {
        if (!(shallow ? !strcmp(src, p->path) : within(src, p->path))) continue;
        const char *tail = p->path + from;
        char path[PATH_MAX_BYTES + 1];
        if (len + strlen(tail) > PATH_MAX_BYTES) { pending_clear(); return 414; }
        memcpy(path, dst, len); strcpy(path + len, tail);
        prop *copy = prop_new(path, p->ns, p->local, strdup(p->value));
        if (!copy) { pending_clear(); return 507; }
        copy->next = pending.items; pending.items = copy;
        cost += copy->cost;
        if (++count > PROP_MAX || cost > PROP_BYTES_MAX) { pending_clear(); return 507; }
    }
    strcpy(pending.src, src); strcpy(pending.dst, dst);
    pending.move = move; pending.depth_zero = shallow; pending.valid = 1;
    return 0;
}
int nd_meta_check(const nd_request *r, const char *path, const char *destination)
{
    const char *method = r->method;
    int copy = !strcmp(method, "COPY"), move = !strcmp(method, "MOVE");
    int deletion = !strcmp(method, "DELETE"), put = !strcmp(method, "PUT");
    int mkcol = !strcmp(method, "MKCOL"), edit = !strcmp(method, "PROPPATCH") || !strcmp(method, "POST");
    if (strlen(path) > PATH_MAX_BYTES || (destination && strlen(destination) > PATH_MAX_BYTES)) return 414;
    if (copy || move || deletion || put || mkcol || edit) pending_clear();
    prune(now_seconds());
    submission sub;
    int status = check_if(r, path, &sub);
    if (status) return status;
    const char *depth = NULL;
    if (copy || move) {
        if (!destination) return 400;
        const char *overwrite = nd_header(r, "Overwrite");
        depth = nd_header(r, "Depth");
        if (depth && !header_word(depth, "0", 0) && !header_word(depth, "infinity", 1)) return 400;
        if (overwrite && !header_word(overwrite, "F", 0) && !header_word(overwrite, "T", 0)) return 400;
        if (header_word(overwrite, "F", 0)) {
            status = lookup(destination, NULL, NULL);
            if (!status) return 412;
            if (status != 404) return status;
        }
    }
    char parent[PATH_MAX_BYTES + 1];
    if (move || deletion || put || mkcol || edit) {
        if (!permitted(&sub, path, 0)) return 423;
        if ((move || deletion) &&
            (!permitted(&sub, path, 1) || !descendants_permitted(&sub, path))) return 423;
        if ((move || deletion || put || mkcol) && parent_path(path, parent) && !permitted(&sub, parent, 0)) {
            if (!put) return 423;
            /* Updating a file in place doesn't change its parent's membership. */
            status = lookup(path, NULL, NULL);
            if (status) return status == 404 ? 423 : status;
        }
    }
    if (copy || move) {
        if (!permitted(&sub, destination, 0) || !permitted(&sub, destination, 1) ||
            !descendants_permitted(&sub, destination) ||
            (parent_path(destination, parent) && !permitted(&sub, parent, 0))) return 423;
        return stage_transfer(path, destination, move, copy && header_word(depth, "0", 0));
    }
    return 0;
}
void nd_meta_after(const char *method, const char *src, const char *dst, int depth_zero)
{
    int move = !strcmp(method, "MOVE"), copy = !strcmp(method, "COPY");
    int deletion = !strcmp(method, "DELETE");
    if (!move && !copy && !deletion) return;
    if (!deletion && (!dst || !pending.valid || strcmp(src, pending.src) || strcmp(dst, pending.dst) ||
                     move != pending.move || (copy && !!depth_zero != pending.depth_zero))) return;
    /* Locks are not moved/copied. Preserve destination locks at URLs that still
     * resolve; a removed destination descendant must lose its direct lock. */
    lock *removed[LOCK_MAX];
    struct { lock *item; int collection; } mapped[LOCK_MAX];
    size_t n = 0, maps = 0;
    for (lock *l = locks; l; l = l->next) {
        if ((move || deletion) && within(src, l->path)) { removed[n++] = l; continue; }
        if ((move || copy) && within(dst, l->path)) {
            int coll;
            int status = lookup(l->path, &coll, NULL);
            if (status == 404) removed[n++] = l;
            else if (!status) {
                mapped[maps].item = l; mapped[maps++].collection = coll;
            }
        }
    }
    pthread_mutex_lock(&meta_mu);
    for (size_t i = 0; i < maps; ++i) mapped[i].item->collection = mapped[i].collection;
    lock **l = &locks;
    size_t next = 0;
    while (*l && next < n) {
        if (*l == removed[next]) { lock_remove(l); ++next; }
        else l = &(*l)->next;
    }
    prop **p = &props;
    while (*p) {
        if (((move || deletion) && within(src, (*p)->path)) ||
            ((move || copy) && within(dst, (*p)->path))) prop_remove(p);
        else p = &(*p)->next;
    }
    if (move || copy) {
        while (pending.items) {
            prop *item = pending.items; pending.items = item->next; prop_add(item);
        }
        pending.valid = 0;
    }
    pthread_mutex_unlock(&meta_mu);
}

static int reply(nd_conn *c, int status, char *xml, const char *extra)
{
    if (!xml) return nd_begin(c, status, NULL, 0, extra);
    size_t len = strlen(xml);
    int result = nd_begin(c, status, "application/xml; charset=utf-8", len, extra);
    if (!result) result = nd_write(c, xml, len);
    free(xml);
    return result;
}
static int xml_reply(nd_conn *c, int status, buffer *body, const char *extra)
{
    char *xml = take(body);
    return xml ? reply(c, status, xml, extra) : reply(c, 507, NULL, NULL);
}
static int lock_mismatch(nd_conn *c, int status)
{
    buffer b = { .limit = 256 };
    text(&b, DAV_ROOT("error") "<D:lock-token-matches-request-uri/>" DAV_CLOSE("error"));
    return xml_reply(c, status, &b, NULL);
}
static int lock_conflict(nd_conn *c, const char *path, int collection, const lock *l, int child)
{
    buffer b = { .limit = XML_VALUE_MAX };
    if (child) {
        text(&b, DAV_ROOT("multistatus") "<D:response>"); href(&b, l->path, l->collection);
        text(&b, "<D:status>HTTP/1.1 423 Locked</D:status><D:error><D:no-conflicting-lock/></D:error>"
                 "</D:response><D:response>"); href(&b, path, collection);
        text(&b, "<D:status>HTTP/1.1 424 Failed Dependency</D:status></D:response>" DAV_CLOSE("multistatus"));
    } else {
        text(&b, DAV_ROOT("error") "<D:no-conflicting-lock>"); href(&b, l->path, l->collection);
        text(&b, "</D:no-conflicting-lock>" DAV_CLOSE("error"));
    }
    return xml_reply(c, child ? 207 : 423, &b, NULL);
}
static int timeout(const nd_request *r, int fallback)
{
    const char *s = nd_header(r, "Timeout");
    if (!s || strlen(s) > IF_MAX) return fallback;
    while (*s) {
        skip_ows(&s);
        const char *end = strchr(s, ',');
        if (!end) end = s + strlen(s);
        const char *last = end;
        while (last > s && ows(last[-1])) --last;
        if (last - s == 8 && !strncasecmp(s, "Infinite", 8)) return TIME_MAX;
        if (last - s > 7 && !strncasecmp(s, "Second-", 7)) {
            const char *p = s + 7;
            unsigned n = 0;
            for (; p != last && digit(*p); ++p) {
                if (n < TIME_MAX) n = n * 10 + (unsigned)(*p - '0');
            }
            if (p == last) return n > TIME_MAX ? TIME_MAX : n ? (int)n : 1;
        }
        s = *end ? end + 1 : end;
    }
    return fallback;
}
static int new_token(char *out, size_t cap)
{
    unsigned char b[16];
    int fd = open("/dev/urandom", O_RDONLY | O_CLOEXEC);
    if (fd < 0) return 0;
    size_t n = 0;
    while (n < sizeof(b)) {
        ssize_t got = read(fd, b + n, sizeof(b) - n);
        if (got < 0 && errno == EINTR) continue;
        if (got <= 0) { close(fd); return 0; }
        n += (size_t)got;
    }
    close(fd);
    b[6] = (b[6] & 0x0f) | 0x40; b[8] = (b[8] & 0x3f) | 0x80;
    snprintf(out, cap, "urn:uuid:%02x%02x%02x%02x-%02x%02x-%02x%02x-%02x%02x-%02x%02x%02x%02x%02x%02x",
             (unsigned)b[0], (unsigned)b[1], (unsigned)b[2], (unsigned)b[3], (unsigned)b[4], (unsigned)b[5],
             (unsigned)b[6], (unsigned)b[7], (unsigned)b[8], (unsigned)b[9], (unsigned)b[10],
             (unsigned)b[11], (unsigned)b[12], (unsigned)b[13], (unsigned)b[14], (unsigned)b[15]);
    return 1;
}
static int lock_info(const nd_request *r, int *shared, char **owner)
{
    node *root;
    int status = parse_xml(r, &root);
    if (status) return status;
    int have_scope = 0, have_type = 0;
    const node *owner_node = NULL;
    if (!dav(root, "lockinfo") || !whitespace_children(root)) status = 400;
    for (const node *p = root->child; p && !status; p = p->next) {
        const int scope = dav(p, "lockscope"), type = dav(p, "locktype");
        if (scope || type) {
            int found = 0;
            if (!whitespace_children(p) || (scope ? have_scope++ : have_type++)) { status = 400; break; }
            for (const node *q = p->child; q; q = q->next) {
                if (scope ? (dav(q, "exclusive") || dav(q, "shared")) : dav(q, "write")) {
                    if (found++ || !whitespace_children(q)) { status = 400; break; }
                    if (scope) *shared = dav(q, "shared");
                }
            }
            if (!found) status = 400;
        } else if (dav(p, "owner")) {
            if (owner_node) status = 400;
            owner_node = p;
        }
    }
    if (!have_scope || !have_type) status = 400;
    if (!status && owner_node) {
        buffer b = { .limit = XML_OWNER_MAX };
        element(&b, owner_node, 1);
        if (!(*owner = take(&b))) status = 507;
    }
    nodes_free(root);
    return status;
}
static char *lock_xml(const lock *l, double now)
{
    buffer b = { .limit = XML_VALUE_MAX };
    text(&b, DAV_ROOT("prop") "<D:lockdiscovery>");
    active_xml(&b, l, now);
    text(&b, "</D:lockdiscovery>" DAV_CLOSE("prop"));
    return take(&b);
}
static int do_lock(nd_conn *c, const nd_request *r, const char *path)
{
    submission sub;
    int status = check_if(r, path, &sub);
    if (status) return status == 412 && !r->body_len ? lock_mismatch(c, status) : reply(c, status, NULL, NULL);
    if (!r->body_len) {
        if (!nd_header(r, "If")) return reply(c, 400, NULL, NULL);
        if (sub.count != 1 || sub.tokens[0].negated) return reply(c, 400, NULL, NULL);
        lock *l = locks;
        while (l && !equal_span(sub.tokens[0].s, sub.tokens[0].n, l->token)) l = l->next;
        int exists = lookup(path, NULL, NULL);
        if (exists && exists != 404) return reply(c, exists, NULL, NULL);
        if (!l || !covers(l, path) || exists) return lock_mismatch(c, 412);
        double now = now_seconds();
        if (l->until <= now) return lock_mismatch(c, 412);
        int duration = timeout(r, TIME_DEFAULT);
        lock refreshed = *l;
        refreshed.until = now + duration;
        char *xml = lock_xml(&refreshed, now);
        if (!xml) return reply(c, 507, NULL, NULL);
        pthread_mutex_lock(&meta_mu); l->until = refreshed.until; pthread_mutex_unlock(&meta_mu);
        char extra[64]; snprintf(extra, sizeof(extra), "Timeout: Second-%d\r\n", duration);
        return reply(c, 200, xml, extra);
    }
    const char *depth = nd_header(r, "Depth");
    int infinite = !depth || header_word(depth, "infinity", 1), shared = 0;
    if (!infinite && !header_word(depth, "0", 0)) return reply(c, 400, NULL, NULL);
    char *owner = NULL;
    status = lock_info(r, &shared, &owner);
    if (status) return reply(c, status, NULL, NULL);
    int collection = 0;
    status = lookup(path, &collection, NULL);
    int missing = status == 404;
    if (status && !missing) { free(owner); return reply(c, status, NULL, NULL); }
    prune(now_seconds());
    for (const lock *l = locks; l; l = l->next) {
        if (shared && l->shared) continue;
        if (covers(l, path)) { free(owner); return lock_conflict(c, path, collection, l, 0); }
    }
    if (collection && infinite) {
        for (const lock *l = locks; l; l = l->next) {
            if ((!shared || !l->shared) && within(path, l->path)) {
                free(owner); return lock_conflict(c, path, collection, l, 1);
            }
        }
    }
    if (missing) {
        char parent[PATH_MAX_BYTES + 1];
        if (parent_path(path, parent) && !permitted(&sub, parent, 0)) {
            free(owner); return reply(c, 423, NULL, NULL);
        }
    }
    if (lock_count >= LOCK_MAX) { free(owner); return reply(c, 507, NULL, NULL); }
    lock *l = calloc(1, sizeof(*l));
    if (!l) { free(owner); return reply(c, 507, NULL, NULL); }
    l->owner = owner;
    l->path = strdup(path);
    l->infinite = infinite; l->shared = shared; l->collection = collection;
    if (!l->path || !new_token(l->token, sizeof(l->token))) { lock_free(l); return reply(c, 507, NULL, NULL); }
    double now = now_seconds();
    int duration = timeout(r, TIME_DEFAULT);
    l->until = now + duration;
    char *xml = lock_xml(l, now);
    if (!xml) { lock_free(l); return reply(c, 507, NULL, NULL); }
    if (missing && (status = nd_touch_empty(path))) {
        free(xml); lock_free(l); return reply(c, status, NULL, NULL);
    }
    l->until = now_seconds() + duration;
    pthread_mutex_lock(&meta_mu);
    l->next = locks; locks = l; ++lock_count;
    pthread_mutex_unlock(&meta_mu);
    char extra[128];
    snprintf(extra, sizeof(extra), "Lock-Token: <%s>\r\nTimeout: Second-%d\r\n", l->token, duration);
    return reply(c, missing ? 201 : 200, xml, extra);
}
static int do_unlock(nd_conn *c, const nd_request *r, const char *path)
{
    if (r->body_len) return reply(c, 415, NULL, NULL);
    const char *p = nd_header(r, "Lock-Token"), *value;
    size_t len;
    if (!p) return reply(c, 400, NULL, NULL);
    skip_ows(&p);
    if (!angle(&p, &value, &len) || !token_uri(value, len)) return reply(c, 400, NULL, NULL);
    skip_ows(&p);
    if (*p) return reply(c, 400, NULL, NULL);
    submission sub;
    int status = check_if(r, path, &sub);
    if (status) return reply(c, status, NULL, NULL);
    lock **l = &locks;
    while (*l && !equal_span(value, len, (*l)->token)) l = &(*l)->next;
    if (!*l || !covers(*l, path)) return lock_mismatch(c, 409);
    status = lookup(path, NULL, NULL);
    if (status) return status == 404 ? lock_mismatch(c, 409) : reply(c, status, NULL, NULL);
    pthread_mutex_lock(&meta_mu);
    lock_remove(l);
    pthread_mutex_unlock(&meta_mu);
    return reply(c, 204, NULL, NULL);
}

typedef struct {
    char *ns, *local;
    prop *candidate; /* preallocated dead value, NULL for remove */
    int64_t mtime_ns;
    int mtime, status;
} patch_op;

static int mtime_property(const char *ns, const char *local)
{
    return (!strcmp(ns, "DAV:") && !strcmp(local, "getlastmodified")) ||
           (!strcmp(ns, "urn:schemas-microsoft-com:") && !strcmp(local, "Win32LastModifiedTime"));
}
static int protected_property(const char *ns, const char *local)
{
    static const char *const live[] = {
        "creationdate", "current-user-privilege-set", "displayname", "getcontentlanguage", "getcontentlength",
        "getcontenttype", "getetag", "getlastmodified", "lockdiscovery",
        "resourcetype", "supportedlock"
    };
    if (strcmp(ns, "DAV:")) return 0;
    for (size_t i = 0; i < sizeof(live) / sizeof(live[0]); i++)
        if (!strcmp(local, live[i])) return 1;
    return 0;
}
static void patch_free(patch_op *op, size_t n)
{
    for (size_t i = 0; i < n; i++) {
        free(op[i].ns); free(op[i].local);
        if (op[i].candidate) prop_free(op[i].candidate);
    }
}
static int parse_patch(const nd_request *r, const char *path, patch_op *op, size_t *n)
{
    node *root;
    int status = parse_xml(r, &root);
    if (status) return status;
    size_t staged_bytes = 0;
    if (!dav(root, "propertyupdate") || !whitespace_children(root)) status = 400;
    for (const node *cmd = root->child; cmd && !status; cmd = cmd->next) {
        int set = dav(cmd, "set");
        if (!set && !dav(cmd, "remove")) continue;
        int have_prop = 0;
        if (!whitespace_children(cmd)) { status = 400; break; }
        for (const node *p = cmd->child; p && !status; p = p->next) {
            if (!dav(p, "prop")) continue;
            if (have_prop++ || !whitespace_children(p)) { status = 400; break; }
            size_t before = *n;
            for (const node *value = p->child; value; value = value->next) {
                if (!value->name) continue;
                if (*n >= PROP_OP_MAX || (!set && value->child)) { status = 400; break; }
                patch_op *item = &op[(*n)++];
                qname name = split_name(value->name);
                item->ns = strndup(name.ns, name.ns_len);
                item->local = strndup(name.local, name.local_len);
                if (!item->ns || !item->local) { status = 507; break; }
                if ((item->mtime = mtime_property(item->ns, item->local))) {
                    const char *relative = path[1] ? strchr(path + 1, '/') : NULL;
                    if (!set || !relative || !relative[1]) item->status = 403;
                    else if (!value->child || value->child->name || value->child->next)
                        item->status = 400;
                    else item->status = nd_parse_mtime(value->child->data.s, 0, &item->mtime_ns);
                } else if (protected_property(item->ns, item->local)) item->status = 403;
                else if (set) {
                    if (staged_bytes >= PROP_BYTES_MAX) { item->status = 507; continue; }
                    buffer b = { .limit = XML_VALUE_MAX };
                    element(&b, value, 1);
                    item->candidate = prop_new(path, item->ns, item->local, take(&b));
                    if (!item->candidate) item->status = 507;
                    else if (item->candidate->cost > PROP_BYTES_MAX - staged_bytes) {
                        prop_free(item->candidate); item->candidate = NULL; item->status = 507;
                    } else staged_bytes += item->candidate->cost;
                }
            }
            if (before == *n && !status) status = 400;
        }
        if (!have_prop) status = 400;
    }
    if (!*n && !status) status = 400;
    nodes_free(root);
    return status;
}
static int same_prop(const patch_op *a, const patch_op *b)
{
    return !strcmp(a->ns, b->ns) && !strcmp(a->local, b->local);
}
static prop **find_prop(const char *path, const patch_op *op)
{
    prop **p = &props;
    while (*p && (strcmp((*p)->path, path) || strcmp((*p)->ns, op->ns) || strcmp((*p)->local, op->local)))
        p = &(*p)->next;
    return p;
}
static int trial_patch(const char *path, patch_op *op, size_t n, patch_op **mtime)
{
    size_t count = prop_count, cost = prop_cost;
    int failure = 0;
    for (size_t i = 0; i < n; i++) {
        if (op[i].status) { failure = 1; continue; }
        /* Both live names target the same attribute. All values were checked;
         * write only the final value in document order, in one core mutation. */
        if (op[i].mtime) { *mtime = &op[i]; continue; }
        prop *old = *find_prop(path, &op[i]);
        for (size_t j = i; j > 0;) {
            --j;
            if (!op[j].status && same_prop(&op[i], &op[j])) { old = op[j].candidate; break; }
        }
        size_t next_count = count - (old != NULL) + (op[i].candidate != NULL);
        size_t next_cost = cost - (old ? old->cost : 0) + (op[i].candidate ? op[i].candidate->cost : 0);
        if (next_count > PROP_MAX || next_cost > PROP_BYTES_MAX) { op[i].status = 507; failure = 1; }
        else { count = next_count; cost = next_cost; }
    }
    return failure;
}
static char *patch_response(const char *path, int collection, const patch_op *op, size_t n, int failure)
{
    static const struct { int status; const char *line; } codes[] = {
        {200, "200 OK"}, {400, "400 Bad Request"}, {403, "403 Forbidden"}, {404, "404 Not Found"},
        {409, "409 Conflict"}, {412, "412 Precondition Failed"}, {413, "413 Content Too Large"},
        {424, "424 Failed Dependency"}, {500, "500 Internal Server Error"},
        {503, "503 Service Unavailable"}, {507, "507 Insufficient Storage"}
    };
    buffer b = { .limit = XML_VALUE_MAX };
    int result[PROP_OP_MAX];
    for (size_t i = 0; i < n; i++) {
        result[i] = op[i].status ? op[i].status : failure ? 424 : 200;
        for (size_t j = 0; j < i; j++) {
            if (same_prop(&op[i], &op[j])) {
                if (result[j] && op[i].status) result[j] = op[i].status;
                result[i] = 0;
                break;
            }
        }
    }
    text(&b, DAV_ROOT("multistatus") "<D:response>"); href(&b, path, collection);
    for (size_t j = 0; j < sizeof(codes) / sizeof(codes[0]); j++) {
        int started = 0;
        for (size_t i = 0; i < n; i++) {
            if (codes[j].status != result[i]) continue;
            if (!started++) text(&b, "<D:propstat><D:prop>");
            property_name(&b, op[i].ns, op[i].local);
        }
        if (started) {
            text(&b, "</D:prop><D:status>HTTP/1.1 "); text(&b, codes[j].line); text(&b, "</D:status>");
            if (codes[j].status == 403) text(&b, "<D:error><D:cannot-modify-protected-property/></D:error>");
            text(&b, "</D:propstat>");
        }
    }
    text(&b, "</D:response>" DAV_CLOSE("multistatus"));
    return take(&b);
}
static int do_patch(nd_conn *c, const nd_request *r, const char *path)
{
    int coll;
    int status = lookup(path, &coll, NULL);
    if (status) return reply(c, status, NULL, NULL);
    status = nd_meta_check(r, path, NULL);
    if (status) return reply(c, status, NULL, NULL);
    patch_op op[PROP_OP_MAX] = {{0}};
    size_t n = 0;
    status = parse_patch(r, path, op, &n);
    if (status) { patch_free(op, n); return reply(c, status, NULL, NULL); }
    patch_op *mtime = NULL;
    int failure = trial_patch(path, op, n, &mtime);
    char *xml = patch_response(path, coll, op, n, failure);
    if (!xml) { patch_free(op, n); return reply(c, 507, NULL, NULL); }
    /* Every property and the success reply are staged before touching the core.
     * A failed core write never publishes the staged dead property changes. */
    if (!failure && mtime && (mtime->status = nd_set_mtime(path, mtime->mtime_ns))) {
        free(xml);
        failure = 1;
        xml = patch_response(path, coll, op, n, failure);
        if (!xml) { patch_free(op, n); return reply(c, 507, NULL, NULL); }
    }
    if (!failure) {
        pthread_mutex_lock(&meta_mu);
        for (size_t i = 0; i < n; i++) {
            if (op[i].mtime) continue;
            prop **p = find_prop(path, &op[i]);
            if (*p) prop_remove(p);
            if (op[i].candidate) { prop_add(op[i].candidate); op[i].candidate = NULL; }
        }
        pthread_mutex_unlock(&meta_mu);
    }
    patch_free(op, n);
    return reply(c, 207, xml, "Cache-Control: no-store\r\n");
}
int nd_meta_method(nd_conn *c, const nd_request *r, const char *path)
{
    if (strlen(path) > PATH_MAX_BYTES) return reply(c, 414, NULL, NULL);
    pending_clear();
    prune(now_seconds());
    if (!strcmp(r->method, "LOCK")) return do_lock(c, r, path);
    if (!strcmp(r->method, "UNLOCK")) return do_unlock(c, r, path);
    if (!strcmp(r->method, "PROPPATCH")) return do_patch(c, r, path);
    return reply(c, 405, NULL, NULL);
}
