/* dav.c - native WebDAV methods under /dav/ and the entry point of the OKPhotos direct API
 * (/_okdisk/v1/<op>, see dav_direct.c), on the real C engine (libokdisk.a, see dav_engine.c).
 *
 *   int dav_handle(app *a, const ok_request *req, ok_response *res)
 *     1 = not a DAV or direct path (the caller answers), 0 = response set, -1 = internal error.
 *   int dav_handle_share(app *a, const net_req *nr, const ok_request *req, ok_response *res)
 *     the network share of service.json (net_wire.c): the same methods with the share's "/" at
 *     "/" (no /dav mount), net_share_guard instead of the fixture guard, and net_share_authorize
 *     (writable flag, peer ACL per top-level directory or shared directory, read-only fallback)
 *     instead of du_writes_enabled; the policy is re-checked under a->data_mu before a commit.
 *
 * Contract: the Go share, linux/dav (dav.go ServeHTTP, meta.go, propfind.go, path.go,
 * pool_promote.go for MOVE/COPY across top-level directories), mounted at /dav: the share's "/"
 * is /dav/, "/<directory name>/<path>" is /dav/<directory name>/<path>. Status codes, headers and
 * XML bodies follow Go's; the differences are listed below and in native/DAV.md.
 *
 * Defaults are private and read-only: OPTIONS, PROPFIND, GET and HEAD (DAV: 1). PUT, MKCOL,
 * DELETE, MOVE, COPY, PROPPATCH, LOCK and UNLOCK work only while du_writes_enabled() holds (a
 * disposable pilot fixture with the explicit ROOT/.okdisk-dav-writable marker, re-checked per
 * request; Go's `writable`); the share is then class 2 (DAV: 1, 2), as Go.
 *
 * Locks and dead properties are process-local (dav_meta.c, as Go's MetaStore). Every engine call
 * of a request runs under a->data_mu (shared with files.c, admin.c and pool.c), so each request's
 * check-then-act sequence (preconditions, lock checks, then the change) is atomic within this
 * process; other processes are fenced only by the engine's own state lock.
 *
 * Differences from Go (kept, refused or documented, never faked):
 *  - Error replies carry Go's status with an empty body (Content-Length: 0), but no
 *    "Connection: close" (the host decides); at most 4 extra header lines per reply.
 *  - GET: a matching If-Range gets the whole file (200) instead of the range (the host applies
 *    Range only without If-Range); 416 carries no Content-Range header (not settable); 304 also
 *    carries the host's immutable Cache-Control. Range is the host's single range.
 *  - Whole-file staging: a GET, COPY or transfer stages the verified file first; files above
 *    app_share_max_bytes(a) (default 8 GiB on 64-bit OkCore 0.4.2, clamped to OK_MAX_UPLOAD) are
 *    413 (Go: the share's --max-temp-bytes).
 *  - PROPFIND replies above 2 MiB are 507 (the host's body limit).
 *  - A direct rename checks that the destination is free under a->data_mu, then moves (Go's core
 *    re-checks inside the commit); an external okdiskctl racing in between is not fenced.
 *  - Shared directories (pools): reads through the pool module (pool_share.c: the root lists
 *    them under their served names, PROPFIND merges the members, GET reads from the holder);
 *    writes as pool_write.go (pool_share_write.c decides the member, the journal runs what spans
 *    members): PUT, MKCOL, DELETE, MOVE and COPY of a file, MOVE of a collection, PROPPATCH of
 *    the mtime, LOCK of an unmapped name; COPY of a collection is 405 (as Go). A MOVE/COPY across
 *    top-level directories with a shared directory on either side (Go pool_promote.go) is 405.
 *    The direct API reads and writes them the same way (dav_direct.c).
 *  - Framing as dav.go: one "chunked" coding for PUT and the XML methods (else 501 / 400).
 *  - Case folding of direct-API names is ASCII-only (Go: Unicode EqualFold). */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "app.h"
#include "net_service.h"
#include "pool_api.h"
#include "dav_direct.h"
#include "dav_engine.h"
#include "dav_meta.h"
#include "dav_transfer.h"
#include "dav_util.h"
#include "dav_xml.h"
#include <errno.h>
#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <unistd.h>

int dav_handle(app *a, const ok_request *req, ok_response *res);
int dav_handle_share(app *a, const net_req *nr, const ok_request *req, ok_response *res);

#define DAV_ROOT "/dav"
#define ALLOW_RO "OPTIONS, PROPFIND, HEAD, GET"
#define ALLOW_RW "OPTIONS, PROPFIND, HEAD, GET, PUT, MKCOL, DELETE, MOVE, COPY, PROPPATCH, LOCK, UNLOCK"
#define XML_REPLY_CAP ((size_t)2 << 20)
#define STAGE_PREFIX ".okdisk-dav-stage-"
#define MAX_COPY_NODES 65536
#define MAX_TREE_DEPTH 256
#define PATH_BUF (DU_TARGET_LIMIT + 2)

/* One request. */
typedef struct {
    app *a;
    const ok_request *req;
    ok_response *res;
    const char *m;
    const net_req *nr;           /* the network share's request policy, NULL on /dav */
    int w;                       /* the write gate (Go: access == rw) */
    char host[256];
    char path[PATH_BUF];
    int trailing;
    char dst[PATH_BUF];          /* MOVE/COPY Destination ("" otherwise) */
    int dst_trailing;
    int has_if, if_bad;
    char ifv[DM_IF_MAX + 2];
    int pool;                    /* the request path lies in a shared directory (pool_write.go) */
    char pool_id[33];
    int known_plain;             /* ACL-pinned plain directory id from net_share_authorize */
    char known_dir[33];
    char top[DU_MAX_SEGMENT + 1];
} dv;

static void unlock_if(app *a, int *held) {
    if (held && *held) {
        pthread_mutex_unlock(&a->data_mu);
        *held = 0;
    }
}

/* An item as linux/dav Item: what a path is. */
typedef struct {
    int collection;
    char dir[33];                /* "" for "/" */
    char name[DU_MAX_SEGMENT + 8];
    const char *rel;             /* into the looked-up path ("" for "/" and "/top") */
    uint64_t size;
    char sha[65];
    int has_mtime;
    int64_t mtime;
    long long gen;
    int pool;                    /* inside a shared directory: dir is the member holding it */
    char pool_id[33];
} dv_item;

/* ---------------- replies ---------------- */

/* writeStatus / writeReject: an empty body with Content-Length: 0 (204: none). Go's writeStatus
 * sends a 405 without Allow; the host would then add its own generic Allow, so every 405 here
 * names the share's methods (a documented difference). */
static int status(dv *r, int st) {
    if (ok_res_empty(r->res, st)) return -1;
    if (st == 405 && ok_res_header(r->res, "Allow", r->w ? ALLOW_RW : ALLOW_RO)) return -1;
    return 0;
}

static int xml_reply(dv *r, int st, const dbuf *b) {
    if (b->oom) return status(r, 500);
    if (b->len > XML_REPLY_CAP) return status(r, 507);
    return ok_res_bytes(r->res, st, "application/xml; charset=utf-8", b->p, b->len) ? -1 : 0;
}

/* ---------------- lookups (linux/dav Core.Lookup, read error mapping) ---------------- */

static int dv_lookup(app *a, const char *path, dv_item *it) {
    memset(it, 0, sizeof *it);
    it->mtime = -1;
    it->rel = "";
    if (!strcmp(path, "/")) {
        it->collection = 1;
        strcpy(it->name, "OKDisk");
        return 0;
    }
    char top[DU_MAX_SEGMENT + 1];
    const char *rel;
    du_dav_split(path, top, sizeof top, &rel);
    de_err e;
    de_item d;
    if (de_lookup_dav(a, top, rel, 0, it->dir, &d, NULL, NULL, &e)) {
        /* not a plain directory: a shared directory served under that name */
        if (strcmp(e.code, "not_found")) return de_http_read(e.code);
        int f = pool_share_find(top, it->pool_id);
        if (f < 0) return 500;
        if (!f) return de_http_read(e.code);
        pool_share_item pi;
        int st = pool_share_locate(it->pool_id, rel, &pi);
        if (st) return st;
        if (!pi.folder && !pi.available) return 503;
        it->pool = 1;
        memcpy(it->dir, pi.member, 33);
        if (de_stat(a, it->dir, rel, &d, &e)) return de_http_read(e.code);
    }
    if (!d.exists) return 404;
    it->rel = rel;
    it->collection = d.folder;
    const char *slash = strrchr(path, '/');
    snprintf(it->name, sizeof it->name, "%s", slash ? slash + 1 : path);
    it->size = d.folder ? 0 : d.size;
    memcpy(it->sha, d.folder ? "" : d.sha, d.folder ? 1 : 65);
    it->has_mtime = *rel ? d.has_mtime : 0;
    it->mtime = it->has_mtime ? d.mtime : -1;
    it->gen = d.gen;
    return 0;
}

/* dm_lookup_fn for the If header */
static int meta_lookup(void *ctx, const char *path, int *exists, char sha[65]) {
    dv *r = ctx;
    *exists = 0;
    sha[0] = 0;
    if (r->nr && net_req_acl_rules(r->nr) > 0 && strcmp(path, "/") != 0) {
        char top[DU_MAX_SEGMENT + 1];
        const char *rel;
        du_dav_split(path, top, sizeof top, &rel);
        if (net_share_authorize(r->nr, top, 0, NULL) != 0) return 403;
    }
    dv_item it;
    int st = dv_lookup(r->a, path, &it);
    if (st == 404) return 0;
    if (st) return st;
    *exists = 1;
    memcpy(sha, it.sha, 65);
    return 0;
}

static int check_locks(dv *r, const char *method, const char *path, const char *dst) {
    return dm_check_locks(method, r->has_if, r->if_bad, r->ifv, r->host, path, dst, meta_lookup, r);
}

/* ---------------- HTTP preconditions (path.go) ---------------- */

static int has_conditions(dv *r) {
    char v[256];
    if (du_header(r->req, "If-Match", v, sizeof v) || du_header(r->req, "If-None-Match", v, sizeof v)) return 1;
    int64_t t;
    return du_header(r->req, "If-Unmodified-Since", v, sizeof v) == 1 && !du_parse_imf(v, 0, &t);
}

static void etag_of(const dv_item *it, char tag[80]) {
    if (!it || it->collection || !du_is_hex(it->sha, 64)) tag[0] = 0;
    else snprintf(tag, 80, "\"%s\"", it->sha);
}

/* evalHTTPConditions; it NULL = the resource does not exist. */
static int eval_conditions(dv *r, const dv_item *it, int cache_read) {
    char match[4096], none[4096], ius[128] = "", ims[128] = "", tag[80], date[40] = "";
    int has_match = du_header(r->req, "If-Match", match, sizeof match) != 0;
    int has_none = du_header(r->req, "If-None-Match", none, sizeof none) != 0;
    int has_ius = !has_match && du_header(r->req, "If-Unmodified-Since", ius, sizeof ius) != 0;
    int has_ims = cache_read && !has_none && du_header(r->req, "If-Modified-Since", ims, sizeof ims) != 0;
    etag_of(it, tag);
    if (it && it->has_mtime) du_http_date(it->mtime, date);
    int has_date = it && *date;
    int64_t when;
    if (has_match && (!it || !du_match_etag_list(match, tag, 0))) return 412;
    if (has_ius && has_date && !du_parse_imf(ius, 0, &when) && it->mtime > when) return 412;
    if (has_none && it && du_match_etag_list(none, tag, 1)) return cache_read ? 304 : 412;
    if (has_ims && has_date && !du_parse_imf(ims, 0, &when) && it->mtime <= when) return 304;
    return 0;
}

