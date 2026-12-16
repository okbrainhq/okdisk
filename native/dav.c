/* dav.c - native WebDAV methods under /dav/ and the entry point of the OKPhotos direct API
 * (/_okdisk/v1/<op>, see dav_direct.c), on the real C engine (libokdisk.a, see dav_engine.c).
 *
 *   int dav_handle(app *a, const ok_request *req, ok_response *res)
 *     1 = not a DAV or direct path (the caller answers), 0 = response set, -1 = internal error.
 *
 * Contract: linux/server/API.md "Network share (WebDAV)" and linux/dav (Go). The mount is
 * /dav/<directory name>/<path>; /dav/ itself lists the live directories. Defaults are private and
 * read-only: OPTIONS, PROPFIND, GET and HEAD only. PUT, MKCOL, DELETE, MOVE, COPY and PROPPATCH
 * work only while du_writes_enabled() holds (a disposable pilot fixture with an explicit
 * ROOT/.okdisk-dav-writable marker, re-checked per request). Differences from the Go share are
 * listed below.
 *
 * Build: link build/libokdisk.a and -lsqlite3, -I linux/include (okdisk.h). Engine calls run in
 * process under a->data_mu (shared with files.c and admin.c's bin changes); the private staging
 * directory is RUN/dav inside this process's own mkdtemp directory a->run_tmp (0700, files are
 * unlinked as soon as they are open or published; nothing that predates the run is touched).
 *
 * Known gaps (preserved contract where it was safe; everything else is refused, not faked):
 *  - Headers: DAV, Allow and ETag are the standard ones (OkCore 0.3 final allows them; at most 4
 *    lines per reply). There is no Lock-Token (no locks) and no Last-Modified (the engine's browse
 *    has no times); Cache-Control is whatever the host sends. OPTIONS reaches the share through
 *    the write handler: 200 with DAV: 1 and Allow (DAV class 1 only, also when writable).
 *  - No conditional GET (If-None-Match -> 304), no If-Range; Range is ok_res_file's (single
 *    range), also on the direct `file`, `walk` and `batch` bodies, where Go ignores Range.
 *  - DAV class 1 only: LOCK/UNLOCK answer 501 and a mutation carrying an If header 412.
 *  - PROPPATCH changes nothing (every property 403); no getlastmodified/creationdate in PROPFIND
 *    and the direct API reports mtime -1 (the engine's browse has no times); root stat size 0.
 *  - Depth: infinity is answered one level deep (as the Go share); replies above 2 MiB are 507.
 *  - COPY of a collection, and MOVE of a collection into another directory: 501. Overwrite: T
 *    deletes a non-file destination to the bin first (not atomic with the move).
 *  - Shared directories (pools) are not served: the pool registry lives in the Go daemon.
 *  - No peer-IP ACL, no drain/policy generations, no upload budget shared with other routes;
 *    files above DU_MAX_FILE (256 MiB) are refused (413 PUT, 507 GET, direct `io`).
 *  - Whole-file staging: a GET, COPY or batch part is verified by the engine into a private file
 *    before the first byte is sent; batch parts are sent in index order (missing last), not
 *    streamed in completion order.
 *  - Case folding of direct-API names is ASCII-only (Go: Unicode EqualFold); markers and batch
 *    bodies must be strictly valid UTF-8 JSON (Go replaces invalid UTF-8).
 *  - Requests are serialised per app (a->data_mu held for the engine part of every request). */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "app.h"
#include "dav_direct.h"
#include "dav_engine.h"
#include "dav_util.h"
#include "dav_xml.h"
#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <unistd.h>

int dav_handle(app *a, const ok_request *req, ok_response *res);

#define DAV_ROOT "/dav"
#define ALLOW_RO "OPTIONS, PROPFIND, HEAD, GET"
#define ALLOW_RW "OPTIONS, PROPFIND, HEAD, GET, PUT, MKCOL, DELETE, MOVE, COPY, PROPPATCH"
#define XML_BODY_CAP (64 * 1024)
#define XML_REPLY_CAP ((size_t)2 << 20)

