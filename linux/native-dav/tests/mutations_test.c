/* Test the production mutations against a real scratch core. The peer
 * transport, store and metadata interfaces are supplied by small fixtures. */
#include "mutations.h"
#include "nd_meta.h"
#include "store.h"
#include "okd.h"
#include "okdisk.h"

#include <assert.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <unistd.h>

static const char *state, *scratch;
static char docs[OKD_ID_HEX + 1], other[OKD_ID_HEX + 1];
static int corrupt_read, open_count, calls, last_depth;
static char last_method[10], last_src[2048], last_dst[2048];

static jnode *core(const char *a, const char *b, const char *c, const char *d, int *status)
{
    char *argv[] = {(char *)a, (char *)b, (char *)c, (char *)d};
    int argc = 0;
    while (argc < 4 && argv[argc]) argc++;
    int code;
    char *json = okd_execute(state, argc, argv, &code);
    assert(json);
    okd_err err = {0};
    jnode *res = json_parse(json, strlen(json), &err);
    if (!res || (code && !status)) fprintf(stderr, "%s: %s\n", a, json);
    free(json);
    assert(res);
    if (status) *status = code;
    else assert(!code);
    return res;
}

static void free_item(nd_item *x)
{
    free(x->name);
    free(x->path);
    free(x->dir_id);
    free(x->sha);
}

void nd_free(nd_listing *l)
{
    free_item(&l->self);
    for (size_t i = 0; i < l->count; i++) free_item(&l->children[i]);
    free(l->children);
    memset(l, 0, sizeof *l);
}

static void item(nd_item *x, const jnode *entry, const char *id)
{
    x->name = strdup(jstr(entry, "name"));
    x->path = strdup(jstr(entry, "path"));
    x->dir_id = strdup(id);
    x->collection = !strcmp(jstr(entry, "kind"), "folder");
    long long n;
    if (!jint(entry, "generation", &n)) x->mtime = n;
    if (!x->collection) {
        x->sha = strdup(jstr(entry, "sha256"));
        assert(!jint(entry, "size", &n));
        x->size = (uint64_t)n;
    }
}

int nd_lookup(const char *path, int children, nd_listing *out)
{
    memset(out, 0, sizeof *out);
    if (!strcmp(path, "/")) { out->self.collection = 1; return 0; }
    const char *p = strchr(path + 1, '/');
    size_t top_len = p ? (size_t)(p - path - 1) : strlen(path + 1);
    const char *id = top_len == 4 && !strncmp(path + 1, "docs", 4) ? docs :
                     top_len == 5 && !strncmp(path + 1, "other", 5) ? other : NULL;
    if (!id) return 404;
    if (!p) {
        out->self.dir_id = strdup(id);
        out->self.name = strdup(path + 1);
        out->self.path = strdup("");
        out->self.collection = 1;
    } else {
        p++;
        const char *last = strrchr(p, '/');
        char *parent = last ? strndup(p, (size_t)(last - p)) : NULL;
        int rc;
        jnode *res = core("browse", id, parent, NULL, &rc);
        free(parent);
        if (!rc) {
            const jnode *entries = jget(res, "entries");
            assert(entries && entries->t == JN_ARR);
            for (const jnode *e = entries->kids; e; e = e->next) {
                if (!strcmp(jstr(e, "path"), p)) { item(&out->self, e, id); break; }
            }
        }
        json_free(res);
        if (!out->self.path) return 404;
    }
    if (children && out->self.collection) {
        jnode *res = core("browse", id, p, NULL, NULL);
        const jnode *entries = jget(res, "entries");
        assert(entries && entries->t == JN_ARR);
        out->children = calloc(entries->n, sizeof *out->children);
        assert(out->children || !entries->n);
        for (const jnode *e = entries->kids; e; e = e->next)
            item(&out->children[out->count++], e, id);
        json_free(res);
    }
    return 0;
}

int nd_open(const nd_item *x, int ranged, uint64_t start, uint64_t length, FILE **out)
{
    assert(!ranged && !start && length == x->size);
    open_count++;
    if (corrupt_read && strstr(x->path, "bad")) {
        *out = tmpfile();
        assert(*out && fwrite("zzzz", 1, 4, *out) == 4);
        rewind(*out);
        return 0;
    }
    char *file = NULL;
    assert(asprintf(&file, "%s/test-download", scratch) >= 0);
    int rc;
    jnode *response = core("get", x->dir_id, x->path, file, &rc);
    if (rc) fprintf(stderr, "read %s: %s (%s)\n", x->path, jstr(response, "error"), jstr(response, "message"));
    json_free(response);
    *out = !rc ? fopen(file, "rb") : NULL;
    if (!rc) assert(*out);
    unlink(file);
    free(file);
    return rc ? 503 : 0;
}