/* checkWriteHTTPPreconditions */
static int write_preconditions(dv *r, const char *path, int trailing, const char *dst, int dst_trailing) {
    if (!trailing && !dst_trailing && !has_conditions(r)) return 0;
    dv_item it;
    int st = dv_lookup(r->a, path, &it);
    if (st) {
        if (st != 404) return st;
        if (trailing && !strcmp(r->m, "LOCK")) return 404;
        return eval_conditions(r, NULL, 0);
    }
    if (trailing && !it.collection) return 404;
    if (dst_trailing && !it.collection) return 409;
    if ((st = eval_conditions(r, &it, 0))) return st;
    if (dst_trailing && dst && *dst) {
        dv_item d;
        st = dv_lookup(r->a, dst, &d);
        if (st && st != 404) return st;
        if (!st && !d.collection) return 409;
    }
    return 0;
}

/* checkWriteUnderLock (the write gate was checked by the caller) */
static int write_checks(dv *r, const char *path, int trailing, const char *dst, int dst_trailing) {
    int st = write_preconditions(r, path, trailing, dst, dst_trailing);
    return st ? st : check_locks(r, r->m, path, dst);
}

/* ---------------- body ---------------- */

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
        ssize_t k = pread(fd, b + got, size - got, (off_t)got);
        if (k < 0 && errno == EINTR) continue;
        if (k <= 0) {
            free(b);
            return 400;
        }
        got += (size_t)k;
    }
    b[size] = 0;
    *out = b;
    *n = size;
    return 0;
}

/* ---------------- PROPFIND (propfind.go) ---------------- */

static void pf_response(dbuf *b, const dx_propfind *q, const char *path, const dv_item *it, int writable) {
    db_puts(b, "<D:response><D:href>");
    db_dav_href(b, path, it->collection);
    db_puts(b, "</D:href>");
    char tag[80], http_date[40] = "", iso[40] = "";
    etag_of(it, tag);
    if (it->has_mtime) {
        du_http_date(it->mtime, http_date);
        du_iso_date(it->mtime, iso);
    }
    unsigned live = DX_P_DISPLAY | DX_P_RESOURCE | DX_P_SUPPORTEDLOCK | DX_P_LOCKDISCOVERY | DX_P_PRIVILEGES;
    if (!it->collection) live |= DX_P_LENGTH | DX_P_TYPE;
    if (*tag) live |= DX_P_ETAG;
    if (*http_date) live |= DX_P_MODIFIED;
    if (*iso) live |= DX_P_CREATION;
    unsigned okb = q->wanted & live, missing = q->wanted & ~live;
    int names = q->mode == DX_PF_NAMES;
    if (names) okb = live;
    else if (q->mode == DX_PF_ALL) okb |= live & ~(unsigned)DX_P_PRIVILEGES;
    dbuf ok;
    db_init(&ok);
    for (int i = 0; i < DX_LIVE_COUNT; i++) {
        unsigned bit = 1u << i;
        if (!(okb & bit)) continue;
        if (bit == DX_P_LOCKDISCOVERY) { dm_lockdiscovery_xml(&ok, path, names); continue; }
        if (bit == DX_P_SUPPORTEDLOCK && writable) { dm_supportedlock_xml(&ok, names); continue; }
        db_printf(&ok, "<D:%s", dx_live_names[i]);
        if (names || bit == DX_P_SUPPORTEDLOCK || (bit == DX_P_RESOURCE && !it->collection)) {
            db_puts(&ok, "/>");
            continue;
        }
        db_puts(&ok, ">");
        switch (bit) {
        case DX_P_DISPLAY: db_xml_go(&ok, *it->name && strcmp(it->name, "/") ? it->name : "OKDisk", 0); break;
        case DX_P_RESOURCE: db_puts(&ok, "<D:collection/>"); break;
        case DX_P_LENGTH: db_printf(&ok, "%llu", (unsigned long long)it->size); break;
        case DX_P_TYPE: db_puts(&ok, du_content_type(it->name)); break;
        case DX_P_ETAG: db_puts(&ok, tag); break;
        case DX_P_MODIFIED: db_puts(&ok, http_date); break;
        case DX_P_CREATION: db_puts(&ok, iso); break;
        case DX_P_PRIVILEGES:
            db_puts(&ok, writable ? "<D:privilege><D:read/></D:privilege><D:privilege><D:write/></D:privilege>"
                                  : "<D:privilege><D:read/></D:privilege>");
            break;
        }
        db_printf(&ok, "</D:%s>", dx_live_names[i]);
    }
    if (q->mode == DX_PF_ALL || names) dm_all_dead_props(&ok, path, names);
    int nmissing_unknown = 0;
    int unknown_missing[64];
    for (int i = 0; i < q->nunknown; i++) {
        dbuf v;
        db_init(&v);
        int found = dm_dead_prop(&v, path, q->unknown[i].ns, q->unknown[i].local, 0);
        if (!found) unknown_missing[nmissing_unknown++] = i;
        else if (q->mode != DX_PF_ALL) db_put(&ok, v.p ? v.p : "", v.len);
        db_free(&v);
    }
    if (ok.len || (!missing && !nmissing_unknown)) {
        db_puts(b, "<D:propstat><D:prop>");
        db_put(b, ok.p ? ok.p : "", ok.len);
        db_puts(b, "</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>");
    }
    if (ok.oom) b->oom = 1;
    db_free(&ok);
    if (missing || nmissing_unknown) {
        db_puts(b, "<D:propstat><D:prop>");
        for (int i = 0; i < DX_LIVE_COUNT; i++)
            if (missing & (1u << i)) db_printf(b, "<D:%s/>", dx_live_names[i]);
        for (int i = 0; i < nmissing_unknown; i++)
            dx_prop_name_empty(b, q->unknown[unknown_missing[i]].ns, q->unknown[unknown_missing[i]].local);
        db_puts(b, "</D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>");
    }
    db_puts(b, "</D:response>");
}

static int cmp_dir_name(const void *x, const void *y) {
    return strcmp(((const de_dir *)x)->name, ((const de_dir *)y)->name);
}

static int do_propfind(dv *r, const char *body, size_t n, int *lock_held) {
    char depth[32];
    int hd = du_header(r->req, "Depth", depth, sizeof depth);
    if (hd <= 0 || !strcasecmp(depth, "infinity")) {
        if (hd < 0) return status(r, 400);
        static const char fin[] = "<D:error xmlns:D=\"DAV:\"><D:propfind-finite-depth/></D:error>";
        return ok_res_bytes(r->res, 403, "application/xml; charset=utf-8", fin, sizeof fin - 1) ? -1 : 0;
    }
    if (strcmp(depth, "0") && strcmp(depth, "1")) return status(r, 400);
    dx_propfind q;
    int st = dx_parse_propfind(body, n, &q);
    if (st) return status(r, st);
    int children = depth[0] == '1';
    dv_item self;
    de_entry *plain_kids = NULL;
    size_t nplain_kids = 0;
    int have_plain_kids = 0;
    int rc;
    if (strcmp(r->path, "/") != 0 && !r->pool) {
        /* Single-open lookup (and immediate children for Depth: 1) for plain directory PROPFIND. */
        char top[DU_MAX_SEGMENT + 1];
        const char *rel;
        du_dav_split(r->path, top, sizeof top, &rel);
        de_item d;
        de_err le;
        memset(&self, 0, sizeof self);
        self.mtime = -1;
        self.rel = rel;
        if (de_lookup_dav(r->a, top, rel, children, self.dir, &d,
                          children ? &plain_kids : NULL, children ? &nplain_kids : NULL, &le) == 0) {
            if (r->known_plain && strcmp(self.dir, r->known_dir) != 0) {
                de_entries_free(plain_kids, nplain_kids);
                rc = status(r, 403);
                goto out;
            }
            if (!d.exists) {
                de_entries_free(plain_kids, nplain_kids);
                rc = status(r, 404);
                goto out;
            }
            self.collection = d.folder;
            const char *slash = strrchr(r->path, '/');
            snprintf(self.name, sizeof self.name, "%.*s", (int)(sizeof self.name - 1), slash ? slash + 1 : r->path);
            self.size = d.folder ? 0 : d.size;
            memcpy(self.sha, d.folder ? "" : d.sha, d.folder ? 1 : 65);
            self.has_mtime = *rel ? d.has_mtime : 0;
            self.mtime = self.has_mtime ? d.mtime : -1;
            self.gen = d.gen;
            have_plain_kids = children && d.folder;
        } else if (!strcmp(le.code, "not_found")) {
            char pid[33];
            int f = pool_share_find(top, pid);
            if (f < 0) { rc = status(r, 500); goto out; }
            if (!f) { rc = status(r, 404); goto out; }
            if (r->known_plain) { rc = status(r, 403); goto out; }
            unlock_if(r->a, lock_held);
            pool_share_before_request(pid);
            if (pthread_mutex_lock(&r->a->data_mu)) { rc = -1; goto out; }
            *lock_held = 1;
            if ((st = dv_lookup(r->a, r->path, &self))) { rc = status(r, st); goto out; }
        } else {
            rc = status(r, de_http_read(le.code));
            goto out;
        }
    } else {
        if (r->pool && !*lock_held) {
            if (pthread_mutex_lock(&r->a->data_mu)) { rc = -1; goto out; }
            *lock_held = 1;
        }
        if ((st = dv_lookup(r->a, r->path, &self))) {
            rc = status(r, st);
            goto out;
        }
    }
    if (r->trailing && !self.collection) { de_entries_free(plain_kids, nplain_kids); rc = status(r, 404); goto out; }
    if ((st = eval_conditions(r, &self, 0))) { de_entries_free(plain_kids, nplain_kids); rc = status(r, st); goto out; }
    dbuf b;
    db_init(&b);
    db_puts(&b, "<?xml version=\"1.0\" encoding=\"utf-8\"?><D:multistatus xmlns:D=\"DAV:\">");
    pf_response(&b, &q, r->path, &self, r->w);
    de_err e;
    if (children && !strcmp(r->path, "/")) {
        de_dir *dirs = NULL;
        size_t nd = 0, np = 0;
        if (de_dirs(r->a, &dirs, &nd, &e)) { db_free(&b); rc = status(r, de_http_read(e.code)); goto out; }
        /* the served shared directories next to the plain ones (Go poolRootItems) */
        pool_served *pools = NULL;
        if (pool_share_served(&pools, &np) != 0) pools = NULL, np = 0;
        de_dir *all = realloc(dirs, (nd + np + 1) * sizeof *all);
        if (!all) { free(dirs); free(pools); db_free(&b); rc = status(r, 500); goto out; }
        dirs = all;
        for (size_t i = 0; i < np; i++) {
            size_t nl = strlen(pools[i].name);
            if (!du_valid_segment(pools[i].name, nl) || nl >= sizeof dirs[nd].name) continue;
            memcpy(dirs[nd].id, pools[i].id, 33);
            memcpy(dirs[nd].name, pools[i].name, nl + 1);
            dirs[nd].pool = 1;
            nd++;
        }
        free(pools);
        qsort(dirs, nd, sizeof *dirs, cmp_dir_name);
        for (size_t i = 0; i < nd && b.len <= XML_REPLY_CAP; i++) {
            /* Go: with an ACL only the children the peer may read are listed */
            if (r->nr && !net_root_child_visible(r->nr, dirs[i].id)) continue;
            dv_item c = {.collection = 1, .mtime = -1, .rel = "", .pool = dirs[i].pool};
            snprintf(c.name, sizeof c.name, "%s", dirs[i].name);
            memcpy(c.dir, dirs[i].id, 33);
            char cp[DU_MAX_SEGMENT + 2];
            snprintf(cp, sizeof cp, "/%s", dirs[i].name);
            int w = r->nr ? net_dir_access(r->nr, dirs[i].id) == NET_RW : r->w; /* a pool: by its pool id */
            pf_response(&b, &q, cp, &c, w);
        }
        free(dirs);
    } else if (children && self.collection && self.pool) {
        pool_share_child *v;
        size_t nv;
        if ((st = pool_share_list(self.pool_id, self.rel, &v, &nv))) { db_free(&b); rc = status(r, st); goto out; }
        for (size_t i = 0; i < nv && b.len <= XML_REPLY_CAP; i++) {
            char rel[PATH_BUF + DU_MAX_SEGMENT + 2];
            de_item d;
            if (du_join(rel, sizeof rel, self.rel, v[i].name) || de_stat(r->a, v[i].member, rel, &d, &e) || !d.exists)
                continue; /* changed since the listing */
            dv_item c = {.collection = d.folder, .mtime = -1, .rel = "", .pool = 1};
            snprintf(c.name, sizeof c.name, "%s", v[i].name);
            memcpy(c.dir, v[i].member, 33);
            if (!c.collection) {
                c.size = d.size;
                memcpy(c.sha, d.sha, 65);
            }
            c.has_mtime = d.has_mtime;
            c.mtime = d.has_mtime ? d.mtime : -1;
            char cp[PATH_BUF + DU_MAX_SEGMENT + 2];
            snprintf(cp, sizeof cp, "%s/%s", r->path, v[i].name);
            pf_response(&b, &q, cp, &c, r->w);
        }
        pool_share_list_free(v, nv);
    } else if (children && self.collection) {
        de_entry *v = plain_kids;
        size_t nv = nplain_kids;
        plain_kids = NULL;
        nplain_kids = 0;
        if (!have_plain_kids && de_list(r->a, self.dir, self.rel, &v, &nv, &e)) {
            db_free(&b);
            rc = status(r, de_http_read(e.code));
            goto out;
        }
        for (size_t i = 0; i < nv && b.len <= XML_REPLY_CAP; i++) {
            dv_item c = {.collection = v[i].folder, .mtime = -1, .rel = ""};
            snprintf(c.name, sizeof c.name, "%s", v[i].name);
            memcpy(c.dir, self.dir, 33);
            if (!c.collection) {
                c.size = v[i].size;
                memcpy(c.sha, v[i].sha, 65);
            }
            c.has_mtime = v[i].has_mtime;
            c.mtime = v[i].has_mtime ? v[i].mtime : -1;
            char cp[PATH_BUF + DU_MAX_SEGMENT + 2];
            snprintf(cp, sizeof cp, "%s/%s", r->path, v[i].name);
            pf_response(&b, &q, cp, &c, r->w);
        }
        de_entries_free(v, nv);
    }
    de_entries_free(plain_kids, nplain_kids);
    db_puts(&b, "</D:multistatus>");
    rc = xml_reply(r, 207, &b);
    db_free(&b);
out:
    dx_propfind_free(&q);
    return rc;
}