typedef struct {
    int root;                   /* /dav or /dav/ */
    char top[DU_MAX_SEGMENT + 1];
    char rel[DU_MAX_PATH + 1];  /* path inside the directory, "" for the directory itself */
    int trailing;
} dpath;

/* ---------------- replies ---------------- */

static const char *code_of(int st) {
    switch (st) {
    case 400: return "bad_request";
    case 403: return "forbidden";
    case 404: return "not_found";
    case 405: return "method_not_allowed";
    case 409: return "conflict";
    case 412: return "precondition_failed";
    case 413: return "too_large";
    case 415: return "unsupported_media_type";
    case 417: return "expectation_failed";
    case 501: return "not_implemented";
    case 502: return "bad_gateway";
    case 503: return "unavailable";
    case 507: return "insufficient_storage";
    default: return st >= 500 ? "internal" : "error";
    }
}

/* Status-only reply. 2xx carry no body; errors carry {"error":code,"message":msg}. */
static int reply(ok_response *res, int st, const char *msg, int writable) {
    int r = st < 300 ? ok_res_empty(res, st) : app_error(res, st, code_of(st), msg ? msg : code_of(st));
    if (r) return -1;
    if (st == 405 && ok_res_header(res, "Allow", writable ? ALLOW_RW : ALLOW_RO)) return -1;
    return 0;
}

static int reply_err(ok_response *res, const de_err *e, int writable) {
    return reply(res, de_http_status(e->code), e->msg[0] ? e->msg : e->code, writable);
}

/* ---------------- request parsing ---------------- */

/* Raw /dav target -> decoded path. 0 or an HTTP status. */
static int parse_target(const char *raw, dpath *p) {
    memset(p, 0, sizeof *p);
    size_t n = strlen(raw);
    if (n > 2048) return 414;
    for (size_t i = 0; i < n; i++)
        if ((unsigned char)raw[i] <= 0x20 || (unsigned char)raw[i] >= 0x7f) return 400;
    if (strncmp(raw, DAV_ROOT, 4) || (raw[4] && raw[4] != '/')) return 404;
    const char *s = raw + 4;
    if (!*s || !strcmp(s, "/")) {
        p->root = 1;
        return 0;
    }
    s++; /* past '/' */
    p->trailing = raw[n - 1] == '/';
    size_t rl = 0;
    int first = 1;
    while (*s) {
        const char *e = strchr(s, '/');
        size_t k = e ? (size_t)(e - s) : strlen(s);
        if (k == 0) return 400;
        char seg[DU_MAX_SEGMENT * 3 + 1];
        size_t sl;
        if (k > sizeof seg - 1 || du_pct_decode(s, k, seg, DU_MAX_SEGMENT + 1, &sl) || !du_valid_segment(seg, sl))
            return 400;
        if (first) {
            memcpy(p->top, seg, sl + 1);
            first = 0;
        } else {
            if (rl + (rl ? 1 : 0) + sl > DU_MAX_PATH) return 414;
            if (rl) p->rel[rl++] = '/';
            memcpy(p->rel + rl, seg, sl + 1);
            rl += sl;
        }
        if (!e) break;
        s = e + 1;
    }
    return 0;
}

/* Destination header -> decoded path under /dav. 0 or an HTTP status. */
static int parse_destination(const ok_request *req, dpath *d) {
    char v[4096], host[256];
    if (ok_req_header(req, "Destination", v, sizeof v) != OK_PARAM_OK || !*v) return 400;
    const char *path = v;
    if (!strncasecmp(v, "https://", 8)) return 502;
    if (!strncasecmp(v, "http://", 7)) {
        const char *auth = v + 7, *slash = strchr(auth, '/');
        size_t an = slash ? (size_t)(slash - auth) : strlen(auth);
        if (ok_req_header(req, "Host", host, sizeof host) != OK_PARAM_OK || strlen(host) != an ||
            strncasecmp(auth, host, an))
            return 502;
        path = slash ? slash : "/";
    }
    char raw[4096];
    snprintf(raw, sizeof raw, "%s", path);
    char *q = strpbrk(raw, "?#");
    if (q) *q = 0;
    int st = parse_target(raw, d);
    return st == 404 ? 502 : st; /* outside /dav: another server as far as DAV is concerned */
}

