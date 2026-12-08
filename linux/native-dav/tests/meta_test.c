#define _POSIX_C_SOURCE 200809L
#include "nd_meta.h"
#include "store.h"
#include "mutations.h"
#include <assert.h>
#include <expat.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <time.h>

#define SHA "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
#define EXCLUSIVE "<lockinfo xmlns='DAV:' xmlns:x='urn:owner'><lockscope><exclusive/></lockscope>" \
    "<locktype><write/></locktype><owner x:label='&quot;&amp;&#10;'><href>mailto:x&amp;y</href>" \
    "<x:name>One&lt;Two</x:name></owner></lockinfo>"
#define SHARED "<D:lockinfo xmlns:D='DAV:'><D:lockscope><D:shared/></D:lockscope>" \
    "<D:locktype><D:write/></D:locktype></D:lockinfo>"

struct nd_field { const char *key, *value; };
struct nd_conn { int status; char extra[512]; char *xml; size_t len; };
static struct nd_conn response;
static int empty_exists, old_dst = 1, source_exists = 1;
static unsigned touches;

const char *nd_header(const nd_request *r, const char *key)
{
    for (size_t i = 0; i < r->field_count; ++i)
        if (r->fields[i].value && !strcasecmp(r->fields[i].key, key)) return r->fields[i].value;
    return NULL;
}
int nd_lookup(const char *path, int children, nd_listing *l)
{
    assert(!children);
    int coll = !strcmp(path, "/") || !strcmp(path, "/a") || !strcmp(path, "/b") || !strcmp(path, "/sink");
    int file = (source_exists && (!strcmp(path, "/a/file") || !strcmp(path, "/a/space &"))) ||
               !strcmp(path, "/b/file") || !strcmp(path, "/ab") || !strcmp(path, "/sink/file") ||
               (old_dst && !strcmp(path, "/sink/removed")) || (empty_exists && !strcmp(path, "/a/empty"));
    if (!file && !coll) return 404;
    *l = (nd_listing){0}; l->self.collection = coll; l->self.sha = file ? SHA : NULL;
    return 0;
}
void nd_free(nd_listing *l) { (void)l; }
int nd_touch_empty(const char *p)
{
    ++touches;
    if (strcmp(p, "/a/empty")) return 409;
    empty_exists = 1; return 0;
}
/* Date parsing and actual core writes are covered by the HTTP timestamp suite. */
static unsigned mtime_writes;
int nd_parse_mtime(const char *value, int header, int64_t *ns)
{
    assert(!header);
    if (!value || strcmp(value, "42")) return 400;
    *ns = INT64_C(42000000000);
    return 0;
}
int nd_set_mtime(const char *path, int64_t ns)
{
    assert(!strcmp(path, "/a/file") && ns == INT64_C(42000000000));
    ++mtime_writes;
    return 503; /* worker failure before the durable decision */
}
static void well_formed(const char *s)
{
    XML_Parser p = XML_ParserCreateNS(NULL, '|');
    assert(p && XML_Parse(p, s, (int)strlen(s), XML_TRUE));
    XML_ParserFree(p);
}
int nd_begin(nd_conn *c, int status, const char *type, uint64_t len, const char *extra)
{
    assert(!c->status); c->status = status; c->len = (size_t)len;
    assert((len != 0) == (type != NULL));
    snprintf(c->extra, sizeof(c->extra), "%s", extra ? extra : "");
    return 0;
}
int nd_write(nd_conn *c, const void *buf, size_t len)
{
    assert(len == c->len);
    c->xml = strndup(buf, len); assert(c->xml);
    well_formed(c->xml);
    /* Read while writing the response; would deadlock if metadata lock is held. */
    char *xml = NULL;
    assert(nd_meta_all("/a/file", 0, &xml) == 0);
    free(xml);
    return 0;
}
static nd_request request(const char *method, const char *path, const char *xml,
                          struct nd_field *fields, size_t count)
{
    nd_request r = { .method = method, .target = path, .body = (const unsigned char *)xml,
                     .body_len = xml ? strlen(xml) : 0, .fields = fields, .field_count = count };
    return r;
}
static void method(const char *name, const char *path, const char *xml, const char *depth,
                   const char *condition, const char *lock_header, const char *timeout, int expected)
{
    struct nd_field h[] = {{"Host", "Example.test:80"}, {"Depth", depth}, {"If", condition},
                           {"Lock-Token", lock_header}, {"Timeout", timeout}};
    nd_request r = request(name, path, xml, h, sizeof(h)/sizeof(h[0]));
    free(response.xml); response = (nd_conn){0};
    assert(nd_meta_method(&response, &r, path) == 0);
    if (response.status != expected) {
        fprintf(stderr, "%s %s: expected %d, got %d (%s)\n", name, path, expected, response.status,
                response.xml ? response.xml : "");
        abort();
    }
}
static void check(const char *name, const char *path, const char *dst, const char *condition,
                  const char *depth, int expected)
{
    struct nd_field h[] = {{"Host", "Example.test:80"}, {"If", condition}, {"Depth", depth}};
    nd_request r = request(name, path, NULL, h, sizeof(h)/sizeof(h[0]));
    int got = nd_meta_check(&r, path, dst);
    if (got != expected) { fprintf(stderr, "%s %s: expected %d, got %d\n", name, path, expected, got); abort(); }
}
static void token(char out[64])
{
    const char *p = strstr(response.extra, "Lock-Token: "); assert(p);
    p += strlen("Lock-Token: ");
    const char *end = strchr(p, '\r'); assert(end && end-p < 64);
    memcpy(out, p, (size_t)(end-p)); out[end-p] = 0;
}
static void prop_is(const char *path, const char *ns, const char *name, int names_only,
                    const char *expected)
{
    char *s = NULL;
    assert(nd_meta_property(path, ns, name, names_only, &s) == (expected ? 1 : 0));
    if (expected) { assert(strstr(s, expected)); well_formed(s); }
    else assert(!s);
    free(s);
}
static void locks_test(void)
{
    char a[64], b[64], child[64], cond[512];
    prop_is("/a", "DAV:", "supportedlock", 0, "<D:shared/>");
    prop_is("/a", "DAV:", "lockdiscovery", 1, "<lockdiscovery xmlns=\"DAV:\"/>");
    method("LOCK", "/a", EXCLUSIVE, "0", NULL, NULL, NULL, 200); token(a);
    assert(strstr(response.xml, "x:label=\"&quot;&amp;&#10;\"") && strstr(response.xml, "One&lt;Two"));
    check("PUT", "/a/file", NULL, NULL, NULL, 0);
    check("PUT", "/a/empty", NULL, NULL, NULL, 423);
    check("DELETE", "/a/file", NULL, NULL, NULL, 423);
    snprintf(cond, sizeof(cond), "<http://example.TEST/a/?ignored=yes> (%s)", a);
    check("DELETE", "/a/file", NULL, cond, NULL, 0);
    method("LOCK", "/a/empty", EXCLUSIVE, "0", NULL, NULL, NULL, 423);
    assert(touches == 0);
    method("LOCK", "/a/empty", EXCLUSIVE, "0", cond, NULL, NULL, 201); token(child);
    assert(touches == 1 && empty_exists);
    method("UNLOCK", "/b/file", NULL, NULL, NULL, child, NULL, 409);
    method("UNLOCK", "/a/empty", NULL, NULL, NULL, child, NULL, 204);
    assert(empty_exists);
    method("UNLOCK", "/a", NULL, NULL, NULL, a, NULL, 204);
    method("LOCK", "/missing/empty", EXCLUSIVE, NULL, NULL, NULL, NULL, 409);
    method("LOCK", "/a/file", EXCLUSIVE, "1", NULL, NULL, NULL, 400);
    method("LOCK", "/a/file", SHARED, NULL, NULL, NULL, NULL, 200); token(a);
    method("LOCK", "/a/file", SHARED, NULL, NULL, NULL, NULL, 200); token(b);
    assert(strcmp(a, b));
    method("LOCK", "/a/file", EXCLUSIVE, NULL, NULL, NULL, NULL, 423);
    method("LOCK", "/a", EXCLUSIVE, NULL, NULL, NULL, NULL, 207);
    assert(strstr(response.xml, "423 Locked") && strstr(response.xml, "424 Failed Dependency"));
    check("DELETE", "/a", NULL, NULL, NULL, 423);
    snprintf(cond, sizeof(cond), "</a/file> (%s)", a);
    check("DELETE", "/a", NULL, cond, NULL, 0);
    snprintf(cond, sizeof(cond), "(%s)", b);
    check("PUT", "/a/file", NULL, cond, NULL, 0);
    method("UNLOCK", "/a/file", NULL, NULL, NULL, a, NULL, 204);
    method("UNLOCK", "/a/file", NULL, NULL, NULL, b, NULL, 204);
    method("LOCK", "/a", EXCLUSIVE, NULL, NULL, NULL, "Second-1", 200); token(a);
    snprintf(cond, sizeof(cond), "(%s)", a);
    method("LOCK", "/a/file", NULL, "1", cond, NULL, "Second-1", 200);
    assert(!strstr(response.extra, "Lock-Token:") && strstr(response.extra, "Second-1"));
    prop_is("/a/file", "DAV:", "lockdiscovery", 0, "<D:href>/a/</D:href>");
    prop_is("/ab", "DAV:", "lockdiscovery", 0, "</D:lockdiscovery>");
    check("PUT", "/ab", NULL, NULL, NULL, 0);
    struct timespec pause = { .tv_sec = 1, .tv_nsec = 100000000L };
    while (nanosleep(&pause, &pause)) {}
    check("PUT", "/a/file", NULL, NULL, NULL, 0);
    method("LOCK", "/a/file", NULL, NULL, cond, NULL, NULL, 412);
    method("UNLOCK", "/a/file", NULL, NULL, NULL, a, NULL, 409);
}
static void conditions_test(void)
{
    char a[64], b[64], cond[512];
    method("LOCK", "/a/file", EXCLUSIVE, NULL, NULL, NULL, NULL, 200); token(a);
    method("LOCK", "/b/file", EXCLUSIVE, NULL, NULL, NULL, NULL, 200); token(b);
    snprintf(cond, sizeof(cond), "(%s [W/\"%s\"])", a, SHA);
    check("PUT", "/a/file", NULL, cond, NULL, 0);
    snprintf(cond, sizeof(cond), "(%s [\"wrong\"])", a);
    check("PUT", "/a/file", NULL, cond, NULL, 412);
    snprintf(cond, sizeof(cond), "(%s [\"wrong\"])(Not <DAV:no-lock>)", a);
    check("PUT", "/a/file", NULL, cond, NULL, 0);
    snprintf(cond, sizeof(cond), "</a/file> (%s) <http://example.test:80/b/file> (%s)", a, b);
    check("MOVE", "/a/file", "/b/file", cond, NULL, 0);
    snprintf(cond, sizeof(cond), "</a/file> (%s [\"wrong\"]) </b/file> (%s)", a, b);
    check("MOVE", "/a/file", "/b/file", cond, NULL, 0);
    char too_many[4096] = "(";
    for (int i = 0; i < 129; ++i) strcat(too_many, "Not <DAV:no-lock> ");
    strcat(too_many, ")");
    check("GET", "/a/file", NULL, too_many, NULL, 400);
    snprintf(cond, sizeof(cond), "(%s)", b);
    check("COPY", "/a/file", "/b/file", cond, NULL, 412);
    snprintf(cond, sizeof(cond), "</b/file> (%s)", b);
    check("COPY", "/a/file", "/b/file", cond, "0", 0);
    check("MOVE", "/a/file", "/b/file", cond, NULL, 423);
    check("PUT", "/a/file", NULL, "<https://example.test/a/file>(Not <DAV:no-lock>)", NULL, 400);
    check("PUT", "/a/file", NULL, "<http://example.test:81/a/file>(Not <DAV:no-lock>)", NULL, 400);
    check("PUT", "/a/file", NULL, "<http://example.test@other/a/file>(Not <DAV:no-lock>)", NULL, 400);
    check("PUT", "/a/file", NULL, "<//example.test/a/file>(Not <DAV:no-lock>)", NULL, 400);
    check("PUT", "/a/file", NULL, "</a%2ffile>(Not <DAV:no-lock>)", NULL, 400);
    check("PUT", "/a/file", NULL, "</a/%2e%2e/file>(Not <DAV:no-lock>)", NULL, 400);
    check("PUT", "/a/file", NULL, "</a/file>(Not <DAV:no-lock>) ()", NULL, 400);
    check("PUT", "/a/file", NULL, "(Not <DAV:no-lock>) </a/file>(Not <DAV:no-lock>)", NULL, 400);
    check("GET", "/a/space &", NULL, "</a/space%20%26>([\"" SHA "\"])", NULL, 0);
    check("GET", "/not-found", NULL, "(Not [\"" SHA "\"])", NULL, 0);
    method("UNLOCK", "/a/file", NULL, NULL, NULL, a, NULL, 204);
    method("UNLOCK", "/b/file", NULL, NULL, NULL, b, NULL, 204);
}
static void props_test(void)
{
    const char *set = "<D:propertyupdate xmlns:D='DAV:' xmlns:x='urn:x&amp;y' xmlns:q='urn:q' xml:lang='en'>"
        "<D:set><D:prop><x:p q:att='a&quot;&amp;&#9;&#10;&#13;'>before"
        "<child q:other='q:Name'>text &lt; &amp; ]]&gt;</child>after</x:p><bare>value</bare>"
        "</D:prop></D:set></D:propertyupdate>";
    method("PROPPATCH", "/a/file", set, NULL, NULL, NULL, NULL, 207);
    assert(strstr(response.xml, "200 OK"));
    prop_is("/a/file", "urn:x&y", "p", 0, "xml:lang=\"en\"");
    prop_is("/a/file", "urn:x&y", "p", 0, "a&quot;&amp;&#9;&#10;&#13;");
    prop_is("/a/file", "urn:x&y", "p", 0, "before<child q:other=\"q:Name\">text &lt; &amp; ]]&gt;</child>after");
    prop_is("/a/file", "urn:x&y", "p", 1, "<p xmlns=\"urn:x&amp;y\"/>");
    prop_is("/a/file", NULL, "bare", 0, ">value</bare>");
    char *all = NULL;
    assert(nd_meta_all("/a/file", 0, &all) == 0 && strstr(all, "before") && strstr(all, "value")); free(all);
    assert(nd_meta_all("/a/file", 1, &all) == 0 && !strstr(all, "before") && !strstr(all, "value")); free(all);
    method("PROPPATCH", "/a/file", "<propertyupdate xmlns='DAV:'><set><prop><x:p xmlns:x='urn:x&amp;y'>new</x:p>"
           "<getetag/></prop></set><remove><prop><bare xmlns=''/></prop></remove></propertyupdate>", NULL, NULL, NULL, NULL, 207);
    assert(strstr(response.xml, "403 Forbidden") && strstr(response.xml, "424 Failed Dependency"));
    prop_is("/a/file", "urn:x&y", "p", 0, "before");
    prop_is("/a/file", "", "bare", 0, "value");
    method("PROPPATCH", "/a/file", "<propertyupdate xmlns='DAV:'><set><prop>"
           "<getlastmodified>42</getlastmodified><getetag/></prop></set></propertyupdate>",
           NULL, NULL, NULL, NULL, 207);
    assert(mtime_writes == 0 && strstr(response.xml, "403 Forbidden") && strstr(response.xml, "424 Failed Dependency"));
    method("PROPPATCH", "/a/file", "<propertyupdate xmlns='DAV:'><set><prop><getlastmodified>42</getlastmodified>"
           "<x:p xmlns:x='urn:x&amp;y'>new</x:p></prop></set></propertyupdate>", NULL, NULL, NULL, NULL, 207);
    assert(mtime_writes == 1 && strstr(response.xml, "503 Service Unavailable") && strstr(response.xml, "424 Failed Dependency"));
    prop_is("/a/file", "urn:x&y", "p", 0, "before");
    method("PROPPATCH", "/a/file", "<propertyupdate xmlns='DAV:'><set><prop><p xmlns='urn:ordered'>first</p></prop></set>"
           "<remove><prop><p xmlns='urn:ordered'/><missing xmlns=''/></prop></remove><set><prop><p xmlns='urn:ordered'>final</p>"
           "</prop></set></propertyupdate>", NULL, NULL, NULL, NULL, 207);
    prop_is("/a/file", "urn:ordered", "p", 0, "final");
    method("PROPPATCH", "/a/file", "<!DOCTYPE propertyupdate><propertyupdate xmlns='DAV:'/>", NULL, NULL, NULL, NULL, 400);
    method("PROPPATCH", "/a/file", "<propertyupdate xmlns='DAV:'><set><prop><a></prop></set></propertyupdate>", NULL, NULL, NULL, NULL, 400);
    method("PROPPATCH", "/a/file", "<propertyupdate xmlns='wrong'><set><prop><a/></prop></set></propertyupdate>", NULL, NULL, NULL, NULL, 400);
    method("PROPPATCH", "/a/file", "<propertyupdate xmlns='DAV:'><remove><prop><bare xmlns=''>unexpected</bare>"
           "</prop></remove></propertyupdate>", NULL, NULL, NULL, NULL, 400);
    char deep[2048] = "<propertyupdate xmlns='DAV:'><set><prop>";
    for (int i = 0; i < 40; i++) strcat(deep, "<a>");
    for (int i = 0; i < 40; i++) strcat(deep, "</a>");
    strcat(deep, "</prop></set></propertyupdate>");
    method("PROPPATCH", "/a/file", deep, NULL, NULL, NULL, NULL, 400);
    char *large = malloc(70 * 1024 + 1); assert(large);
    memset(large, ' ', 70 * 1024); large[70 * 1024] = 0;
    method("PROPPATCH", "/a/file", large, NULL, NULL, NULL, NULL, 413);
    free(large);
}
static void transfer_test(void)
{
    char a[64], b[64], cond[512];
    method("LOCK", "/sink/removed", EXCLUSIVE, NULL, NULL, NULL, NULL, 200); token(a);
    check("COPY", "/a", "/sink", NULL, "0", 423);
    snprintf(cond, sizeof(cond), "</sink/removed> (%s)", a);
    check("COPY", "/a", "/sink", cond, "0", 0);
    old_dst = 0;
    nd_meta_after("COPY", "/a", "/sink", 1);
    prop_is("/sink/file", "urn:x&y", "p", 0, NULL);
    method("UNLOCK", "/sink/removed", NULL, NULL, NULL, a, NULL, 409);
    method("LOCK", "/a/file", EXCLUSIVE, NULL, NULL, NULL, NULL, 200); token(a);
    method("LOCK", "/sink/file", EXCLUSIVE, NULL, NULL, NULL, NULL, 200); token(b);
    snprintf(cond, sizeof(cond), "</sink/file> (%s)", b);
    check("COPY", "/a", "/sink", cond, NULL, 0);
    nd_meta_after("COPY", "/a", "/sink", 0);
    prop_is("/sink/file", "urn:x&y", "p", 0, "before");
    prop_is("/sink/file", "DAV:", "lockdiscovery", 0, "<D:href>/sink/file</D:href>");
    snprintf(cond, sizeof(cond), "</a/file> (%s) </sink/file> (%s)", a, b);
    check("MOVE", "/a", "/sink", cond, NULL, 0);
    source_exists = 0;
    nd_meta_after("MOVE", "/a", "/sink", 0);
    prop_is("/a/file", "urn:x&y", "p", 0, NULL);
    prop_is("/sink/file", "urn:x&y", "p", 0, "before");
    check("PUT", "/sink/file", NULL, NULL, NULL, 423);
    method("UNLOCK", "/sink/file", NULL, NULL, NULL, b, NULL, 204);
    check("DELETE", "/sink", NULL, NULL, NULL, 0);
    nd_meta_after("DELETE", "/sink", NULL, 0);
    prop_is("/sink/file", "urn:x&y", "p", 0, NULL);
}
int main(void)
{
    locks_test(); conditions_test(); props_test(); transfer_test();
    free(response.xml);
    puts("native DAV metadata tests passed");
    return 0;
}