/* ---------------- GET / HEAD (serveOpened) ---------------- */

/* parseByteRange: 0 (no or unknown unit), 206, 416 */
static int byte_range(const char *hdr, uint64_t size) {
    while (*hdr == ' ' || *hdr == '\t') hdr++;
    if (strncasecmp(hdr, "bytes=", 6)) return 0;
    const char *s = hdr + 6;
    if (size == 0 || strchr(s, ',')) return 416;
    const char *dash = strchr(s, '-');
    if (!dash) return 416;
    char left[64], right[64];
    size_t ln = (size_t)(dash - s), rn = strlen(dash + 1);
    while (rn && (dash[rn] == ' ' || dash[rn] == '\t')) rn--;
    if (ln >= sizeof left || rn >= sizeof right) return 416; /* saturates in Go: still a valid number */
    memcpy(left, s, ln);
    left[ln] = 0;
    memcpy(right, dash + 1, rn);
    right[rn] = 0;
    if (strspn(left, "0123456789") != ln || strspn(right, "0123456789") != rn) return 416;
    if (!ln) return rn && strtoull(right, NULL, 10) ? 206 : 416;
    unsigned long long first = strtoull(left, NULL, 10);
    if (first >= size) return 416;
    if (rn && strtoull(right, NULL, 10) < first) return 416;
    return 206;
}

/* Exact mirror of OkCore ok_json.c parse_range() so sparse range staging is guaranteed to match
 * the exact [first, first + len) slice that ok_res_file(res, req, fd, mime) will transmit as 206.
 * Returns 1 iff OkCore will serve a 206 Partial Content of [*first, *first + *len). */
static size_t ok_range_num(const char *s, unsigned long long *out) {
    unsigned long long n = 0;
    size_t i;
    for (i = 0; s[i] >= '0' && s[i] <= '9'; i++)
        n = n > (~0ULL - 9) / 10 ? ~0ULL : n * 10 + (unsigned)(s[i] - '0');
    *out = n;
    return i;
}

static int okcore_exact_range(const ok_request *req, uint64_t size, uint64_t *first_out, uint64_t *len_out) {
    char range[128], ifr[8];
    if (size == 0 || size > (uint64_t)LLONG_MAX) return 0;
    if (ok_req_header(req, "Range", range, sizeof range) != OK_PARAM_OK) return 0;
    if (ok_req_header(req, "If-Range", ifr, sizeof ifr) != OK_PARAM_MISSING) return 0;
    static const char unit[] = "bytes=";
    const char *v = range;
    for (size_t i = 0; i < sizeof unit - 1; i++)
        if ((v[i] | (v[i] >= 'A' && v[i] <= 'Z' ? 32 : 0)) != unit[i]) return 0;
    v += sizeof unit - 1;
    unsigned long long a = 0, b = 0;
    size_t na = ok_range_num(v, &a);
    if (v[na] != '-') return 0;
    size_t nb = ok_range_num(v + na + 1, &b);
    if (v[na + 1 + nb] != '\0' || (!na && !nb)) return 0;
    if (!na) {
        if (b == 0) return 0;
        if (b > size) b = size;
        *first_out = size - b;
        *len_out = b;
        return 1;
    }
    if (nb && b < a) return 0;
    if (a >= size) return 0;
    if (!nb || b >= size) b = size - 1;
    *first_out = a;
    *len_out = b - a + 1;
    return 1;
}

static int stage_verified_buf_fd(app *a, const void *buf, uint64_t rlen, uint64_t rstart,
                                 uint64_t sparse_full, int *fd_out, long long *reserved_out,
                                 char err_code[48]) {
    *fd_out = -1;
    *reserved_out = -1;
    char sdir[PATH_MAX], bcode[48] = "";
    if (rlen > (uint64_t)LLONG_MAX || du_stage_dir(a, sdir, sizeof sdir)) {
        snprintf(err_code, 48, "io_error");
        return -1;
    }
    long long resv = (long long)rlen;
    if (app_transfer_acquire(a, sdir, resv, 0, NULL, bcode, sizeof bcode, NULL, 0)) {
        snprintf(err_code, 48, "%s", bcode[0] ? bcode : "no_space");
        return -1;
    }
    int fd = du_open_anon_tmp(a);
    if (fd < 0) {
        int er = errno;
        app_transfer_release(a, resv, 0);
        snprintf(err_code, 48, "%s", er == ENOSPC || er == EDQUOT ? "no_space" : "io_error");
        return -1;
    }
    uint64_t write_off = sparse_full ? rstart : 0;
    if (sparse_full && ftruncate(fd, (off_t)sparse_full) != 0) {
        int er = errno;
        close(fd);
        app_transfer_release(a, resv, 0);
        snprintf(err_code, 48, "%s", er == ENOSPC || er == EDQUOT ? "no_space" : "io_error");
        return -1;
    }
    const unsigned char *p = buf;
    uint64_t done = 0;
    while (done < rlen) {
        ssize_t w = pwrite(fd, p + done, (size_t)(rlen - done), (off_t)(write_off + done));
        if (w < 0 && errno == EINTR) continue;
        if (w <= 0) {
            int er = errno;
            close(fd);
            app_transfer_release(a, resv, 0);
            snprintf(err_code, 48, "%s", er == ENOSPC || er == EDQUOT ? "no_space" : "io_error");
            return -1;
        }
        done += (uint64_t)w;
    }
    *fd_out = fd;
    *reserved_out = resv;
    return 0;
}