static int read_body(const ok_request *req, size_t cap, char **out, size_t *n) {
    *out = NULL;
    *n = 0;
    size_t size = ok_req_body_size(req);
    int fd = ok_req_body_fd(req);
    if (size == 0 || fd < 0) return 0;
    if (size > cap) return 413;
    char *b = malloc(size + 1);
    if (!b) return 500;
    size_t got = 0;
    while (got < size) {
        ssize_t r = pread(fd, b + got, size - got, (off_t)got);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) {
            free(b);
            return 500;
        }
        got += (size_t)r;
    }
    b[size] = 0;
    *out = b;
    *n = size;
    return 0;
}

/* Shared browser / framing guard of the DAV and direct routes (linux/dav requestGuard). */
static int request_guard(const ok_request *req) {
    char v[128];
    if (du_has_header(req, "Origin")) return 403;
    int r = ok_req_header(req, "Sec-Fetch-Site", v, sizeof v);
    if (r != OK_PARAM_MISSING && (r != OK_PARAM_OK || (*v && strcasecmp(v, "none") && strcasecmp(v, "same-origin"))))
        return 403;
    if (du_has_header(req, "Upgrade") || du_has_header(req, "Trailer")) return 400;
    r = ok_req_header(req, "Content-Encoding", v, sizeof v);
    if (r != OK_PARAM_MISSING && (r != OK_PARAM_OK || (*v && strcasecmp(v, "identity")))) return 415;
    r = ok_req_header(req, "Expect", v, sizeof v);
    if (r != OK_PARAM_MISSING && (r != OK_PARAM_OK || (*v && strcasecmp(v, "100-continue")))) return 417;
    return 0;
}

/* If-Match / If-None-Match against an item (strong "sha" tags, or *). 0 or 412. */
static int check_conditions(const ok_request *req, const de_item *it) {
    char v[1024], tag[80];
    snprintf(tag, sizeof tag, "\"%s\"", it->sha);
    int have = it->exists && !it->folder;
    if (ok_req_header(req, "If-Match", v, sizeof v) != OK_PARAM_MISSING) {
        if (!it->exists) return 412;
        if (strcmp(v, "*") && (!have || !strstr(v, tag))) return 412;
    }
    if (ok_req_header(req, "If-None-Match", v, sizeof v) != OK_PARAM_MISSING) {
        if (!strcmp(v, "*") ? it->exists : (have && strstr(v, tag) != NULL)) return 412;
    }
    return 0;
}

/* ---------------- read methods ---------------- */

static int do_get(app *a, const ok_request *req, ok_response *res, const dpath *p, int head, int w) {
    if (p->root || !p->rel[0]) return reply(res, 403, "a collection has no content", w);
    char dir[33];
    de_err e;
    de_item it;
    if (de_find_dir(a, p->top, dir, &e)) return reply_err(res, &e, w);
    if (de_stat(a, dir, p->rel, &it, &e)) return reply_err(res, &e, w);
    if (!it.exists) return reply(res, 404, "not found", w);
    if (it.folder) return reply(res, 403, "a collection has no content", w);
    if (p->trailing) return reply(res, 404, "not a collection", w);
    int fd;
    uint64_t size = it.size;
    char sha[65];
    memcpy(sha, it.sha, sizeof sha);
    if (head) {
        /* Same length as the file without reading it: a sparse staging file of that size. */
        char path[4096];
        fd = du_stage_file(a, path, sizeof path);
        if (fd >= 0) {
            unlink(path);
            if (ftruncate(fd, (off_t)size) != 0) {
                close(fd);
                fd = -1;
            }
        }
        if (fd < 0) return reply(res, 500, "cannot stage", w);
    } else {
        if (size > DU_MAX_FILE) return reply(res, 507, "file is larger than the native staging limit", w);
        if (de_get(a, dir, p->rel, DU_MAX_FILE, &fd, &size, sha, &e)) return reply_err(res, &e, w);
    }
    int r = ok_res_file(res, req, fd, "application/octet-stream");
    close(fd);
    if (r) return -1;
    char tag[80];
    snprintf(tag, sizeof tag, "\"%s\"", sha);
    return ok_res_header(res, "ETag", tag) ? -1 : 0;
}

