/* dav_xml.c - see dav_xml.h. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "dav_xml.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>

#define DX_MAX_DEPTH 32
#define DX_MAX_NS 256

typedef struct {
    const char *p, *end;
    int limits, elems, nodes, depth, err;
    struct { char *prefix, *uri; int depth; } ns[DX_MAX_NS];
    int nns;
    dx_node *stack[DX_MAX_DEPTH + 1];
    char *qnames[DX_MAX_DEPTH + 1];
    dx_node *root;
} xr;

static int is_ws(char c) { return c == ' ' || c == '\t' || c == '\r' || c == '\n'; }

int dx_blank(const char *s) {
    for (; s && *s; s++)
        if (!is_ws(*s)) return 0;
    return 1;
}

static int starts(xr *x, const char *s) {
    size_t n = strlen(s);
    return (size_t)(x->end - x->p) >= n && !memcmp(x->p, s, n);
}

static int skip_past(xr *x, const char *s) {
    size_t n = strlen(s);
    for (; x->end - x->p >= (long)n; x->p++)
        if (!memcmp(x->p, s, n)) {
            x->p += n;
            return 0;
        }
    return -1;
}

static int name_start(unsigned char c) {
    return c >= 0x80 || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_' || c == ':';
}
static int name_char(unsigned char c) {
    return name_start(c) || (c >= '0' && c <= '9') || c == '-' || c == '.';
}

static char *read_name(xr *x) {
    const char *s = x->p;
    if (x->p >= x->end || !name_start((unsigned char)*x->p)) return NULL;
    while (x->p < x->end && name_char((unsigned char)*x->p)) x->p++;
    return strndup(s, (size_t)(x->p - s));
}

static void put_utf8(dbuf *b, unsigned long cp) {
    char u[4];
    size_t n;
    if (cp < 0x80) { u[0] = (char)cp; n = 1; }
    else if (cp < 0x800) { u[0] = (char)(0xc0 | (cp >> 6)); u[1] = (char)(0x80 | (cp & 0x3f)); n = 2; }
    else if (cp < 0x10000) {
        u[0] = (char)(0xe0 | (cp >> 12)); u[1] = (char)(0x80 | ((cp >> 6) & 0x3f)); u[2] = (char)(0x80 | (cp & 0x3f)); n = 3;
    } else {
        u[0] = (char)(0xf0 | (cp >> 18)); u[1] = (char)(0x80 | ((cp >> 12) & 0x3f));
        u[2] = (char)(0x80 | ((cp >> 6) & 0x3f)); u[3] = (char)(0x80 | (cp & 0x3f)); n = 4;
    }
    db_put(b, u, n);
}

/* XML 1.0 Char production (Go isInCharacterRange) */
static int char_ok(unsigned long c) {
    return c == 0x09 || c == 0x0A || c == 0x0D || (c >= 0x20 && c <= 0xD7FF) || (c >= 0xE000 && c <= 0xFFFD) ||
           (c >= 0x10000 && c <= 0x10FFFF);
}

/* Decode an entity or character reference at s (pointing at '&') into b; returns its length or 0. */
static size_t entity(const char *s, const char *end, dbuf *b) {
    static const struct { const char *e; char c; } E[] = {
        {"&amp;", '&'}, {"&lt;", '<'}, {"&gt;", '>'}, {"&quot;", '"'}, {"&apos;", '\''}};
    for (size_t k = 0; k < 5; k++) {
        size_t l = strlen(E[k].e);
        if ((size_t)(end - s) >= l && !memcmp(s, E[k].e, l)) {
            db_put(b, &E[k].c, 1);
            return l;
        }
    }
    if (end - s < 4 || s[1] != '#') return 0;
    const char *p = s + 2;
    int hex = *p == 'x';
    if (hex) p++;
    unsigned long v = 0;
    const char *d = p;
    while (p < end && *p != ';') {
        int c = (unsigned char)*p, dv;
        if (c >= '0' && c <= '9') dv = c - '0';
        else if (hex && c >= 'a' && c <= 'f') dv = c - 'a' + 10;
        else if (hex && c >= 'A' && c <= 'F') dv = c - 'A' + 10;
        else return 0;
        v = v * (hex ? 16 : 10) + (unsigned long)dv;
        if (v > 0x10FFFF) return 0;
        p++;
    }
    if (p >= end || p == d || !char_ok(v)) return 0;
    put_utf8(b, v);
    return (size_t)(p - s + 1);
}