static int do_get(dv *r, int head, int *lock_held) {
    if (!strcmp(r->path, "/")) {
        unlock_if(r->a, lock_held);
        return status(r, 403);
    }
    char top[DU_MAX_SEGMENT + 1];
    const char *rel;
    du_dav_split(r->path, top, sizeof top, &rel);

    de_open_res of;
    de_err e;
    int opened_ok = 0;
    if (!r->pool) {
        if (de_open_dav_file(r->a, top, rel, !head, &of, &e) == 0) {
            if (r->known_plain && strcmp(of.dir_id, r->known_dir) != 0) {
                de_open_res_close(&of);
                unlock_if(r->a, lock_held);
                return status(r, 403);
            }
            opened_ok = 1;
        } else if (strcmp(e.code, "not_found") != 0) {
            unlock_if(r->a, lock_held);
            return status(r, de_http_read(e.code));
        }
    }
    if (!opened_ok) {
        char pool_id[33];
        if (r->pool) {
            memcpy(pool_id, r->pool_id, 33);
        } else {
            if (r->known_plain) {
                unlock_if(r->a, lock_held);
                return status(r, 403);
            }
            int f = pool_share_find(top, pool_id);
            if (f < 0) { unlock_if(r->a, lock_held); return status(r, 500); }
            if (!f) { unlock_if(r->a, lock_held); return status(r, 404); }
            unlock_if(r->a, lock_held);
            pool_share_before_request(pool_id);
        }
        if (!*lock_held) {
            if (pthread_mutex_lock(&r->a->data_mu)) return -1;
            *lock_held = 1;
        }
        pool_share_item pi;
        int st = pool_share_locate(pool_id, rel, &pi);
        if (st) { unlock_if(r->a, lock_held); return status(r, st); }
        if (!pi.folder && !pi.available) { unlock_if(r->a, lock_held); return status(r, 503); }
        if (de_open_file(r->a, pi.member, rel, !head, &of, &e)) {
            unlock_if(r->a, lock_held);
            return status(r, de_http_read(e.code));
        }
    }
    /* Metadata snapshot and replica fds are open; release a->data_mu before verification/streaming. */
    unlock_if(r->a, lock_held);

    if (!of.exists) {
        de_open_res_close(&of);
        return status(r, 404);
    }
    if (r->trailing && !of.folder) {
        de_open_res_close(&of);
        return status(r, 404);
    }
    if (of.folder) {
        de_open_res_close(&of);
        return status(r, 403);
    }

    dv_item it;
    memset(&it, 0, sizeof it);
    memcpy(it.dir, of.dir_id, 33);
    const char *slash = strrchr(r->path, '/');
    snprintf(it.name, sizeof it.name, "%.*s", (int)(sizeof it.name - 1), slash ? slash + 1 : r->path);
    it.rel = rel;
    it.size = of.size;
    memcpy(it.sha, of.sha, 65);
    it.has_mtime = *rel ? of.has_mtime : 0;
    it.mtime = it.has_mtime ? of.mtime : -1;
    it.gen = of.gen;

    char tag[80], date[40] = "";
    etag_of(&it, tag);
    if (it.has_mtime) du_http_date(it.mtime, date);
    int st = eval_conditions(r, &it, 1);
    if (st == 304) {
        de_open_res_close(&of);
        if (ok_res_not_modified(r->res, it.sha)) return -1;
        return *date && ok_res_header(r->res, "Last-Modified", date) ? -1 : 0;
    }
    if (st) {
        de_open_res_close(&of);
        return status(r, st);
    }
    const ok_request *range_req = head ? NULL : r->req;
    char rng[256], ir[128];
    int hr = du_header(r->req, "Range", rng, sizeof rng);
    if (!head && hr == 1) {
        int hi = du_header(r->req, "If-Range", ir, sizeof ir);
        if (hi == 0 || (hi == 1 && *tag && !strcmp(ir, tag))) {
            if (byte_range(rng, it.size) == 416) {
                de_open_res_close(&of);
                return status(r, 416);
            }
        } else {
            range_req = NULL; /* a stale If-Range: the whole file */
        }
    }

    int fd = -1;
    long long reserved = -1;
    if (head) {
        de_open_res_close(&of);
        fd = du_open_memfd(r->a);
        if (fd >= 0 && ftruncate(fd, (off_t)it.size) != 0) {
            close(fd);
            fd = -1;
        }
        if (fd < 0) return status(r, 507);
    } else {
        const uint64_t max_file = (uint64_t)app_share_max_bytes(r->a);
        uint64_t rstart = 0, rlen = it.size;
        uint64_t sparse_full = 0;
        if (range_req && okcore_exact_range(range_req, it.size, &rstart, &rlen)) {
            sparse_full = it.size;
        }
        if (rlen > max_file) {
            de_open_res_close(&of);
            return status(r, 413);
        }
        if (of.nfds == 0) {
            int sc = of.saw_corrupt;
            de_open_res_close(&of);
            return status(r, de_http_read(sc ? "corrupt" : "replica_unavailable"));
        }
        if (!sparse_full && rlen >= DAV_STREAM_MIN_SIZE) {
            dav_stream_hdr hdrs[3];
            size_t nhdrs = 0;
            hdrs[nhdrs].name = "Accept-Ranges";
            hdrs[nhdrs].value = "bytes";
            nhdrs++;
            if (*tag) {
                hdrs[nhdrs].name = "ETag";
                hdrs[nhdrs].value = tag;
                nhdrs++;
            }
            if (*date) {
                hdrs[nhdrs].name = "Last-Modified";
                hdrs[nhdrs].value = date;
                nhdrs++;
            }
            unsigned stall_ms = r->a->cli_timeout_ms + 10000u;
            if (stall_ms < 10000u) stall_ms = 10000u;
            if (stall_ms > 70000u) stall_ms = 70000u;
            int ssrc = dav_stream_serve_full(r->res, r->a->state, of.catalog_id, of.sha, of.size,
                                             du_content_type(it.name), hdrs, nhdrs, stall_ms,
                                             of.fds, of.nfds);
            if (ssrc == 0) {
                of.nfds = 0;
                return 0;
            }
            if (ssrc == -1) {
                of.nfds = 0;
                return status(r, 503);
            }
            if (ssrc == -2) {
                of.nfds = 0;
                return -1;
            }
        }
        if (rlen <= OK_MAX_BYTES) {
            unsigned char stack_buf[OK_MAX_BODY];
            unsigned char *heap = NULL;
            unsigned char *buf = stack_buf;
            if (rlen > sizeof stack_buf) {
                heap = malloc((size_t)rlen);
                buf = heap;
            }
            if (buf) {
                int vrc = dav_read_verified_mem(r->a->state, of.catalog_id, of.sha, of.size,
                                                rstart, rlen, of.fds, of.nfds, buf);
                of.nfds = 0;
                if (vrc != 0) {
                    free(heap);
                    return status(r, de_http_read("corrupt"));
                }
                const char *mime = du_content_type(it.name);
                if (ok_res_bytes(r->res, sparse_full ? 206 : 200, mime, buf, (size_t)rlen) == 0) {
                    free(heap);
                    if (ok_res_header(r->res, "Accept-Ranges", "bytes")) return -1;
                    if (sparse_full) {
                        char cr[96];
                        snprintf(cr, sizeof cr, "bytes %llu-%llu/%llu",
                                 (unsigned long long)rstart,
                                 (unsigned long long)(rstart + rlen - 1),
                                 (unsigned long long)it.size);
                        if (ok_res_header(r->res, "Content-Range", cr)) return -1;
                    }
                    if (*tag && ok_res_header(r->res, "ETag", tag)) return -1;
                    if (*date && ok_res_header(r->res, "Last-Modified", date)) return -1;
                    return 0;
                }
                if (errno != ENOBUFS) {
                    free(heap);
                    return -1;
                }
                int sfail = stage_verified_buf_fd(r->a, buf, rlen, rstart, sparse_full,
                                                  &fd, &reserved, e.code);
                free(heap);
                if (sfail) return status(r, de_http_read(e.code));
                goto send_fd;
            }
        }
        int use_memfd = sparse_full ? (rlen <= (256u << 10)) : (rlen <= (64u << 10));
        if (dav_stage_verified_fd(r->a, r->a->state, of.catalog_id, of.sha, of.size, rstart, rlen,
                                  sparse_full, use_memfd, of.fds, of.nfds, &fd, &reserved,
                                  e.code, e.msg)) {
            of.nfds = 0;
            return status(r, de_http_read(e.code));
        }
        of.nfds = 0;
    }
send_fd:
    {
        int rc = ok_res_file(r->res, range_req, fd, du_content_type(it.name));
        de_get_close(r->a, fd, reserved);
        if (rc) return -1;
    }
    if (*tag && ok_res_header(r->res, "ETag", tag)) return -1;
    if (*date && ok_res_header(r->res, "Last-Modified", date)) return -1;
    return 0;
}

/* ---------------- PUT / MKCOL / DELETE ---------------- */

/* X-OC-Mtime: 0 none, 1 set (*ns), -1 invalid (400) */
static int oc_mtime(dv *r, int64_t *ns) {
    char v[128];
    int h = du_header(r->req, "X-OC-Mtime", v, sizeof v);
    if (h == 0) return 0;
    if (h < 0 || !*v || du_parse_mtime(v, 1, ns)) return -1;
    return 1;
}

/* the parent collection of path: 0 with it, else 409 or a status */
static int parent_collection(dv *r, const char *path, dv_item *pit) {
    char parent[PATH_BUF];
    if (du_dav_parent(path, parent, sizeof parent)) return 409;
    int st = dv_lookup(r->a, parent, pit);
    if (st) return st == 404 ? 409 : st;
    return pit->collection ? 0 : 409;
}

/* inside a shared directory (below) */
static int pool_put(dv *r);
static int pool_mkcol(dv *r);
static int pool_delete(dv *r);

static int do_put(dv *r) {
    if (r->pool) return pool_put(r);
    int64_t mtime = -1;
    int hm = oc_mtime(r, &mtime);
    if (hm < 0) return status(r, 400);
    char top[DU_MAX_SEGMENT + 1];
    const char *rel;
    du_dav_split(r->path, top, sizeof top, &rel);
    if (!*rel) return status(r, 403);
    dv_item before, pit;
    int st = dv_lookup(r->a, r->path, &before), existed = !st;
    if (st && st != 404) return status(r, st);
    if (existed && before.collection) return status(r, 405);
    const char *dir_id = before.dir;
    if (!existed) {
        if ((st = parent_collection(r, r->path, &pit))) return status(r, st);
        dir_id = pit.dir;
    }
    uint64_t n = ok_req_body_size(r->req);
    de_err e;
    de_put_result pr;
    if (de_put_mtime(r->a, dir_id, rel, ok_req_body_fd(r->req), n, !existed, mtime, &pr, &e))
        return status(r, de_http_status(e.code));
    if (!du_is_hex(pr.sha, 64) || pr.size != n) return status(r, 500);
    return status(r, existed ? 204 : 201);
}

static int do_mkcol(dv *r) {
    if (r->pool) return pool_mkcol(r);
    int64_t mtime = -1;
    if (oc_mtime(r, &mtime) < 0) return status(r, 400);
    char top[DU_MAX_SEGMENT + 1];
    const char *rel;
    du_dav_split(r->path, top, sizeof top, &rel);
    if (!*rel) return status(r, 403);
    dv_item it, pit;
    int st = dv_lookup(r->a, r->path, &it);
    if (!st) return status(r, 405);
    if (st != 404) return status(r, st);
    if ((st = parent_collection(r, r->path, &pit))) return status(r, st);
    de_err e;
    if (de_folder_create(r->a, pit.dir, rel, mtime, &e)) {
        st = de_http_status(e.code);
        if (st == 409 && !dv_lookup(r->a, r->path, &it)) return status(r, 405);
        return status(r, st);
    }
    return status(r, 201);
}

static int do_delete(dv *r) {
    if (r->pool) return pool_delete(r);
    dv_item it;
    int st = dv_lookup(r->a, r->path, &it);
    if (st) return status(r, st);
    if (!*it.rel) return status(r, 403);
    char d[32];
    int hd = du_header(r->req, "Depth", d, sizeof d);
    if (hd < 0) return status(r, 400);
    if (hd && *d && strcasecmp(d, "infinity") && (it.collection || strcmp(d, "0"))) return status(r, 400);
    de_err e;
    if (de_delete(r->a, it.dir, it.rel, it.collection, NULL, &e)) return status(r, de_http_status(e.code));
    dm_after_mutation("DELETE", r->path, "", 0);
    return status(r, 204);
}

/* ---------------- shared directories (pool_write.go) ----------------
 * A change inside a shared directory: the pool module decides which member takes it from a fresh
 * probe (pool_share_write.c, under the a->data_mu this request holds from its checks to the
 * commit), then the same engine call a plain directory uses runs with that member's id; what spans
 * members goes through the pool journal. COPY of a collection is refused (405, Go's Allow). */

#define ALLOW_POOL_FOLDER "OPTIONS, PROPFIND, HEAD, GET, PUT, DELETE, MKCOL, MOVE, PROPPATCH, LOCK, UNLOCK"
#define POOL_FOLDER_REFUSED 1405

/* writeMutationStatus: a 503 inside a shared directory carries Retry-After (the daemon's offline
 * store answer); the refused collection COPY is 405 with the methods that do work there. */
static int pool_status(dv *r, int st) {
    if (st == POOL_FOLDER_REFUSED)
        return ok_res_empty(r->res, 405) || ok_res_header(r->res, "Allow", ALLOW_POOL_FOLDER) ? -1 : 0;
    if (status(r, st)) return -1;
    return st == 503 && ok_res_header(r->res, "Retry-After", "30") ? -1 : 0;
}

static int pool_begin(dv *r, pool_sw **w) {
    pool_sw_err er;
    return pool_sw_begin(r->pool_id, r->top, w, &er);
}

/* poolPutStatus: a collection at the path is 405, as in a plain directory */
static int pool_put_status(const pool_sw_err *er) {
    return er->kind == PSW_CONFLICT && !strcmp(er->clash, "folder_at_path") ? 405 : er->status;
}