static int propfind_depth(const ok_request *req, int *depth) {
    char v[32];
    int r = ok_req_header(req, "Depth", v, sizeof v);
    if (r == OK_PARAM_MISSING) { *depth = 1; return 0; } /* infinity, answered one level deep */
    if (r != OK_PARAM_OK) return 400;
    if (!strcmp(v, "0")) *depth = 0;
    else if (!strcmp(v, "1") || !strcasecmp(v, "infinity")) *depth = 1;
    else return 400;
    return 0;
}

static int send_xml(ok_response *res, dbuf *b, int st, int w) {
    if (b->oom) return reply(res, 500, "out of memory", w);
    if (b->len > XML_REPLY_CAP) return reply(res, 507, "listing too large for one reply", w);
    return ok_res_bytes(res, st, "application/xml; charset=utf-8", b->p, b->len) ? -1 : 0;
}

static int do_propfind(app *a, const ok_request *req, ok_response *res, const dpath *p, int w) {
    int depth;
    if (propfind_depth(req, &depth)) return reply(res, 400, "bad Depth", w);
    char *body;
    size_t n;
    int st = read_body(req, XML_BODY_CAP, &body, &n);
    if (st) return reply(res, st, "bad body", w);
    static dx_request rq_zero;
    dx_request *rq = malloc(sizeof *rq);
    if (!rq) { free(body); return reply(res, 500, "out of memory", w); }
    *rq = rq_zero;
    st = dx_parse_propfind(body, n, rq);
    free(body);
    if (st) { free(rq); return reply(res, st, "malformed PROPFIND body", w); }
    dbuf b;
    db_init(&b);
    dx_begin(&b);
    de_err e;
    int r = 0;
    if (p->root) {
        dx_res self = {"/dav/", 1, NULL, 0, NULL};
        dx_add(&b, rq, &self);
        de_dir *dirs = NULL;
        size_t nd = 0;
        if (depth && de_dirs(a, &dirs, &nd, &e)) { r = reply_err(res, &e, w); goto out; }
        for (size_t i = 0; i < nd; i++) {
            char href[DU_MAX_SEGMENT + 8];
            snprintf(href, sizeof href, "/dav/%s", dirs[i].name);
            dx_res c = {href, 1, dirs[i].name, 0, NULL};
            dx_add(&b, rq, &c);
        }
        free(dirs);
    } else {
        char dir[33];
        de_item it;
        if (de_find_dir(a, p->top, dir, &e) || de_stat(a, dir, p->rel, &it, &e)) { r = reply_err(res, &e, w); goto out; }
        if (!it.exists || (p->trailing && !it.folder)) { r = reply(res, 404, "not found", w); goto out; }
        char self_path[DU_MAX_PATH + DU_MAX_SEGMENT + 8];
        snprintf(self_path, sizeof self_path, "/dav/%s%s%s", p->top, p->rel[0] ? "/" : "", p->rel);
        const char *name = strrchr(self_path, '/') + 1;
        dx_res self = {self_path, it.folder, name, it.size, it.folder ? NULL : it.sha};
        dx_add(&b, rq, &self);
        if (depth && it.folder) {
            de_entry *v;
            size_t nv;
            if (de_list(a, dir, p->rel, &v, &nv, &e)) { r = reply_err(res, &e, w); goto out; }
            for (size_t i = 0; i < nv; i++) {
                char cp[sizeof self_path + DU_MAX_SEGMENT + 2];
                snprintf(cp, sizeof cp, "%s/%s", self_path, v[i].name);
                dx_res c = {cp, v[i].folder, v[i].name, v[i].size, v[i].folder ? NULL : v[i].sha};
                dx_add(&b, rq, &c);
                if (b.len > XML_REPLY_CAP) break;
            }
            de_entries_free(v, nv);
        }
    }
    dx_end(&b);
    r = send_xml(res, &b, 207, w);
out:
    db_free(&b);
    free(rq);
    return r;
}

/* ---------------- write methods (only with the write gate open) ---------------- */