/* Character data up to the next '<' (or the quote for an attribute value). Line ends are
 * normalised to "\n" as Go does. */
static int text_run(xr *x, char quote, dbuf *b) {
    while (x->p < x->end && *x->p != (quote ? quote : '<')) {
        char c = *x->p;
        if (quote && c == '<') return -1;
        if (c == '&') {
            size_t k = entity(x->p, x->end, b);
            if (!k) return -1;
            x->p += k;
            continue;
        }
        if (c == '\r') {
            db_put(b, "\n", 1);
            x->p++;
            if (x->p < x->end && *x->p == '\n') x->p++;
            continue;
        }
        db_put(b, &c, 1);
        x->p++;
    }
    return b->oom ? -1 : 0;
}

static const char *ns_lookup(xr *x, const char *prefix) {
    for (int i = x->nns - 1; i >= 0; i--)
        if (!strcmp(x->ns[i].prefix, prefix)) return x->ns[i].uri;
    return NULL;
}

/* Go's Decoder.translate */
static char *translate(xr *x, const char *qname, int element, char **local_out) {
    const char *colon = strchr(qname, ':');
    char prefix[256] = "";
    const char *local = qname;
    if (colon && colon != qname && colon[1]) {
        size_t pl = (size_t)(colon - qname);
        if (pl >= sizeof prefix) return NULL;
        memcpy(prefix, qname, pl);
        prefix[pl] = 0;
        local = colon + 1;
    }
    *local_out = strdup(local);
    if (!*local_out) return NULL;
    if (!strcmp(prefix, "xmlns")) return strdup("xmlns");
    if (!*prefix && !element) return strdup("");
    if (!strcmp(prefix, "xml")) return strdup(DX_NS_XML);
    if (!*prefix && !strcmp(local, "xmlns")) return strdup("");
    const char *u = ns_lookup(x, prefix);
    if (u) return strdup(u);
    return strdup(*prefix ? prefix : "");
}

static dx_node *add_child(xr *x, dx_node *n) {
    dx_node *parent = x->depth ? x->stack[x->depth - 1] : NULL;
    if (!parent) return n;
    if (parent->last) parent->last->next = n;
    else parent->child = n;
    parent->last = n;
    return n;
}

static int add_text(xr *x, dbuf *t) {
    if (!t->len) return 0;
    if (x->depth == 0) return dx_blank(t->p) ? 0 : 400;
    if (++x->nodes > 2048 && x->limits) return 400;
    dx_node *parent = x->stack[x->depth - 1];
    if (parent->last && !parent->last->local) { /* merge adjacent character data (parseXMLTree) */
        dx_node *l = parent->last;
        size_t a = strlen(l->text);
        char *m = realloc(l->text, a + t->len + 1);
        if (!m) return 500;
        memcpy(m + a, t->p, t->len + 1);
        l->text = m;
        return 0;
    }
    dx_node *n = calloc(1, sizeof *n);
    if (!n || !(n->text = strndup(t->p, t->len))) { free(n); return 500; }
    add_child(x, n);
    return 0;
}