static int pool_rel(dv *r, const char *path, const char **rel) {
    char top[DU_MAX_SEGMENT + 1];
    du_dav_split(path, top, sizeof top, rel);
    return strcmp(top, r->top) ? 409 : 0;
}

/* poolPutLocked */
static int pool_put(dv *r) {
    const char *rel;
    pool_rel(r, r->path, &rel);
    int64_t mtime = -1;
    if (oc_mtime(r, &mtime) < 0) return pool_status(r, 400);
    char group[DU_MAX_PATH + 2] = "";
    int hg = du_header(r->req, "X-OkDisk-Group", group, sizeof group);
    if (hg < 0 || (hg && !du_valid_rel(group))) return pool_status(r, 400); /* poolPutGroup */
    uint64_t n = ok_req_body_size(r->req);
    pool_sw *w;
    pool_sw_err er;
    pool_sw_place_t pl;
    int st = pool_begin(r, &w);
    if (st) return pool_status(r, st);
    if ((st = pool_sw_place(w, rel, (long long)n, group, &pl, &er))) {
        st = pool_put_status(&er);
    } else if (pl.existing || !(st = pool_sw_parent(w, rel, pl.member, pl.parent_on_member, &er))) {
        de_err e;
        de_put_result pr;
        if (de_put_mtime(r->a, pl.member, rel, ok_req_body_fd(r->req), n, !pl.existing, mtime, &pr, &e))
            st = de_http_status(e.code);
        else st = !du_is_hex(pr.sha, 64) || pr.size != n ? 500 : pl.existing ? 204 : 201;
    }
    pool_sw_end(w);
    return pool_status(r, st);
}

/* poolMkcolLocked: an explicit folder on one member; anything at the path on any member is 405 */
static int pool_mkcol(dv *r) {
    const char *rel;
    pool_rel(r, r->path, &rel);
    int64_t mtime = -1;
    if (oc_mtime(r, &mtime) < 0) return pool_status(r, 400);
    pool_sw *w;
    pool_sw_err er;
    char member[33];
    int st = pool_begin(r, &w);
    if (st) return pool_status(r, st);
    if ((st = pool_sw_new_folder(w, rel, member, &er))) {
        if (er.kind == PSW_EXISTS) st = 405;
    } else if (!(st = pool_sw_parent(w, rel, NULL, 0, &er))) {
        de_err e;
        st = de_folder_create(r->a, member, rel, mtime, &e) ? de_http_status(e.code) : 201;
    }
    pool_sw_end(w);
    return pool_status(r, st);
}

/* poolDeleteLocked: a file into the bin of its holder; a collection on every member through the
 * journal (gone for every client at once; a member away takes its part when it returns) */
static int pool_delete(dv *r) {
    const char *rel;
    pool_rel(r, r->path, &rel);
    pool_sw *w;
    pool_sw_err er;
    char member[33];
    int st = pool_begin(r, &w);
    if (st) return pool_status(r, st);
    st = pool_sw_file(w, rel, member, &er);
    int folder = st && er.kind == PSW_IS_FOLDER;
    if (folder) st = 0;
    char d[32];
    int hd = du_header(r->req, "Depth", d, sizeof d);
    if (!st && (hd < 0 || (hd && *d && strcasecmp(d, "infinity") && (folder || strcmp(d, "0"))))) st = 400;
    if (!st) {
        de_err e;
        if (folder) st = pool_sw_delete_folder(w, rel, &er);
        else if (de_delete(r->a, member, rel, 0, NULL, &e)) st = de_http_status(e.code);
        if (!st) {
            dm_after_mutation("DELETE", r->path, "", 0);
            st = 204;
        }
    }
    pool_sw_end(w);
    return pool_status(r, st);
}

/* journalStatus: no parent collection at the destination is 409; something there the client
 * forbade to overwrite is 412 */
static int journal_status(const pool_sw_err *er, int ow_false) {
    if (er->kind == PSW_NOT_FOUND && !strcmp(er->clash, "parent_missing")) return 409;
    if (ow_false && er->kind == PSW_CONFLICT && (!strcmp(er->clash, "file_at_path") || !strcmp(er->clash, "folder_at_path")))
        return 412;
    return er->status;
}

/* poolMoveLocked: a file is renamed inside its holder (one `move`, no copy; a file at the
 * destination on the same member is replaced by it); a destination on another member, or a
 * collection there, goes into the bin first through the journal; a collection is renamed on every
 * member holding part of it through the journal (503, nothing changed, while one is away). */
static int pool_move(dv *r, pool_sw *w, const char *src, const char *dst, int depth_zero, int ow_false, int *existed) {
    pool_sw_err er;
    pool_sw_move plan;
    int replace_folder = 0, st = pool_sw_plan_move(w, src, dst, !ow_false, &plan, &er);
    if (st) {
        if (er.kind == PSW_NOT_FOUND) return st;
        if (er.kind == PSW_EXISTS) return 412;
        if (er.kind != PSW_IS_FOLDER) return st;
        replace_folder = 1; /* Overwrite: T onto a collection: it goes into the bin first */
    }
    if (plan.folder) {
        if (depth_zero) return 400;
        return pool_sw_move_folder(w, src, dst, !ow_false, existed, &er) ? journal_status(&er, ow_false) : 0;
    }
    if (replace_folder || plan.replace) {
        /* the parent collection must exist before anything is binned */
        if ((st = pool_sw_parent(w, dst, NULL, 0, &er))) return st;
        return pool_sw_move_file_over(w, src, dst, replace_folder, existed, &er) ? journal_status(&er, ow_false) : 0;
    }
    if ((st = pool_sw_parent(w, dst, plan.member, 0, &er))) return st;
    de_err e;
    const char *argv[] = {"move", plan.member, src, dst};
    if (de_cmd(r->a, &e, 4, argv)) return de_http_status(e.code);
    *existed = plan.dest_exists;
    return 0;
}

/* poolCopyLocked: read the source from its holder (verified), then upload it to the destination
 * through placement, exactly as a PUT of those bytes */
static int pool_copy(dv *r, pool_sw *w, const char *src, const char *dst, int ow_false, int *existed) {
    pool_sw_err er;
    pool_sw_loc loc;
    pool_sw_place_t pl;
    int st = pool_sw_locate(w, src, &loc, &er);
    if (st) return st;
    if (loc.kind == PSW_KIND_NONE) return 404;
    if (loc.kind == PSW_KIND_FOLDER) return POOL_FOLDER_REFUSED; /* not available in a shared directory */
    if (!loc.available) return 503;
    const uint64_t max_file = (uint64_t)app_share_max_bytes(r->a);
    if (loc.size < 0 || (uint64_t)loc.size > max_file) return 413;
    if ((st = pool_sw_place(w, dst, loc.size, "", &pl, &er))) {
        /* destClashStatus */
        if (er.kind == PSW_EXISTS) return 412;
        if (er.kind == PSW_IS_FOLDER || (er.kind == PSW_CONFLICT && !strcmp(er.clash, "folder_at_path")))
            return ow_false ? 412 : POOL_FOLDER_REFUSED;
        return st;
    }
    *existed = pl.existing;
    if (pl.existing && ow_false) return 412;
    /* the parent must exist before anything is read; it is created on the member only once the
     * bytes are staged */
    if (!pl.existing && (st = pool_sw_parent(w, dst, NULL, pl.parent_on_member, &er))) return st;
    int fd;
    long long reserved = -1;
    uint64_t got;
    char sha[65];
    de_err e;
    if (de_get(r->a, loc.member, src, (uint64_t)loc.size, max_file, &fd, &got, sha, &reserved, &e))
        return de_http_read(e.code);
    if (got != (uint64_t)loc.size || strcmp(sha, loc.sha)) {
        de_get_close(r->a, fd, reserved);
        return 409; /* the source changed */
    }
    if (!pl.existing && (st = pool_sw_parent(w, dst, pl.member, pl.parent_on_member, &er))) {
        de_get_close(r->a, fd, reserved);
        return st;
    }
    de_put_result pr;
    int rc = de_put_mtime(r->a, pl.member, dst, fd, got, !pl.existing, -1, &pr, &e);
    de_get_close(r->a, fd, reserved);
    if (rc) return de_http_status(e.code);
    return strcmp(pr.sha, loc.sha) || pr.size != got ? 500 : 0;
}

/* poolCopyMoveLocked (headers and path nesting checked by the caller) */
static int pool_copy_move(dv *r, int move, int depth_zero, int ow_false) {
    const char *src, *dst;
    pool_rel(r, r->path, &src);
    if (pool_rel(r, r->dst, &dst)) return pool_status(r, 409);
    pool_sw *w;
    int existed = 0, st = pool_begin(r, &w);
    if (st) return pool_status(r, st);
    st = move ? pool_move(r, w, src, dst, depth_zero, ow_false, &existed) : pool_copy(r, w, src, dst, ow_false, &existed);
    pool_sw_end(w);
    if (st) return pool_status(r, st);
    dm_after_mutation(move ? "MOVE" : "COPY", r->path, r->dst, !move && depth_zero);
    return pool_status(r, existed ? 204 : 201);
}

/* setItemMtimeLocked for an item of a shared directory: the holder of a file, or the member whose
 * explicit row a listing shows for a folder. 0 or a status. */
static int pool_set_mtime(dv *r, const dv_item *it, int64_t mtime) {
    pool_sw *w;
    pool_sw_err er;
    char member[33];
    int st = pool_begin(r, &w);
    if (st) return st;
    st = it->collection ? pool_sw_folder(w, it->rel, member, &er) : pool_sw_file(w, it->rel, member, &er);
    if (!st) {
        de_err e;
        if (de_setattrs(r->a, member, it->rel, it->collection, mtime, 0, &e)) st = de_http_status(e.code);
    }
    pool_sw_end(w);
    return st;
}

/* poolTouchEmptyLocked: the empty file a LOCK of an unmapped name asks for. 0 or a status. */
static int pool_touch_empty(dv *r) {
    const char *rel;
    pool_rel(r, r->path, &rel);
    pool_sw *w;
    pool_sw_err er;
    pool_sw_place_t pl;
    int st = pool_begin(r, &w);
    if (st) return st;
    if ((st = pool_sw_place(w, rel, 0, "", &pl, &er))) {
        st = pool_put_status(&er);
    } else if (!pl.existing && !(st = pool_sw_parent(w, rel, pl.member, pl.parent_on_member, &er))) {
        de_err e;
        if (de_put_mtime(r->a, pl.member, rel, -1, 0, 1, -1, NULL, &e)) st = de_http_status(e.code);
    }
    pool_sw_end(w);
    return st;
}

/* ---------------- COPY / MOVE inside one directory (mutateCopyMoveLocked) ---------------- */

static int copy_file(dv *r, const char *dir, const char *src_rel, uint64_t size, const char *sha, const char *dst_rel,
                     int dst_existed) {
    const uint64_t max_file = (uint64_t)app_share_max_bytes(r->a);
    if (size > max_file) return 413;
    int fd;
    long long reserved = -1;
    uint64_t got;
    char s[65];
    de_err e;
    if (de_get(r->a, dir, src_rel, size, max_file, &fd, &got, s, &reserved, &e)) return de_http_read(e.code);
    if (got != size || strcmp(s, sha)) {
        de_get_close(r->a, fd, reserved);
        return 409; /* "file changed" */
    }
    de_put_result pr;
    int rc = de_put_mtime(r->a, dir, dst_rel, fd, got, !dst_existed, -1, &pr, &e);
    de_get_close(r->a, fd, reserved);
    if (rc) return de_http_status(e.code);
    if (strcmp(pr.sha, sha) || pr.size != size) return 500;
    return 0;
}