static int do_put(app *a, const ok_request *req, ok_response *res, const dpath *p, int w) {
    if (p->root || !p->rel[0]) return reply(res, 403, "a directory cannot be replaced", w);
    if (p->trailing) return reply(res, 409, "a file name cannot end in /", w);
    if (du_has_header(req, "Content-Range")) return reply(res, 400, "partial PUT is not supported", w);
    uint64_t n = ok_req_body_size(req);
    int fd = ok_req_body_fd(req);
    if (n > DU_MAX_FILE) return reply(res, 413, "file is larger than the native staging limit", w);
    if (n && fd < 0) return reply(res, 500, "body unavailable", w);
    char dir[33];
    de_err e;
    de_item it;
    if (de_find_dir(a, p->top, dir, &e)) return reply(res, 409, "no such directory", w);
    if (de_stat(a, dir, p->rel, &it, &e)) return reply_err(res, &e, w);
    if (!it.parent_ok) return reply(res, 409, "parent folder does not exist", w);
    if (it.exists && it.folder) return reply(res, 405, "a folder exists at that path", w);
    if (check_conditions(req, &it)) return reply(res, 412, "precondition failed", w);
    if (de_put_fd(a, dir, p->rel, fd, n, "put", &e)) {
        if (!strcmp(e.code, "conflict")) return reply(res, 409, e.msg, w);
        return reply_err(res, &e, w);
    }
    return reply(res, it.exists ? 204 : 201, NULL, w);
}

static int do_mkcol(app *a, const ok_request *req, ok_response *res, const dpath *p, int w) {
    if (ok_req_body_size(req) > 0) return reply(res, 415, "MKCOL takes no body", w);
    if (p->root || !p->rel[0]) return reply(res, 405, "already exists", w);
    char dir[33];
    de_err e;
    de_item it;
    if (de_find_dir(a, p->top, dir, &e)) return reply(res, 409, "no such directory", w);
    if (de_stat(a, dir, p->rel, &it, &e)) return reply_err(res, &e, w);
    if (it.exists) return reply(res, 405, "already exists", w);
    if (!it.parent_ok) return reply(res, 409, "parent folder does not exist", w);
    const char *argv[] = {"folder-create", dir, p->rel};
    if (de_cmd(a, &e, 3, argv)) return reply_err(res, &e, w);
    return reply(res, 201, NULL, w);
}

static int remove_item(app *a, const char *dir, const char *rel, int folder, de_err *e) {
    const char *argv[] = {folder ? "folder-delete" : "delete", dir, rel};
    return de_cmd(a, e, 3, argv);
}

static int do_delete(app *a, const ok_request *req, ok_response *res, const dpath *p, int w) {
    if (p->root || !p->rel[0]) return reply(res, 403, "a whole directory cannot be deleted here", w);
    char dir[33], v[32];
    de_err e;
    de_item it;
    if (de_find_dir(a, p->top, dir, &e) || de_stat(a, dir, p->rel, &it, &e)) return reply_err(res, &e, w);
    if (!it.exists) return reply(res, 404, "not found", w);
    if (check_conditions(req, &it)) return reply(res, 412, "precondition failed", w);
    int r = ok_req_header(req, "Depth", v, sizeof v);
    if (it.folder && r != OK_PARAM_MISSING && (r != OK_PARAM_OK || strcasecmp(v, "infinity")))
        return reply(res, 400, "a collection is deleted with Depth: infinity", w);
    if (remove_item(a, dir, p->rel, it.folder, &e)) return reply_err(res, &e, w);
    return reply(res, 204, NULL, w);
}

static int is_below(const char *rel, const char *anc) {
    size_t n = strlen(anc);
    return !strncmp(rel, anc, n) && rel[n] == '/';
}