static int start_tag(xr *x) {
    x->p++; /* '<' */
    char *qname = read_name(x);
    if (!qname) return 400;
    if (x->depth >= DX_MAX_DEPTH || (x->limits && ++x->elems > 1024) || (x->limits && ++x->nodes > 2048)) {
        free(qname);
        return 400;
    }
    dx_node *n = calloc(1, sizeof *n);
    if (!n) { free(qname); return 500; }
    int nns0 = x->nns, empty = 0, st = 400;
    struct raw { char *q; char *v; } attrs[64];
    int na = 0;
    for (;;) {
        int had_ws = x->p < x->end && is_ws(*x->p);
        while (x->p < x->end && is_ws(*x->p)) x->p++;
        if (x->p >= x->end) goto fail;
        if (*x->p == '>') { x->p++; break; }
        if (starts(x, "/>")) { x->p += 2; empty = 1; break; }
        if (!had_ws || na >= 64) goto fail;
        char *an = read_name(x);
        if (!an) goto fail;
        while (x->p < x->end && is_ws(*x->p)) x->p++;
        if (x->p >= x->end || *x->p != '=') { free(an); goto fail; }
        x->p++;
        while (x->p < x->end && is_ws(*x->p)) x->p++;
        if (x->p >= x->end || (*x->p != '"' && *x->p != '\'')) { free(an); goto fail; }
        char q = *x->p++;
        dbuf v;
        db_init(&v);
        if (text_run(x, q, &v) || x->p >= x->end) { free(an); db_free(&v); goto fail; }
        x->p++;
        attrs[na].q = an;
        attrs[na].v = v.p ? v.p : strdup("");
        na++;
        if (!strcmp(an, "xmlns") || !strncmp(an, "xmlns:", 6)) {
            if (x->nns >= DX_MAX_NS) goto fail;
            x->ns[x->nns].prefix = strdup(an[5] ? an + 6 : "");
            x->ns[x->nns].uri = strdup(attrs[na - 1].v);
            x->ns[x->nns].depth = x->depth + 1;
            x->nns++;
        }
    }
    n->ns = translate(x, qname, 1, &n->local);
    if (!n->ns || !n->local) goto fail;
    for (int i = 0; i < na; i++) {
        dx_attr *a = calloc(1, sizeof *a), **tail = &n->attrs;
        if (!a) goto fail;
        while (*tail) tail = &(*tail)->next;
        *tail = a;
        a->ns = translate(x, attrs[i].q, 0, &a->local);
        a->value = attrs[i].v;
        attrs[i].v = NULL;
        if (!a->ns || !a->local) goto fail;
    }
    for (int i = 0; i < na; i++) free(attrs[i].q);
    na = 0;
    if (!x->depth) {
        if (x->root) { st = 400; goto fail_linked; }
        x->root = n;
    } else {
        add_child(x, n);
    }
    if (empty) {
        while (x->nns > nns0) { x->nns--; free(x->ns[x->nns].prefix); free(x->ns[x->nns].uri); }
        free(qname);
    } else {
        x->stack[x->depth] = n;
        x->qnames[x->depth] = qname;
        x->depth++;
    }
    return 0;
fail:
    for (int i = 0; i < na; i++) { free(attrs[i].q); free(attrs[i].v); }
    dx_free(n);
    free(qname);
    return st;
fail_linked:
    dx_free(n);
    free(qname);
    return st;
}

static int end_tag(xr *x) {
    x->p += 2;
    char *q = read_name(x);
    if (!q) return 400;
    while (x->p < x->end && is_ws(*x->p)) x->p++;
    int bad = x->p >= x->end || *x->p != '>' || !x->depth || strcmp(x->qnames[x->depth - 1], q);
    free(q);
    if (bad) return 400;
    x->p++;
    x->depth--;
    free(x->qnames[x->depth]);
    while (x->nns > 0 && x->ns[x->nns - 1].depth == x->depth + 1) {
        x->nns--;
        free(x->ns[x->nns].prefix);
        free(x->ns[x->nns].uri);
    }
    return 0;
}

/* <?xml ...?>: only UTF-8 is understood (Go needs a CharsetReader for anything else). */
static int proc_inst(xr *x) {
    const char *s = x->p + 2, *e;
    if (skip_past(x, "?>")) return 400;
    e = x->p - 2;
    size_t n = (size_t)(e - s);
    if (n >= 3 && !strncmp(s, "xml", 3) && (n == 3 || is_ws(s[3]))) {
        char buf[256];
        if (n >= sizeof buf) return 400;
        memcpy(buf, s, n);
        buf[n] = 0;
        char *enc = strstr(buf, "encoding");
        if (enc) {
            enc += 8;
            while (is_ws(*enc)) enc++;
            if (*enc++ != '=') return 400;
            while (is_ws(*enc)) enc++;
            char q = *enc++;
            if (q != '"' && q != '\'') return 400;
            char *close = strchr(enc, q);
            if (!close) return 400;
            *close = 0;
            if (strcasecmp(enc, "utf-8") && strcasecmp(enc, "utf8")) return 400;
        }
    }
    return 0;
}