/* publishLocked */
static int publish(dv *r, const char *dir, const char *from, const char *to, const dv_item *before, int needs_bin) {
    char trash[65] = "";
    de_err e;
    if (needs_bin && before && de_delete(r->a, before->dir, to, before->collection, trash, &e))
        return de_http_status(e.code);
    const char *argv[] = {"move", dir, from, to};
    if (de_cmd(r->a, &e, 4, argv)) {
        int st = de_http_status(e.code);
        de_err e2;
        if (*trash) (void)de_trash_restore(r->a, trash, to, &e2);
        return st;
    }
    return 0;
}

typedef struct {
    char *rel; /* relative to the directory */
    int folder, depth;
    uint64_t size;
    char sha[65];
} tnode;

static void tnodes_free(tnode *v, size_t n) {
    for (size_t i = 0; i < n; i++) free(v[i].rel);
    free(v);
}

/* collectTreeLocked */
static int collect_tree(dv *r, const dv_item *src, int descend, tnode **out, size_t *nout) {
    size_t cap = 64, n = 0;
    tnode *v = calloc(cap, sizeof *v);
    if (!v) return 500;
    uint64_t total = src->collection ? 0 : src->size;
    v[0].rel = strdup(src->rel);
    v[0].folder = src->collection;
    v[0].size = src->size;
    memcpy(v[0].sha, src->sha, 65);
    n = 1;
    int st = v[0].rel ? 0 : 500;
    for (size_t i = 0; !st && descend && i < n; i++) {
        if (!v[i].folder) continue;
        if (v[i].depth >= MAX_TREE_DEPTH) { st = 507; break; }
        de_entry *ents;
        size_t ne;
        de_err e;
        if (de_list(r->a, src->dir, v[i].rel, &ents, &ne, &e)) { st = de_http_read(e.code); break; }
        for (size_t k = 0; k < ne && !st; k++) {
            if (n >= MAX_COPY_NODES) { st = 507; break; }
            if (!ents[k].folder) {
                const uint64_t max_file = (uint64_t)app_share_max_bytes(r->a);
                if (ents[k].size > max_file || total > max_file - ents[k].size) { st = 413; break; }
                total += ents[k].size;
            }
            if (n == cap) {
                tnode *nv = realloc(v, 2 * cap * sizeof *v);
                if (!nv) { st = 500; break; }
                v = nv;
                cap *= 2;
            }
            tnode *t = &v[n];
            memset(t, 0, sizeof *t);
            char p[DU_MAX_PATH * 2 + 2];
            if (du_join(p, sizeof p, v[i].rel, ents[k].name) || !(t->rel = strdup(p))) { st = 500; break; }
            t->folder = ents[k].folder;
            t->depth = v[i].depth + 1;
            t->size = ents[k].size;
            memcpy(t->sha, ents[k].sha, 65);
            n++;
        }
        de_entries_free(ents, ne);
    }
    if (st) {
        tnodes_free(v, n);
        return st;
    }
    *out = v;
    *nout = n;
    return 0;
}

static int depth_overwrite(dv *r, int *depth_zero, int *overwrite_false) {
    char d[32], o[8];
    int hd = du_header(r->req, "Depth", d, sizeof d);
    if (hd < 0 || (hd && *d && strcmp(d, "0") && strcasecmp(d, "infinity"))) return 400;
    *depth_zero = hd && !strcmp(d, "0");
    int ho = du_header(r->req, "Overwrite", o, sizeof o);
    if (ho < 0 || (ho && *o && strcmp(o, "T") && strcmp(o, "F"))) return 400;
    *overwrite_false = ho && !strcmp(o, "F");
    return 0;
}

static int do_copy_move(dv *r, int move) {
    int depth_zero, ow_false;
    int st = depth_overwrite(r, &depth_zero, &ow_false);
    if (st) return status(r, st);
    if (du_path_within(r->dst, r->path) || du_path_within(r->path, r->dst)) return status(r, 403);
    if (r->pool) return pool_copy_move(r, move, depth_zero, ow_false);
    dv_item src, pit, before;
    if ((st = dv_lookup(r->a, r->path, &src))) return status(r, st);
    if (move && src.collection && depth_zero) return status(r, 400);
    if ((st = parent_collection(r, r->dst, &pit))) return status(r, st);
    if (strcmp(pit.dir, src.dir)) return status(r, 409);
    int existed = 0;
    st = dv_lookup(r->a, r->dst, &before);
    if (!st) {
        existed = 1;
        if (strcmp(before.dir, src.dir)) return status(r, 409);
        if (ow_false) return status(r, 412);
    } else if (st != 404) {
        return status(r, st);
    }
    char top[DU_MAX_SEGMENT + 1];
    const char *dst_rel;
    du_dav_split(r->dst, top, sizeof top, &dst_rel);
    int rc = 0;
    if (move) {
        rc = publish(r, src.dir, src.rel, dst_rel, existed ? &before : NULL,
                     existed && (before.collection || src.collection));
    } else if (!src.collection && (!existed || !before.collection)) {
        rc = copy_file(r, src.dir, src.rel, src.size, src.sha, dst_rel, existed);
    } else {
        /* staged collection (or collection-overwriting) copy: build the tree under a hidden
         * staging name, then move it into place */
        unsigned char rb[16];
        if (du_random(rb, sizeof rb)) return status(r, 500);
        char stage[sizeof STAGE_PREFIX + 40];
        int k = snprintf(stage, sizeof stage, "%s", STAGE_PREFIX);
        for (int i = 0; i < 16; i++) k += snprintf(stage + k, sizeof stage - (size_t)k, "%02x", rb[i]);
        tnode *nodes;
        size_t nn;
        if ((st = collect_tree(r, &src, !depth_zero, &nodes, &nn))) return status(r, st);
        int owns = 0;
        size_t base = strlen(src.rel);
        for (size_t i = 0; i < nn && !rc; i++) {
            char target[DU_MAX_PATH * 2 + 64];
            snprintf(target, sizeof target, "%s%s", stage, nodes[i].rel + base);
            de_err e;
            if (nodes[i].folder) {
                if (de_folder_create(r->a, src.dir, target, -1, &e)) rc = de_http_status(e.code);
            } else {
                rc = copy_file(r, src.dir, nodes[i].rel, nodes[i].size, nodes[i].sha, target, 0);
            }
            if (!rc && i == 0) owns = 1;
        }
        tnodes_free(nodes, nn);
        if (!rc) rc = publish(r, src.dir, stage, dst_rel, existed ? &before : NULL, existed);
        if (rc && owns) {
            de_err e;
            (void)de_delete(r->a, src.dir, stage, src.collection, NULL, &e);
        }
    }
    if (rc) return status(r, rc);
    dm_after_mutation(move ? "MOVE" : "COPY", r->path, r->dst, !move && depth_zero);
    return status(r, existed ? 204 : 201);
}

/* ---------------- LOCK / UNLOCK / PROPPATCH (meta.go) ---------------- */

/* touchEmptyLocked: create an empty file for a LOCK of an unmapped URL */
static int touch_empty(dv *r) {
    char top[DU_MAX_SEGMENT + 1];
    const char *rel;
    du_dav_split(r->path, top, sizeof top, &rel);
    if (!*rel) return 403;
    if (r->pool) return pool_touch_empty(r);
    dv_item pit, it;
    int st = parent_collection(r, r->path, &pit);
    if (st) return st;
    de_err e;
    if (de_put_mtime(r->a, pit.dir, rel, -1, 0, 1, -1, NULL, &e)) {
        st = de_http_status(e.code);
        if (st == 412 && !dv_lookup(r->a, r->path, &it)) return 0; /* created concurrently */
        return st;
    }
    return 0;
}

static int lock_reply(dv *r, int st, const dbuf *b, const char *token) {
    if (xml_reply(r, st, b)) return -1;
    if (token && *token) {
        char h[80];
        snprintf(h, sizeof h, "<%s>", token);
        if (ok_res_header(r->res, "Lock-Token", h)) return -1;
    }
    return 0;
}

static int do_lock(dv *r, const char *body, size_t n) {
    char tv[256];
    int ht = du_header(r->req, "Timeout", tv, sizeof tv);
    int seconds = dm_timeout_seconds(ht == 1, tv);
    dbuf b;
    db_init(&b);
    int rc;
    if (n == 0) { /* refresh */
        dm_tokens sub;
        int st = dm_eval_if(r->has_if, r->if_bad, r->ifv, r->host, r->path, meta_lookup, r, &sub);
        if (st) return status(r, st);
        st = dm_refresh(&sub, r->path, seconds, &b);
        dm_tokens_free(&sub);
        rc = st == 200 ? lock_reply(r, 200, &b, NULL) : status(r, st);
        db_free(&b);
        return rc;
    }
    char d[32];
    int hd = du_header(r->req, "Depth", d, sizeof d), infinite;
    if (hd < 0) return status(r, 400);
    if (!hd || !*d || !strcasecmp(d, "infinity")) infinite = 1;
    else if (!strcmp(d, "0")) infinite = 0;
    else return status(r, 400);
    dx_node *root;
    int st = dx_parse(body, n, 1, &root);
    if (st) return status(r, st);
    int has_write = 0, has_scope = 0, shared = 0;
    dbuf owner;
    db_init(&owner);
    db_puts(&owner, "");
    if (!dx_is(root, DX_NS_DAV, "lockinfo")) st = 400;
    for (const dx_node *c = root->child; !st && c; c = c->next) {
        if (!c->local) {
            if (!dx_blank(c->text)) st = 400;
            continue;
        }
        if (strcmp(c->ns, DX_NS_DAV)) continue;
        if (!strcmp(c->local, "locktype")) {
            for (const dx_node *s = c->child; s; s = s->next)
                if (dx_is(s, DX_NS_DAV, "write")) has_write = 1;
        } else if (!strcmp(c->local, "lockscope")) {
            for (const dx_node *s = c->child; s; s = s->next) {
                if (dx_is(s, DX_NS_DAV, "exclusive")) { has_scope = 1; shared = 0; }
                else if (dx_is(s, DX_NS_DAV, "shared")) { has_scope = 1; shared = 1; }
            }
        } else if (!strcmp(c->local, "owner")) {
            owner.len = 0;
            dx_serialize(&owner, c, 0);
        }
    }
    dx_free(root);
    if (!st && (!has_write || !has_scope)) st = 400;
    if (st || owner.oom) {
        db_free(&owner);
        return status(r, st ? st : 500);
    }
    int created = 0, collection = 0;
    dv_item it;
    st = dv_lookup(r->a, r->path, &it);
    if (st == 404) {
        if ((st = touch_empty(r))) {
            db_free(&owner);
            return status(r, st);
        }
        created = 1;
    } else if (st) {
        db_free(&owner);
        return status(r, st);
    } else {
        collection = it.collection;
    }
    char token[64] = "";
    st = dm_create(r->path, owner.p, shared, infinite, collection, seconds, token, &b);
    db_free(&owner);
    rc = st == 200 ? lock_reply(r, created ? 201 : 200, &b, token) : status(r, st);
    db_free(&b);
    return rc;
}

static int do_unlock(dv *r) {
    char h[256];
    int hl = du_header(r->req, "Lock-Token", h, sizeof h);
    size_t n = hl == 1 ? strlen(h) : 0;
    if (n < 3 || h[0] != '<' || h[n - 1] != '>') return status(r, 400);
    h[n - 1] = 0;
    return status(r, dm_unlock(h + 1, r->path));
}