static int do_copy_move(app *a, const ok_request *req, ok_response *res, const dpath *p, int move, int w) {
    if (p->root || !p->rel[0]) return reply(res, 403, "a whole directory cannot be moved or copied here", w);
    dpath d;
    int st = parse_destination(req, &d);
    if (st) return reply(res, st, "bad Destination", w);
    if (d.root || !d.rel[0]) return reply(res, 403, "a whole directory cannot be replaced", w);
    char v[16];
    int overwrite = 1, r = ok_req_header(req, "Overwrite", v, sizeof v);
    if (r != OK_PARAM_MISSING) {
        if (r != OK_PARAM_OK || (strcmp(v, "T") && strcmp(v, "F"))) return reply(res, 400, "bad Overwrite", w);
        overwrite = v[0] == 'T';
    }
    char sdir[33], ddir[33];
    de_err e;
    de_item src, dst;
    if (de_find_dir(a, p->top, sdir, &e) || de_stat(a, sdir, p->rel, &src, &e)) return reply_err(res, &e, w);
    if (!src.exists || (p->trailing && !src.folder)) return reply(res, 404, "not found", w);
    if (de_find_dir(a, d.top, ddir, &e)) return reply(res, 409, "no such destination directory", w);
    int same = !strcmp(sdir, ddir);
    if (same && !strcmp(p->rel, d.rel)) return reply(res, 403, "source and destination are the same", w);
    if (same && (is_below(d.rel, p->rel) || is_below(p->rel, d.rel)))
        return reply(res, 409, "source and destination overlap", w);
    if (src.folder && (!move || !same))
        return reply(res, 501, "collections are only moved within one directory", w);
    if (de_stat(a, ddir, d.rel, &dst, &e)) return reply_err(res, &e, w);
    if (!dst.parent_ok) return reply(res, 409, "destination parent folder does not exist", w);
    if (dst.exists && !overwrite) return reply(res, 412, "destination exists", w);
    /* Overwrite: T deletes the destination first (to the bin), except a file replaced by a file,
     * which is one atomic engine "put". */
    int replace_in_place = dst.exists && !dst.folder && !src.folder && !(move && same);
    if (dst.exists && !replace_in_place && remove_item(a, ddir, d.rel, dst.folder, &e)) return reply_err(res, &e, w);
    if (move && same) {
        const char *argv[] = {"move", sdir, p->rel, d.rel};
        if (de_cmd(a, &e, 4, argv)) return reply_err(res, &e, w);
    } else {
        int fd;
        uint64_t size;
        char sha[65];
        if (src.size > DU_MAX_FILE) return reply(res, 507, "file is larger than the native staging limit", w);
        if (de_get(a, sdir, p->rel, DU_MAX_FILE, &fd, &size, sha, &e)) return reply_err(res, &e, w);
        r = de_put_fd(a, ddir, d.rel, fd, size, "put", &e);
        close(fd);
        if (r) return reply_err(res, &e, w);
        if (move && remove_item(a, sdir, p->rel, 0, &e)) return reply_err(res, &e, w);
    }
    return reply(res, dst.exists ? 204 : 201, NULL, w);
}

static int do_proppatch(app *a, const ok_request *req, ok_response *res, const dpath *p, int w) {
    char *body;
    size_t n;
    int st = read_body(req, XML_BODY_CAP, &body, &n);
    if (st) return reply(res, st, "bad body", w);
    dx_request *rq = calloc(1, sizeof *rq);
    if (!rq) { free(body); return reply(res, 500, "out of memory", w); }
    st = dx_parse_proppatch(body, n, rq);
    free(body);
    int r;
    if (st) {
        r = reply(res, st, "malformed PROPPATCH body", w);
        free(rq);
        return r;
    }
    de_item it = {.exists = 1, .folder = 1};
    char dir[33];
    de_err e;
    if (!p->root && (de_find_dir(a, p->top, dir, &e) || de_stat(a, dir, p->rel, &it, &e))) r = reply_err(res, &e, w);
    else if (!it.exists) r = reply(res, 404, "not found", w);
    else {
        char self_path[DU_MAX_PATH + DU_MAX_SEGMENT + 8];
        if (p->root) snprintf(self_path, sizeof self_path, "/dav/");
        else snprintf(self_path, sizeof self_path, "/dav/%s%s%s", p->top, p->rel[0] ? "/" : "", p->rel);
        dbuf b;
        db_init(&b);
        dx_begin(&b);
        dx_add_refused(&b, self_path, it.folder, rq);
        dx_end(&b);
        r = send_xml(res, &b, 207, w);
        db_free(&b);
    }
    free(rq);
    return r;
}