void nd_close(FILE *in) { assert(!fclose(in)); }

const char *nd_header(const nd_request *r, const char *name)
{
    if (!strcasecmp(name, "Depth")) return r->depth;
    if (!strcasecmp(name, "Overwrite")) return r->overwrite;
    if (!strcasecmp(name, "Content-Range")) return r->content_range;
    return NULL;
}

int nd_begin(nd_conn *c, int status, const char *mime, uint64_t length, const char *extra)
{
    assert(!mime && !length && !extra);
    c->status = status;
    return 17; /* transport result, not the HTTP code */
}

void nd_meta_after(const char *method, const char *src, const char *dst, int depth_zero)
{
    nd_listing l;
    /* Assert the content change is already visible at callback time. */
    assert(nd_lookup(dst ? dst : src, 0, &l) == (dst ? 0 : 404));
    nd_free(&l);
    if (!strcmp(method, "MOVE")) {
        assert(nd_lookup(src, 0, &l) == 404);
        nd_free(&l);
    }
    calls++;
    snprintf(last_method, sizeof last_method, "%s", method);
    snprintf(last_src, sizeof last_src, "%s", src);
    snprintf(last_dst, sizeof last_dst, "%s", dst ? dst : "");
    last_depth = depth_zero;
}

static void send(int expected, const char *path, const char *dst, nd_request r)
{
    nd_conn c = {0};
    int do_hook = (expected == 201 || expected == 204) &&
                  (!strcmp(r.method, "COPY") || !strcmp(r.method, "MOVE") || !strcmp(r.method, "DELETE"));
    int before = calls;
    assert(nd_mutate(&c, &r, path, dst) == 17);
    if (c.status != expected)
        fprintf(stderr, "%s %s -> %s: got %d expected %d\n", r.method, path, dst ? dst : "-", c.status, expected);
    assert(c.status == expected);
    assert(calls == before + do_hook);
    if (do_hook) {
        assert(!strcmp(last_method, r.method) && !strcmp(last_src, path));
        assert(!strcmp(last_dst, dst ? dst : ""));
        assert(last_depth == (!strcmp(r.method, "COPY") && r.depth && !strcmp(r.depth, "0")));
    }
}

#define REQ(m, ...) (nd_request){.method = m, __VA_ARGS__}
#define MK(path) send(201, path, NULL, REQ("MKCOL"))
#define PUT(code, path, data) send(code, path, NULL, REQ("PUT", .body = data, .body_len = sizeof(data) - 1))

static void check(const char *path, const void *bytes, size_t n)
{
    nd_listing found;
    assert(!nd_lookup(path, 0, &found) && !found.self.collection && found.self.size == n);
    char sha[OKD_SHA_HEX + 1];
    sha_hex(bytes, n, sha);
    assert(!strcmp(found.self.sha, sha));
    nd_free(&found);
}

static void missing(const char *path)
{
    nd_listing found;
    assert(nd_lookup(path, 0, &found) == 404);
    nd_free(&found);
}

static void binned(const char *path)
{
    jnode *res = core("trash-list", NULL, NULL, NULL, NULL);
    const jnode *entries = jget(res, "items");
    assert(entries && entries->t == JN_ARR);
    int found = 0;
    for (const jnode *e = entries->kids; e; e = e->next) {
        const char *name = jstr(e, "path");
        if (name && !strcmp(name, path)) found++;
    }
    assert(found);
    json_free(res);
}

static void no_stage(void)
{
    nd_listing l;
    assert(!nd_lookup("/docs", 1, &l));
    for (size_t i = 0; i < l.count; i++) assert(strncmp(l.children[i].name, ".okdisk-dav-stage-", 18));
    nd_free(&l);
}