static int protected_live(const char *ns, const char *local) {
    static const char *const P[] = {"displayname", "resourcetype", "getcontentlength", "getcontenttype",
                                    "getetag", "supportedlock", "lockdiscovery", "current-user-privilege-set",
                                    "creationdate", "quota-available-bytes", "quota-used-bytes"};
    if (strcmp(ns, DX_NS_DAV)) return 0;
    for (size_t i = 0; i < sizeof P / sizeof P[0]; i++)
        if (!strcmp(P[i], local)) return 1;
    return 0;
}

static int mtime_alias(const char *ns, const char *local) {
    return (!strcmp(ns, DX_NS_DAV) && !strcmp(local, "getlastmodified")) ||
           (!strcmp(ns, DX_NS_WIN) && !strcmp(local, "Win32LastModifiedTime"));
}

typedef struct {
    int remove, status, is_mtime;
    const char *ns, *local;
    char *value_xml;
} pp_op;

static int do_proppatch(dv *r, const char *body, size_t n) {
    dv_item it;
    int st = dv_lookup(r->a, r->path, &it);
    if (st) return status(r, st);
    dx_node *root;
    if ((st = dx_parse(body, n, 1, &root))) return status(r, st);
    pp_op ops[128];
    int nops = 0, failure = 0, have_mtime = 0;
    int64_t final_mtime = 0;
    if (!dx_is(root, DX_NS_DAV, "propertyupdate")) st = 400;
    for (const dx_node *act = root->child; !st && act; act = act->next) {
        if (!act->local) {
            if (!dx_blank(act->text)) st = 400;
            continue;
        }
        if (strcmp(act->ns, DX_NS_DAV) || (strcmp(act->local, "set") && strcmp(act->local, "remove"))) { st = 400; break; }
        int remove = !strcmp(act->local, "remove");
        const dx_node *prop = NULL;
        for (const dx_node *s = act->child; !st && s; s = s->next) {
            if (!s->local) {
                if (!dx_blank(s->text)) st = 400;
                continue;
            }
            if (!dx_is(s, DX_NS_DAV, "prop") || prop) st = 400;
            prop = s;
        }
        if (!st && !prop) st = 400;
        for (const dx_node *p = prop ? prop->child : NULL; !st && p; p = p->next) {
            if (!p->local) {
                if (!dx_blank(p->text)) st = 400;
                continue;
            }
            if (nops >= 128) { st = 413; break; }
            pp_op *op = &ops[nops++];
            memset(op, 0, sizeof *op);
            op->remove = remove;
            op->ns = p->ns;
            op->local = p->local;
            op->status = 200;
            if (protected_live(p->ns, p->local)) {
                op->status = 403;
                failure = 1;
            } else if (mtime_alias(p->ns, p->local)) {
                op->is_mtime = 1;
                if (remove || !*it.rel) {
                    op->status = 403;
                    failure = 1;
                } else {
                    char *txt = dx_text_only(p);
                    int64_t ns;
                    if (!txt || du_parse_mtime(txt, 0, &ns)) {
                        op->status = 400;
                        failure = 1;
                    } else {
                        final_mtime = ns;
                        have_mtime = 1;
                    }
                    free(txt);
                }
            } else if (!remove) {
                dbuf v;
                db_init(&v);
                dx_serialize(&v, p, 1);
                if (v.oom) { db_free(&v); st = 500; break; }
                op->value_xml = v.p;
            }
        }
    }
    if (!st && !nops) st = 400;
    int rc;
    if (st) {
        rc = status(r, st);
        goto out;
    }
    if (!failure && have_mtime) {
        de_err e;
        int es = 0;
        if (it.pool) es = pool_set_mtime(r, &it, final_mtime);
        else if (de_setattrs(r->a, it.dir, it.rel, it.collection, final_mtime, 0, &e)) es = de_http_status(e.code);
        if (es) {
            for (int i = 0; i < nops; i++)
                if (ops[i].is_mtime) ops[i].status = es;
            failure = 1;
        }
    }
    if (!failure) {
        dm_prop_op apply[128];
        int na = 0;
        for (int i = 0; i < nops; i++) {
            if (ops[i].is_mtime) continue;
            apply[na].remove = ops[i].remove;
            apply[na].ns = ops[i].ns;
            apply[na].local = ops[i].local;
            apply[na].value_xml = ops[i].value_xml ? ops[i].value_xml : "";
            na++;
        }
        dm_props_apply(r->path, apply, na);
    }
    /* one final status per property key, in order of appearance */
    struct { const char *ns, *local; int st; } res[128];
    int nres = 0;
    for (int i = 0; i < nops; i++) {
        int s = ops[i].status;
        if (failure && s == 200) s = 424;
        int k;
        for (k = 0; k < nres; k++)
            if (!strcmp(res[k].ns, ops[i].ns) && !strcmp(res[k].local, ops[i].local)) break;
        if (k < nres) {
            if (s != 200 && (res[k].st == 200 || res[k].st == 424)) res[k].st = s;
        } else {
            res[nres].ns = ops[i].ns;
            res[nres].local = ops[i].local;
            res[nres].st = s;
            nres++;
        }
    }
    dbuf b;
    db_init(&b);
    db_puts(&b, "<?xml version=\"1.0\" encoding=\"utf-8\"?><D:multistatus xmlns:D=\"DAV:\"><D:response><D:href>");
    db_dav_href(&b, r->path, it.collection);
    db_puts(&b, "</D:href>");
    int emitted[128] = {0};
    for (int i = 0; i < nres; i++) {
        int seen = 0;
        for (int k = 0; k < i; k++)
            if (res[k].st == res[i].st) seen = 1;
        if (seen || emitted[i]) continue;
        db_puts(&b, "<D:propstat><D:prop>");
        for (int k = i; k < nres; k++)
            if (res[k].st == res[i].st) {
                dx_prop_name_empty(&b, res[k].ns, res[k].local);
                emitted[k] = 1;
            }
        db_printf(&b, "</D:prop><D:status>HTTP/1.1 %d %s</D:status></D:propstat>", res[i].st, du_status_text(res[i].st));
    }
    db_puts(&b, "</D:response></D:multistatus>");
    rc = xml_reply(r, 207, &b);
    db_free(&b);
out:
    for (int i = 0; i < nops; i++) free(ops[i].value_xml);
    dx_free(root);
    return rc;
}

/* ---------------- MOVE / COPY across top-level directories ---------------- */

static int do_cross(dv *r, int move) {
    /* crossCopyMoveLocked: preconditions and locks of a request inside one directory */
    int st = write_checks(r, r->path, r->trailing, r->dst, r->dst_trailing);
    if (st) return status(r, st);
    int depth_zero, ow_false;
    if ((st = depth_overwrite(r, &depth_zero, &ow_false))) return status(r, st);
    char stop[DU_MAX_SEGMENT + 1], dtop[DU_MAX_SEGMENT + 1];
    const char *srel, *drel;
    du_dav_split(r->path, stop, sizeof stop, &srel);
    du_dav_split(r->dst, dtop, sizeof dtop, &drel);
    char sdir[33], ddir[33];
    de_err e;
    if (de_find_dir(r->a, stop, sdir, &e)) return status(r, !strcmp(e.code, "not_found") ? 404 : de_http_read(e.code));
    if (de_find_dir(r->a, dtop, ddir, &e)) return status(r, !strcmp(e.code, "not_found") ? 409 : de_http_read(e.code));
    if (!du_valid_rel(srel) || !du_valid_rel(drel)) return status(r, 400);
    if (move && depth_zero) {
        dv_item it;
        if ((st = dv_lookup(r->a, r->path, &it))) return status(r, st);
        if (it.collection) return status(r, 400);
    }
    dt_request tr = {.a = r->a, .src_dir = sdir, .dst_dir = ddir, .src_top = stop, .dst_top = dtop,
                     .from = srel, .to = drel, .move = move, .overwrite = !ow_false,
                     .shallow = !move && depth_zero};
    dt_result res;
    st = dt_run(&tr, &res);
    if (!st && move && res.folder && res.source_removed) dm_after_mutation("DELETE", r->path, "", 0);
    int rc;
    if (res.folder && (res.source_left || (st >= 400 && res.nlisted > 0))) {
        dbuf b;
        db_init(&b);
        int retry = dt_multistatus(&b, &tr, &res, !tr.overwrite);
        if (b.oom || b.len > XML_REPLY_CAP) rc = status(r, b.oom ? 500 : 507);
        else rc = ok_res_bytes(r->res, 207, "application/xml; charset=\"utf-8\"", b.p, b.len) ||
                  (retry && ok_res_header(r->res, "Retry-After", "30")) ? -1 : 0;
        db_free(&b);
    } else if (st == 503) {
        rc = status(r, 503) || ok_res_header(r->res, "Retry-After", "30") ? -1 : 0;
    } else {
        rc = status(r, st ? st : res.dest_existed ? 204 : 201);
    }
    dt_result_free(&res);
    return rc;
}

/* ---------------- dispatch (ServeHTTP) ---------------- */

static int is_mutation(const char *m) {
    static const char *const M[] = {"PUT", "MKCOL", "DELETE", "MOVE", "COPY", "PROPPATCH", "LOCK", "UNLOCK"};
    for (size_t i = 0; i < sizeof M / sizeof M[0]; i++)
        if (!strcmp(m, M[i])) return 1;
    return 0;
}

static int is_xml(const char *m) { return !strcmp(m, "PROPFIND") || !strcmp(m, "PROPPATCH") || !strcmp(m, "LOCK"); }

/* 1 when the top-level name is a served shared directory (no plain directory of that name); id
 * (optional) gets its pool id. */
static int top_is_pool(app *a, const char *top, char *pool_id) {
    char id[33];
    de_err e;
    if (!*top || !de_find_dir(a, top, id, &e) || strcmp(e.code, "not_found")) return 0;
    if (pool_share_find(top, id) != 1) return 0;
    if (pool_id) memcpy(pool_id, id, 33);
    return 1;
}

/* Network share: the Destination's top-level name of a COPY/MOVE ("" when absent or invalid). */
static void dest_top(dv *r, char *dtop, size_t cap) {
    char raw[DU_TARGET_LIMIT + 2], path[PATH_BUF];
    const char *rel;
    int tr;
    dtop[0] = 0;
    if (du_header(r->req, "Destination", raw, sizeof raw) != 1 || du_decode_uri(r->host, raw, path, sizeof path, &tr))
        return;
    du_dav_split(path, dtop, cap, &rel);
}

/* Network share, under a->data_mu before a commit (Go checkWriteUnderLock + verifyPathWriteLocked):
 * the request's policy is still current and still lets it access top (write = 0 for a cross-top COPY
 * source, which only reads top). 0 or a status. */
static int share_recheck(dv *r, const char *top, int write) {
    if (!r->nr) return 0;
    int st = net_req_recheck(r->nr);
    if (!st) st = net_share_authorize(r->nr, *top ? top : NULL, write, NULL);
    return st;
}