/* ---------------- dispatch ---------------- */

static int is_mutation(const char *m) {
    static const char *const M[] = {"PUT", "MKCOL", "DELETE", "MOVE", "COPY", "PROPPATCH", "LOCK", "UNLOCK"};
    for (size_t i = 0; i < sizeof M / sizeof M[0]; i++)
        if (!strcmp(m, M[i])) return 1;
    return 0;
}

static int serve_dav(app *a, const ok_request *req, ok_response *res, int guard) {
    const char *m = ok_req_method(req);
    int w = du_writes_enabled(a);
    if (guard) return reply(res, guard, "request refused", w);
    dpath p;
    int st = parse_target(ok_req_path(req), &p);
    if (st) return reply(res, st, "bad path", w);
    int mutation = is_mutation(m);
    int read = !strcmp(m, "OPTIONS") || !strcmp(m, "PROPFIND") || !strcmp(m, "GET") || !strcmp(m, "HEAD");
    if (!read && !mutation) return reply(res, 405, "method not allowed", w);
    if (mutation && !w) return reply(res, 405, "this share is read-only", 0);
    int xml = !strcmp(m, "PROPFIND") || !strcmp(m, "PROPPATCH");
    if (ok_req_body_size(req) > 0 && !xml && strcmp(m, "PUT") && strcmp(m, "MKCOL"))
        return reply(res, 400, "unexpected body", w);
    if (!strcmp(m, "OPTIONS")) {
        if (ok_res_empty(res, 200)) return -1;
        /* class 1 only (no LOCK), so "1" also when writable (Go: "1, 2") */
        return ok_res_header(res, "DAV", "1") || ok_res_header(res, "Allow", w ? ALLOW_RW : ALLOW_RO) ? -1 : 0;
    }
    if (!strcmp(m, "LOCK") || !strcmp(m, "UNLOCK")) return reply(res, 501, "locks are not implemented", w);
    if (mutation && du_has_header(req, "If")) return reply(res, 412, "no lock tokens are issued here", w);
    if (pthread_mutex_lock(&a->data_mu)) return -1;
    int r;
    if (!strcmp(m, "GET") || !strcmp(m, "HEAD")) r = do_get(a, req, res, &p, !strcmp(m, "HEAD"), w);
    else if (!strcmp(m, "PROPFIND")) r = do_propfind(a, req, res, &p, w);
    else if (!strcmp(m, "PUT")) r = do_put(a, req, res, &p, w);
    else if (!strcmp(m, "MKCOL")) r = do_mkcol(a, req, res, &p, w);
    else if (!strcmp(m, "DELETE")) r = do_delete(a, req, res, &p, w);
    else if (!strcmp(m, "MOVE") || !strcmp(m, "COPY")) r = do_copy_move(a, req, res, &p, !strcmp(m, "MOVE"), w);
    else r = do_proppatch(a, req, res, &p, w);
    pthread_mutex_unlock(&a->data_mu);
    return r;
}

/* The direct API's raw target: one literal operation segment, no escaping, no trailing slash. */
static const char *direct_op(const ok_request *req) {
    const char *path = ok_req_path(req);
    size_t n = strlen(DAV_DIRECT_PREFIX);
    if (strncmp(path, DAV_DIRECT_PREFIX, n)) return NULL;
    const char *op = path + n;
    if (!*op || strpbrk(op, "/%") || !strcmp(op, ".") || !strcmp(op, "..")) return NULL;
    char v[8];
    if (ok_req_header(req, "X-OKDisk-API", v, sizeof v) != OK_PARAM_OK || strcmp(v, "1")) return NULL;
    return op;
}

int dav_handle(app *a, const ok_request *req, ok_response *res) {
    if (!a || !req || !res) return -1;
    const char *path = ok_req_path(req);
    if (!path) return 1;
    const char *op = direct_op(req);
    if (op) return dav_direct(a, req, res, op, request_guard(req), du_writes_enabled(a));
    if (strncmp(path, DAV_ROOT, 4) || (path[4] && path[4] != '/')) return 1;
    return serve_dav(a, req, res, request_guard(req));
}