int main(int argc, char **argv)
{
    assert(argc == 5);
    state = argv[1];
    scratch = argv[4];
    json_free(core("register", argv[2], NULL, NULL, NULL));
    jnode *d = core("mkdir", "docs", "1", NULL, NULL);
    snprintf(docs, sizeof docs, "%s", jstr(d, "id"));
    json_free(d);
    d = core("mkdir", "other", "1", NULL, NULL);
    snprintf(other, sizeof other, "%s", jstr(d, "id"));
    json_free(d);
    assert(!nd_mutations_init(state, 32, argv[3]));

    send(403, "/", NULL, REQ("MKCOL"));
    send(403, "/docs", NULL, REQ("DELETE"));
    send(403, "/docs", "/docs/x", REQ("MOVE"));
    send(403, "/docs", "/docs/x", REQ("COPY"));
    send(409, "/does-not-exist/a", NULL, REQ("MKCOL"));
    send(409, "/docs/missing/a", NULL, REQ("MKCOL"));
    send(415, "/docs/body", NULL, REQ("MKCOL", .body = "x", .body_len = 1));
    missing("/docs/body");
    send(400, "/docs/../bad", NULL, REQ("PUT"));
    send(400, "/docs/partial", NULL, REQ("PUT", .content_range = "bytes 0-0/1"));
    PUT(409, "/docs/missing/a", "x");
    MK("/docs/src");
    send(405, "/docs/src", NULL, REQ("MKCOL"));
    PUT(405, "/docs/src", "x");
    PUT(201, "/docs/src/bad", "read");
    PUT(204, "/docs/src/bad", "read");
    PUT(204, "/docs/src/bad", "a\0bc");
    check("/docs/src/bad", "a\0bc", 4);
    PUT(413, "/docs/src/bad", "012345678901234567890123456789012");
    check("/docs/src/bad", "a\0bc", 4);
    PUT(409, "/docs/src/bad/child", "x");
    MK("/docs/src/sub");
    MK("/docs/src/sub/empty");
    PUT(201, "/docs/src/sub/child", "data");
    assert(!nd_touch_empty("/docs/src/null"));
    check("/docs/src/null", "", 0);
    PUT(204, "/docs/src/null", "new");
    assert(!nd_touch_empty("/docs/src/null"));
    check("/docs/src/null", "new", 3);
    assert(nd_touch_empty("/docs/foo/missing") == 409);
    assert(nd_touch_empty("/absent") == 403);
    assert(nd_touch_empty("/docs/../bad") == 400);
    {
        char *stage = NULL;
        assert(asprintf(&stage, "%s/test-upload", state) >= 0);
        FILE *fp = fopen(stage, "wb");
        assert(fp && fwrite("staged", 1, 6, fp) == 6 && !fclose(fp));
        send(201, "/docs/staged", NULL, REQ("PUT", .upload_path = stage));
        check("/docs/staged", "staged", 6);
        send(400, "/docs/staged", NULL, REQ("PUT", .upload_path = stage, .body_len = 5));
        fp = fopen(stage, "ab");
        assert(fp && fwrite("abcdefghijklmnopqrstuvwxyz", 1, 26, fp) == 26 && fputc('!', fp) != EOF && !fclose(fp));
        send(413, "/docs/staged", NULL, REQ("PUT", .upload_path = stage));
        assert(!unlink(stage));
        assert(!symlink("/dev/null", stage));
        send(500, "/docs/staged", NULL, REQ("PUT", .upload_path = stage));
        assert(!unlink(stage));
        free(stage);
    }
    PUT(201, "/docs/literal;$name%20", "safe");
    check("/docs/literal;$name%20", "safe", 4);
    send(403, "/docs/src", "/docs/src/sub/child", REQ("MOVE"));
    send(403, "/docs/src/sub/child", "/docs/src", REQ("COPY"));
    send(403, "/docs/src", "/docs/src", REQ("COPY"));
    send(403, "/docs/src", "/docs", REQ("COPY"));
    send(409, "/docs/src", "/other/out", REQ("COPY"));
    send(409, "/docs/src", "/docs/missing/out", REQ("COPY"));
    send(400, "/docs/src", "/docs/out", REQ("COPY", .overwrite = "no"));
    send(400, "/docs/src", "/docs/out", REQ("COPY", .depth = "1"));
    send(400, "/docs/src", "/docs/out", REQ("MOVE", .depth = "0"));
    send(400, "/docs/src", NULL, REQ("DELETE", .depth = "0"));
    open_count = 0;
    send(201, "/docs/src", "/docs/shallow", REQ("COPY", .depth = "0"));
    assert(!open_count);
    missing("/docs/shallow/null");
    send(412, "/docs/src", "/docs/shallow", REQ("COPY", .overwrite = "F"));
    send(204, "/docs/src", "/docs/shallow", REQ("COPY", .overwrite = "T", .depth = "infinity"));
    check("/docs/shallow/sub/child", "data", 4);
    binned("shallow");
    no_stage();

    PUT(201, "/docs/dest", "original");
    corrupt_read = 1;
    send(500, "/docs/src/bad", "/docs/dest", REQ("COPY"));
    check("/docs/dest", "original", 8);
    send(500, "/docs/src", "/docs/shallow", REQ("COPY"));
    check("/docs/shallow/sub/child", "data", 4);
    corrupt_read = 0;
    no_stage();
    assert(!nd_mutations_init(state, 6, argv[3]));
    send(413, "/docs/src", "/docs/dest", REQ("COPY"));
    check("/docs/dest", "original", 8);
    assert(!nd_mutations_init(state, 32, argv[3]));
    assert(!setenv("ND_TEST_FAIL_PUBLISH", "dest", 1));
    send(503, "/docs/src", "/docs/dest", REQ("COPY"));
    check("/docs/dest", "original", 8);
    send(503, "/docs/src", "/docs/dest", REQ("MOVE"));
    check("/docs/src/sub/child", "data", 4);
    check("/docs/dest", "original", 8);
    assert(!unsetenv("ND_TEST_FAIL_PUBLISH"));
    assert(!setenv("ND_TEST_BAD_PUT_REPORT", "bad-report", 1));
    PUT(500, "/docs/bad-report", "failure");
    missing("/docs/bad-report");
    assert(!unsetenv("ND_TEST_BAD_PUT_REPORT"));
    assert(!setenv("ND_TEST_LARGE_REPLY", "large-reply", 1));
    send(500, "/docs/large-reply", NULL, REQ("MKCOL"));
    missing("/docs/large-reply");
    assert(!unsetenv("ND_TEST_LARGE_REPLY"));
    no_stage();

    send(204, "/docs/src/bad", "/docs/dest", REQ("COPY"));
    check("/docs/dest", "a\0bc", 4);
    send(201, "/docs/src/bad", "/docs/new-copy", REQ("COPY", .overwrite = "F"));
    check("/docs/new-copy", "a\0bc", 4);
    PUT(201, "/docs/.finder-temp", "saved");
    send(412, "/docs/.finder-temp", "/docs/dest", REQ("MOVE", .overwrite = "F"));
    check("/docs/dest", "a\0bc", 4);
    send(204, "/docs/.finder-temp", "/docs/dest", REQ("MOVE"));
    missing("/docs/.finder-temp");
    check("/docs/dest", "saved", 5);
    send(204, "/docs/src", "/docs/shallow", REQ("MOVE"));
    missing("/docs/src");
    check("/docs/shallow/sub/child", "data", 4);
    send(204, "/docs/dest", "/docs/shallow", REQ("COPY"));
    check("/docs/shallow", "saved", 5);
    send(201, "/docs/shallow", "/docs/renamed", REQ("MOVE"));
    check("/docs/renamed", "saved", 5);
    send(204, "/docs/renamed", NULL, REQ("DELETE"));
    binned("renamed");
    send(404, "/docs/renamed", NULL, REQ("DELETE"));
    MK("/docs/collection");
    PUT(201, "/docs/collection/kid", "kid");
    send(204, "/docs/collection", NULL, REQ("DELETE", .depth = "infinity"));
    missing("/docs/collection/kid");
    binned("collection");
    no_stage();

    /* A projected descendant cannot fit: refuse before binning the target. */
    char segment[231], rel[OKD_MAX_PATH + 1], dst[260];
    memset(segment, 'x', sizeof segment - 1);
    segment[sizeof segment - 1] = 0;
    int n = snprintf(rel, sizeof rel, "long-source/%s/%s/%s/%s", segment, segment, segment, segment);
    assert(n > 0 && (size_t)n < sizeof rel);
    snprintf(dst, sizeof dst, "/docs/%s", segment);
    char *seed = NULL;
    assert(asprintf(&seed, "%s/long-seed", scratch) >= 0);
    FILE *fp = fopen(seed, "wb");
    assert(fp && fputs("seed", fp) >= 0 && !fclose(fp));
    json_free(core("put", docs, rel, seed, NULL));
    assert(!unlink(seed));
    free(seed);
    PUT(201, dst, "keep");
    send(414, "/docs/long-source", dst, REQ("MOVE"));
    send(414, "/docs/long-source", dst, REQ("COPY"));
    check(dst, "keep", 4);
    no_stage();
    puts("native DAV mutations integration tests passed");
    return 0;
}