static int serve(dv *r, int guard) {
    const char *m = r->m;
    if (guard) return status(r, guard);
    int mutation = is_mutation(m);
    int read = !strcmp(m, "OPTIONS") || !strcmp(m, "PROPFIND") || !strcmp(m, "GET") || !strcmp(m, "HEAD");
    if (!read && !mutation) return status(r, 405);
    /* Go: a mutation on a read-only share without ACL is 405 before the path is decoded (with an
     * ACL the authorisation below decides) */
    if (mutation && !r->w && (!r->nr || !net_req_acl_rules(r->nr))) return status(r, 405);
    /* the raw target below the mount, with its query */
    const char *raw = ok_req_path(r->req) + strlen(du_mount()), *q = ok_req_query(r->req);
    char target[DU_TARGET_LIMIT + 8];
    if (snprintf(target, sizeof target, "%s%s%s", raw, q && *q ? "?" : "", q ? q : "") >= (int)sizeof target)
        return status(r, 414);
    int st = du_decode_target(target, r->path, sizeof r->path, &r->trailing);
    if (st) return status(r, st);
    if (du_header(r->req, "Host", r->host, sizeof r->host) != 1) r->host[0] = 0;
    int ih = du_header(r->req, "If", r->ifv, sizeof r->ifv);
    r->has_if = ih != 0;
    r->if_bad = ih < 0;
    /* framing before any body is looked at (dav.go: one "chunked" coding, PUT and XML methods only) */
    char te[64];
    int teh = du_header(r->req, "Transfer-Encoding", te, sizeof te);
    if (teh && (teh < 0 || strcasecmp(te, "chunked"))) return status(r, 501);
    if (teh && !is_xml(m) && strcmp(m, "PUT")) return status(r, 400);
    uint64_t body = ok_req_body_size(r->req);
    if (body > 0 && !is_xml(m) && strcmp(m, "PUT")) return status(r, 400);
    if (!strcmp(m, "PUT")) {
        if (du_has_header(r->req, "Content-Range")) return status(r, 400);
        if (body > (uint64_t)app_share_max_bytes(r->a)) return status(r, 413);
        if (r->trailing) return status(r, 409);
    } else if (is_xml(m) && body > DX_BODY_CAP) {
        return status(r, 413);
    }
    char top[DU_MAX_SEGMENT + 1];
    const char *rel;
    du_dav_split(r->path, top, sizeof top, &rel);
    int pool_top = 0;
    int lazy_read = !mutation && !r->has_if && (!strcmp(m, "GET") || !strcmp(m, "HEAD") || !strcmp(m, "PROPFIND"));
    if (r->nr) {
        if (lazy_read && !net_req_acl_rules(r->nr)) {
            /* No ACL rules on a read-only GET/HEAD/PROPFIND: skip the redundant resolve_top
             * SQLite open; do_get / do_propfind resolve plain vs pool in one open and replay
             * pool_share_before_request if a pool is hit. */
            r->w = net_share_writable(r->nr);
        } else {
            /* Go authorizeRequest; a COPY into another top-level directory only reads its source
             * (the destination is authorised for writing below) */
            char dtop[DU_MAX_SEGMENT + 1] = "";
            if (!strcmp(m, "COPY")) dest_top(r, dtop, sizeof dtop);
            int copy_across = *dtop && strcmp(dtop, top);
            net_auth au;
            st = net_share_authorize(r->nr, *top ? top : NULL, mutation && !copy_across, &au);
            r->w = au.access == NET_RW;
            if (st) return status(r, st);
            pool_top = au.has_top && au.top.is_pool;
            if (pool_top) memcpy(r->pool_id, au.top.id, 33);
            else if (au.has_top) {
                r->known_plain = 1;
                memcpy(r->known_dir, au.top.id, 33);
            }
        }
    } else if (!lazy_read) {
        pool_top = top_is_pool(r->a, top, r->pool_id);
    }
    /* a shared directory is written through the pool module (pool_write.go): placement, the
     * holder of a path, the journal for what spans members */
    r->pool = pool_top;
    snprintf(r->top, sizeof r->top, "%s", top);
    if ((!strcmp(m, "PUT") || !strcmp(m, "MKCOL") || !strcmp(m, "DELETE") || !strcmp(m, "MOVE") || !strcmp(m, "COPY")) &&
        !*rel)
        return status(r, 403);
    int cross = 0, cross_pool = 0;
    if (!strcmp(m, "MOVE") || !strcmp(m, "COPY")) {
        char dv_raw[DU_TARGET_LIMIT + 2];
        int hd = du_header(r->req, "Destination", dv_raw, sizeof dv_raw);
        if (hd < 0) return status(r, 400);
        st = du_decode_uri(r->host, hd ? dv_raw : "", r->dst, sizeof r->dst, &r->dst_trailing);
        if (st) return status(r, st);
        char dtop[DU_MAX_SEGMENT + 1];
        const char *drel;
        du_dav_split(r->dst, dtop, sizeof dtop, &drel);
        if (!*drel) return status(r, 403);
        cross = strcmp(dtop, top) != 0;
        /* MOVE/COPY across top-level directories with a shared directory on either side (Go
         * pool_promote.go over pool.Transfer) is not served here: 405 after the same checks
         * (preconditions, locks) as Go, nothing changes */
        cross_pool = cross && (pool_top || top_is_pool(r->a, dtop, NULL));
        /* Go handleCrossCopyMove: the destination directory must be writable for this peer */
        if (cross && r->nr && net_share_authorize(r->nr, dtop, 1, NULL)) return status(r, 403);
    }
    char *xbody = NULL;
    size_t xn = 0;
    if (is_xml(m) && (st = read_body(r->req, DX_BODY_CAP, &xbody, &xn))) return status(r, st);
    /* Go Engine.BeforeRequest: pending journal steps of the shared directory that can run now are
     * replayed before anything of it is served (takes a->data_mu itself) */
    if (r->pool) pool_share_before_request(r->pool_id);
    int rc;
    if (!mutation) {
        /* Plain-directory read-only methods without an If header run concurrently without
         * a->data_mu (each engine read takes a brief shared flock on state/okdisk.lock and closes
         * SQLite before streaming/verifying). Requests carrying an If header (check_locks) or
         * PROPFIND Expect+conditions serialize their metadata/lock check under a->data_mu so they
         * cannot race concurrent LOCK/UNLOCK/PUT/DELETE/MOVE; do_get releases a->data_mu before
         * reading or streaming file bytes. */
        char ex[64];
        int pf_precond = !strcmp(m, "PROPFIND") && du_header(r->req, "Expect", ex, sizeof ex) && has_conditions(r);
        int lock_held = 0;
        if (r->has_if || pf_precond) {
            if (pthread_mutex_lock(&r->a->data_mu)) {
                free(xbody);
                return -1;
            }
            lock_held = 1;
        }
        st = r->has_if ? check_locks(r, m, r->path, NULL) : 0;
        if (st) rc = status(r, st);
        else if (!strcmp(m, "OPTIONS")) {
            rc = ok_res_empty(r->res, 200) || ok_res_header(r->res, "DAV", r->w ? "1, 2" : "1") ||
                         ok_res_header(r->res, "Allow", r->w ? ALLOW_RW : ALLOW_RO)
                     ? -1 : 0;
        } else if (!strcmp(m, "PROPFIND")) {
            if (pf_precond && (st = write_preconditions(r, r->path, r->trailing, NULL, 0)))
                rc = status(r, st);
            else rc = do_propfind(r, xbody, xn, &lock_held);
        } else {
            rc = do_get(r, !strcmp(m, "HEAD"), &lock_held);
        }
        unlock_if(r->a, &lock_held);
        free(xbody);
        return rc;
    }
    if (pthread_mutex_lock(&r->a->data_mu)) {
        free(xbody);
        return -1;
    }
    if ((st = share_recheck(r, top, !(cross && !strcmp(m, "COPY"))))) {
        rc = status(r, st);
    } else if (cross) {
        char dtop[DU_MAX_SEGMENT + 1];
        const char *drel;
        du_dav_split(r->dst, dtop, sizeof dtop, &drel);
        if ((st = share_recheck(r, dtop, 1))) rc = status(r, st);
        else if (cross_pool) rc = status(r, (st = write_checks(r, r->path, r->trailing, r->dst, r->dst_trailing)) ? st : 405);
        else rc = do_cross(r, !strcmp(m, "MOVE"));
    } else {
        int64_t ns;
        if ((!strcmp(m, "PUT") || !strcmp(m, "MKCOL")) && oc_mtime(r, &ns) < 0) st = 400;
        else st = write_checks(r, r->path, r->trailing, r->dst[0] ? r->dst : NULL, r->dst_trailing);
        if (st) rc = status(r, st);
        else if (!strcmp(m, "PUT")) rc = do_put(r);
        else if (!strcmp(m, "PROPPATCH")) rc = do_proppatch(r, xbody, xn);
        else if (!strcmp(m, "LOCK")) rc = do_lock(r, xbody, xn);
        else if (!strcmp(m, "UNLOCK")) rc = do_unlock(r);
        else if (!strcmp(m, "MKCOL")) rc = do_mkcol(r);
        else if (!strcmp(m, "DELETE")) rc = do_delete(r);
        else rc = do_copy_move(r, !strcmp(m, "MOVE"));
    }
    pthread_mutex_unlock(&r->a->data_mu);
    free(xbody);
    return rc;
}

/* Shared browser / framing guard of the DAV and direct routes (linux/dav requestGuard). */
static int request_guard(const ok_request *req) {
    char v[128];
    if (du_has_header(req, "Origin")) return 403;
    int h = ok_req_header(req, "Sec-Fetch-Site", v, sizeof v);
    if (h != OK_PARAM_MISSING && (h != OK_PARAM_OK || (*v && strcasecmp(v, "none") && strcasecmp(v, "same-origin"))))
        return 403;
    if (du_has_header(req, "Upgrade") || du_has_header(req, "Trailer")) return 400;
    h = ok_req_header(req, "Content-Encoding", v, sizeof v);
    if (h != OK_PARAM_MISSING && (h != OK_PARAM_OK || (*v && strcasecmp(v, "identity")))) return 415;
    h = ok_req_header(req, "Expect", v, sizeof v);
    if (h != OK_PARAM_MISSING && (h != OK_PARAM_OK || (*v && strcasecmp(v, "100-continue")))) return 417;
    return 0;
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
    du_set_mount(NULL); /* "/dav" */
    const char *op = direct_op(req);
    if (op) return dav_direct(a, req, res, op, request_guard(req), du_writes_enabled(a), NULL);
    if (strncmp(path, DAV_ROOT, 4) || (path[4] && path[4] != '/')) return 1;
    dv *r = calloc(1, sizeof *r);
    if (!r) return -1;
    r->a = a;
    r->req = req;
    r->res = res;
    r->m = ok_req_method(req);
    r->w = du_writes_enabled(a);
    int rc = serve(r, request_guard(req));
    free(r);
    return rc;
}

/* The network share (net_wire.c): every path is the share's (Go dav.Server.ServeHTTP at "/"). */
int dav_handle_share(app *a, const net_req *nr, const ok_request *req, ok_response *res) {
    if (!a || !nr || !req || !res) return -1;
    du_set_mount("");
    /* Go requestGuard (draining, replaced listener, Host, Origin, Sec-Fetch-Site, Upgrade, ...) */
    int guard = net_share_guard(nr, req);
    const char *op = direct_op(req);
    int rc;
    if (op) {
        rc = dav_direct(a, req, res, op, guard, net_share_writable(nr), nr);
    } else {
        dv *r = calloc(1, sizeof *r);
        if (!r) {
            du_set_mount(NULL);
            return -1;
        }
        r->a = a;
        r->req = req;
        r->res = res;
        r->m = ok_req_method(req);
        r->nr = nr;
        r->w = net_share_writable(nr); /* Go s.isWritable() until the request is authorised */
        rc = serve(r, guard);
        free(r);
    }
    du_set_mount(NULL);
    return rc;
}