int dx_parse(const char *body, size_t n, int limits, dx_node **root) {
    *root = NULL;
    if (n == 0) return 400;
    if (n > DX_BODY_CAP) return 413;
    if (!du_utf8_valid(body, n) || memchr(body, 0, n)) return 400;
    xr *x = calloc(1, sizeof *x);
    if (!x) return 500;
    x->p = body;
    x->end = body + n;
    x->limits = limits;
    int st = 0;
    dbuf t;
    db_init(&t);
    while (!st && x->p < x->end) {
        if (*x->p != '<') {
            t.len = 0;
            if (t.p) t.p[0] = 0;
            if (text_run(x, 0, &t)) { st = 400; break; }
            st = add_text(x, &t);
            continue;
        }
        if (starts(x, "<?")) st = proc_inst(x);
        else if (starts(x, "<!--")) st = skip_past(x, "-->") ? 400 : 0;
        else if (starts(x, "<![CDATA[")) {
            const char *s = x->p + 9;
            if (skip_past(x, "]]>")) { st = 400; break; }
            t.len = 0;
            db_put(&t, s, (size_t)(x->p - 3 - s));
            st = t.oom ? 500 : add_text(x, &t);
        } else if (starts(x, "<!")) {
            const char *s = x->p + 2;
            while (s < x->end && is_ws(*s)) s++;
            if (x->end - s >= 7 && !strncasecmp(s, "DOCTYPE", 7)) st = 400;
            else st = skip_past(x, ">") ? 400 : 0;
        } else if (starts(x, "</")) st = end_tag(x);
        else st = start_tag(x);
    }
    db_free(&t);
    if (!st && (x->depth || !x->root)) st = 400;
    while (x->depth) free(x->qnames[--x->depth]);
    while (x->nns) { x->nns--; free(x->ns[x->nns].prefix); free(x->ns[x->nns].uri); }
    if (st) dx_free(x->root);
    else *root = x->root;
    free(x);
    return st;
}

void dx_free(dx_node *n) {
    while (n) {
        dx_node *next = n->next;
        dx_free(n->child);
        for (dx_attr *a = n->attrs; a;) {
            dx_attr *an = a->next;
            free(a->ns); free(a->local); free(a->value); free(a);
            a = an;
        }
        free(n->ns); free(n->local); free(n->text);
        free(n);
        n = next;
    }
}

int dx_is(const dx_node *n, const char *ns, const char *local) {
    return n && n->local && !strcmp(n->ns, ns) && !strcmp(n->local, local);
}

char *dx_text_only(const dx_node *n) {
    dbuf b;
    db_init(&b);
    db_puts(&b, "");
    for (const dx_node *c = n->child; c; c = c->next) {
        if (c->local) { db_free(&b); return NULL; }
        db_puts(&b, c->text);
    }
    if (b.oom) { db_free(&b); return NULL; }
    return b.p;
}

void dx_serialize(dbuf *b, const dx_node *n, int is_root) {
    if (!n->local) {
        db_xml_go(b, n->text, 0);
        return;
    }
    db_puts(b, "<");
    int dav = !strcmp(n->ns, DX_NS_DAV);
    if (dav) {
        db_puts(b, "D:");
        db_puts(b, n->local);
        if (is_root) db_puts(b, " xmlns:D=\"DAV:\"");
    } else {
        db_puts(b, n->local);
        db_puts(b, " xmlns=\"");
        db_xml_go(b, n->ns, 1);
        db_puts(b, "\"");
    }
    for (const dx_attr *a = n->attrs; a; a = a->next) {
        if (!strcmp(a->ns, "xmlns") || (!*a->ns && !strcmp(a->local, "xmlns"))) continue;
        db_puts(b, " ");
        if (!strcmp(a->ns, DX_NS_XML)) db_puts(b, "xml:");
        db_puts(b, a->local);
        db_puts(b, "=\"");
        db_xml_go(b, a->value, 1);
        db_puts(b, "\"");
    }
    if (!n->child) {
        db_puts(b, "/>");
        return;
    }
    db_puts(b, ">");
    for (const dx_node *c = n->child; c; c = c->next) dx_serialize(b, c, 0);
    db_puts(b, "</");
    if (dav) db_puts(b, "D:");
    db_puts(b, n->local);
    db_puts(b, ">");
}

void dx_prop_name_empty(dbuf *b, const char *ns, const char *local) {
    db_puts(b, "<");
    if (!*ns) {
        db_puts(b, local);
        db_puts(b, " xmlns=\"\"");
    } else if (!strcmp(ns, DX_NS_DAV)) {
        db_puts(b, "D:");
        db_puts(b, local);
    } else if (!strcmp(ns, DX_NS_XML)) {
        db_puts(b, "xml:");
        db_puts(b, local);
    } else {
        db_puts(b, local);
        db_puts(b, " xmlns=\"");
        db_xml_go(b, ns, 1);
        db_puts(b, "\"");
    }
    db_puts(b, "/>");
}

/* ---------------- PROPFIND ---------------- */

const char *const dx_live_names[DX_LIVE_COUNT] = {
    "displayname", "resourcetype", "getcontentlength", "getcontenttype", "getlastmodified",
    "creationdate", "getetag", "supportedlock", "lockdiscovery", "current-user-privilege-set"};

unsigned dx_live_bit(const char *ns, const char *local) {
    if (strcmp(ns, DX_NS_DAV)) return 0;
    for (int i = 0; i < DX_LIVE_COUNT; i++)
        if (!strcmp(dx_live_names[i], local)) return 1u << i;
    return 0;
}

void dx_propfind_free(dx_propfind *q) {
    for (int i = 0; i < q->nunknown; i++) {
        free(q->unknown[i].ns);
        free(q->unknown[i].local);
    }
    q->nunknown = 0;
}

int dx_parse_propfind(const char *body, size_t n, dx_propfind *q) {
    memset(q, 0, sizeof *q);
    if (n == 0) {
        q->mode = DX_PF_ALL;
        return 0;
    }
    if (n > DX_BODY_CAP) return 413;
    dx_node *root;
    int st = dx_parse(body, n, 0, &root);
    if (st) return st;
    st = 0;
    int has_include = 0, props = 0;
    if (!dx_is(root, DX_NS_DAV, "propfind")) st = 400;
    for (const dx_node *l2 = root->child; !st && l2; l2 = l2->next) {
        if (!l2->local) {
            if (!dx_blank(l2->text)) st = 400;
            continue;
        }
        int collecting = 0;
        if (strcmp(l2->ns, DX_NS_DAV)) { st = 400; break; }
        if (!strcmp(l2->local, "include")) {
            if (has_include || (q->mode != DX_PF_ALL && q->mode != 0)) { st = 400; break; }
            has_include = collecting = 1;
        } else if (!strcmp(l2->local, "allprop")) {
            if (q->mode) { st = 400; break; }
            q->mode = DX_PF_ALL;
        } else if (!strcmp(l2->local, "prop")) {
            if (q->mode || has_include) { st = 400; break; }
            q->mode = DX_PF_NAMED;
            collecting = 1;
        } else if (!strcmp(l2->local, "propname")) {
            if (q->mode || has_include) { st = 400; break; }
            q->mode = DX_PF_NAMES;
        } else {
            st = 400;
            break;
        }
        for (const dx_node *l3 = l2->child; !st && l3; l3 = l3->next) {
            if (!l3->local) {
                if (!dx_blank(l3->text)) st = 400;
                continue;
            }
            if (!collecting) { st = 400; break; }
            if (++props > 64 || strlen(l3->ns) + strlen(l3->local) > 1024) { st = 413; break; }
            for (const dx_node *l4 = l3->child; l4; l4 = l4->next)
                if (l4->local || !dx_blank(l4->text)) st = 400;
            if (st) break;
            unsigned bit = dx_live_bit(l3->ns, l3->local);
            if (bit) {
                q->wanted |= bit;
                continue;
            }
            int seen = 0;
            for (int i = 0; i < q->nunknown; i++)
                if (!strcmp(q->unknown[i].ns, l3->ns) && !strcmp(q->unknown[i].local, l3->local)) seen = 1;
            if (seen) continue;
            dx_key *k = &q->unknown[q->nunknown];
            k->ns = strdup(l3->ns);
            k->local = strdup(l3->local);
            q->nunknown++;
            if (!k->ns || !k->local) st = 500;
        }
    }
    if (!st && !q->mode) st = 400;
    dx_free(root);
    if (st) dx_propfind_free(q);
    return st;
}
