/* pool_write.c - changes of a file or folder in place in a shared directory (pool): PATCH of a
 * file (an offset write, a guarded offset write, a resize) and POST .../attrs (SETATTR).
 *
 * A port of the PATCH path of linux/server/pool_write.go (poolUpload with uploadMember /
 * existingPlacement, poolSetAttrs) and of linux/pool/write.go (ResolveFile, CheckRoom,
 * ResolveFolder), on the request rules of linux/server/files.go (precheckUpload, upload,
 * readAttrsRequest, runSetAttrs) as native/files.c has them for a plain directory.
 *
 * Resolve, never place: a file that is changed in place stays on the one member that holds it.
 * The holder must be usable (proven, its store online and writable, not held by a journal step)
 * or the change is refused with 503 replica_unavailable (Retry-After: 30), never written
 * elsewhere; a new version of size bytes needs room on that member (reserve kept, else 507
 * no_space). A folder at the path is 409 is_directory ("PATCH path is a folder"). The decision is
 * made once before the body is staged (it refuses early, as Go's routing.before) and again under
 * a->data_mu after the write gate (engine_write_gate: journal replay, half-applied operations),
 * which is the one that counts; the core command runs under the mutex.
 *
 * The limit of an offset write and a resize (Go: the listener's max upload) is read live from
 * app_transfer_limit(a); the core's scratch directory is the module's own staging directory
 * RUN/pool, guarded by the shared transfer budget and staging disk reserve (507 staging_limit or
 * 503 busy otherwise). */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_int.h"
#ifdef NATIVE_HAVE_FILES
#include "pool_transfer.h"
#endif

#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define HDR_CAP 512
#define EMPTY_SHA "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

static void sha_hex(const unsigned char d[32], char hex[65])
{
    static const char hx[] = "0123456789abcdef";
    for (int i = 0; i < 32; i++) {
        hex[i * 2] = hx[d[i] >> 4];
        hex[i * 2 + 1] = hx[d[i] & 15];
    }
    hex[64] = '\0';
}

/* ---------------- resolution (write.go) ---------------- */

/* ResolveFile + CheckRoom: the member holding the live file at path. room < 0 skips the room
 * check. On success member and *size (the file's current size) are set. Errors: PK_NOT_FOUND,
 * PK_IS_FOLDER, PK_UNAVAILABLE, PK_NOSPACE, PK_MEMBER_FAILED (with seq and dir). */
static int resolve_file(pview *v, const char *path, int room_mode, long long room, long long *size,
                        char member[POOL_ID_LEN + 1], perr *e)
{
    plocated loc;
    pfacts f;
    if (view_locate(v, path, &loc, e) != 0) return -1;
    if (loc.kind == K_NONE) return perr_set(e, PK_NOT_FOUND, "not found: file not found");
    if (loc.kind == K_FOLDER) {
        perr_set(e, PK_IS_FOLDER, "path is a folder: the path is a folder (member %d)", loc.member->seq);
        pool_cpy(e->clash, sizeof e->clash, "folder_at_path");
        e->seq = loc.member->seq;
        pool_cpy(e->dir, sizeof e->dir, loc.member->dir);
        return -1;
    }
    pmem *m = loc.member;
    if (view_facts(v, m, path, 0, NULL, &f, e) != 0) return -1;
    long long cur = loc.file ? loc.file->size : 0;
    if (!mem_usable(m, &f)) {
        perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the file lives on a member that is not available for writing (member %d)",
                 m->seq);
        e->seq = m->seq;
        pool_cpy(e->dir, sizeof e->dir, m->dir);
        return -1;
    }
    if (room_mode) {
        /* uploadSize: a resize writes `room` bytes, an offset write max(offset + length, current) */
        long long need = room;
        if (room_mode == 2 && cur > need) need = cur;
        if (!mem_has_room(m, need, v->pool.reserve_bytes)) {
            perr_set(e, PK_NOSPACE, "no member has room: the member holding the file has no room for the new version (member %d)",
                     m->seq);
            e->seq = m->seq;
            pool_cpy(e->dir, sizeof e->dir, m->dir);
            return -1;
        }
    }
    if (size) *size = cur;
    pool_cpy(member, POOL_ID_LEN + 1, m->dir);
    return 0;
}

/* ResolveFolder: the lowest-seq member holding the folder explicitly (the row a listing shows),
 * else the lowest-seq holder; it must be usable. */
static int resolve_folder(pview *v, const char *path, char member[POOL_ID_LEN + 1], perr *e)
{
    plocated loc;
    if (view_locate(v, path, &loc, e) != 0) return -1;
    if (loc.kind != K_FOLDER || !path[0]) return perr_set(e, PK_NOT_FOUND, "not found: folder not found");
    pmem *target = loc.member;
    pfacts tf;
    int have_tf = 0;
    for (size_t i = 0; i < loc.nholders; i++) {
        pfacts f;
        if (view_facts(v, loc.holders[i], path, 0, NULL, &f, e) != 0) return -1;
        if (f.kind == K_FOLDER && f.explicit_) {
            target = loc.holders[i];
            tf = f;
            have_tf = 1;
            break;
        }
    }
    if (!have_tf && view_facts(v, target, path, 0, NULL, &tf, e) != 0) return -1;
    if (!mem_usable(target, &tf)) {
        perr_set(e, PK_UNAVAILABLE,
                 "pool member unavailable: the folder's attributes live on a member that is not available for writing (member %d)",
                 target->seq);
        e->seq = target->seq;
        pool_cpy(e->dir, sizeof e->dir, target->dir);
        return -1;
    }
    pool_cpy(member, POOL_ID_LEN + 1, target->dir);
    return 0;
}

/* ---------------- PATCH of a file ---------------- */

typedef struct patch_plan {
    const char *command; /* write-at, write-at-if-generation, resize */
    long long number;    /* offset or size */
    long long length;    /* body bytes */
    long long generation;
    long long limit;     /* live transfer limit sampled for this request */
    int has_gen;
    char digest[HDR_CAP];
} patch_plan;

static int all_digits(const char *s) { return *s && strspn(s, "0123456789") == strlen(s); }

/* boundedDecimal of files.go */
static long long bounded_decimal(const char *digits, long long limit)
{
    while (*digits == '0') digits++;
    if (!*digits) return 0;
    if (strlen(digits) > 19) return limit;
    errno = 0;
    unsigned long long v = strtoull(digits, NULL, 10);
    if (errno || v > (unsigned long long)limit) return limit;
    return (long long)v;
}

/* oneHeader: 1 present, 0 absent, -1 with the reply set (given twice / too long). */
static int one(const ok_request *req, ok_response *res, const char *name, char *out, size_t cap, int *rc)
{
    int h = pw_header(req, name, out, cap);
    if (h >= 0) {
        size_t n = strlen(out), i = 0;
        while (n && (out[n - 1] == ' ' || out[n - 1] == '\t')) out[--n] = '\0';
        while (out[i] == ' ' || out[i] == '\t') i++;
        if (i) memmove(out, out + i, n - i + 1);
        return h;
    }
    char msg[128];
    snprintf(msg, sizeof msg, "%s given more than once", name);
    *rc = pw_reply_code(res, 400, "invalid_argument", msg);
    return -1;
}

/* precheckUpload of files.go for PATCH. 0 = plan set; otherwise the reply is set and *rc is the
 * handler's return value. */
static int patch_precheck(const app *a, const ok_request *req, ok_response *res, patch_plan *pl, int *rc)
{
    char key[HDR_CAP], cond[HDR_CAP], offset[HDR_CAP], sizeh[HDR_CAP], attrs[HDR_CAP], guarded[HDR_CAP], cl[64];
    int has_key, has_digest, has_cond, has_offset, has_size, has_attrs, has_guarded, has_cl;
    memset(pl, 0, sizeof *pl);
    if ((has_cl = one(req, res, "Content-Length", cl, sizeof cl, rc)) < 0 ||
        (has_key = one(req, res, "Idempotency-Key", key, sizeof key, rc)) < 0 ||
        (has_digest = one(req, res, "X-Content-SHA256", pl->digest, sizeof pl->digest, rc)) < 0 ||
        (has_cond = one(req, res, "If-None-Match", cond, sizeof cond, rc)) < 0 ||
        (has_offset = one(req, res, "X-OKDisk-Offset", offset, sizeof offset, rc)) < 0 ||
        (has_size = one(req, res, "X-OKDisk-Size", sizeh, sizeof sizeh, rc)) < 0 ||
        (has_attrs = one(req, res, "X-OKDisk-Attrs", attrs, sizeof attrs, rc)) < 0)
        return -1;
    const long long limit = app_transfer_limit(a);
    pl->limit = limit;
    long long n = 0;
    if (has_cl) {
        if (!all_digits(cl)) {
            *rc = pw_reply_code(res, 400, "invalid_argument", "invalid Content-Length");
            return -1;
        }
        n = bounded_decimal(cl, 0x7fffffffffffffffLL);
    }
    if (has_attrs) {
        if (!pw_valid_attrs_tuple(attrs)) {
            *rc = pw_reply_code(res, 400, "invalid_argument", "invalid attributes");
            return -1;
        }
        *rc = pw_reply_code(res, 400, "invalid_argument", "attributes require a conditional create without verifier");
        return -1;
    }
    if ((has_guarded = one(req, res, "X-OKDisk-Offset-If-Generation", guarded, sizeof guarded, rc)) < 0) return -1;
    if (has_guarded) {
        char *colon = strchr(guarded, ':');
        int match = colon && colon > guarded && strspn(guarded, "0123456789") == (size_t)(colon - guarded) && all_digits(colon + 1) &&
                    strlen(colon + 1) <= 19;
        if (has_offset || has_size || !match) {
            *rc = pw_reply_code(res, 400, "invalid_argument", "expected exclusive offset:generation PATCH header");
            return -1;
        }
        *colon = '\0';
        snprintf(offset, sizeof offset, "%s", guarded);
        has_offset = 1;
        errno = 0;
        long long g = strtoll(colon + 1, NULL, 10);
        if (errno || g <= 0) {
            *rc = pw_reply_code(res, 400, "invalid_argument", "invalid PATCH generation");
            return -1;
        }
        pl->generation = g;
        pl->has_gen = 1;
    }
    if (has_cond || has_key) {
        *rc = pw_reply_code(res, 400, "invalid_argument", "PATCH does not accept If-None-Match or Idempotency-Key");
        return -1;
    }
    if (has_offset == has_size) {
        *rc = pw_reply_code(res, 400, "invalid_argument", "PATCH requires exactly one offset or size header");
        return -1;
    }
    const char *digits = has_size ? sizeh : offset;
    if (!all_digits(digits)) {
        *rc = pw_reply_code(res, 400, "invalid_argument", "offset and size must be decimal byte counts");
        return -1;
    }
    pl->number = bounded_decimal(digits, limit < LLONG_MAX ? limit + 1 : LLONG_MAX);
    char msg[128];
    if (pl->number > limit) {
        snprintf(msg, sizeof msg, "PATCH size limit is %lld bytes", limit);
        *rc = pw_reply_code(res, 413, "too_large", msg);
        return -1;
    }
    if (has_size) {
        if (has_cl && n > 0) {
            *rc = pw_reply_code(res, 400, "unexpected_body", "size PATCH requires an empty body");
            return -1;
        }
        pl->command = "resize";
        has_cl = 1;
        n = 0;
    } else {
        pl->command = pl->has_gen ? "write-at-if-generation" : "write-at";
        if (has_cl && n > limit - pl->number) {
            snprintf(msg, sizeof msg, "write end exceeds the %lld-byte limit", limit);
            *rc = pw_reply_code(res, 413, "too_large", msg);
            return -1;
        }
    }
    if (!has_cl) {
        *rc = pw_reply_code(res, 411, "length_required", "length_required");
        return -1;
    }
    if (n > limit) {
        snprintf(msg, sizeof msg, "upload limit is %lld bytes", limit);
        *rc = pw_reply_code(res, 413, "too_large", msg);
        return -1;
    }
    if (has_digest) {
        for (char *c = pl->digest; *c; c++)
            if (*c >= 'A' && *c <= 'Z') *c = (char)(*c - 'A' + 'a');
        if (strlen(pl->digest) != 64 || strspn(pl->digest, "0123456789abcdef") != 64) {
            *rc = pw_reply_code(res, 400, "invalid_argument", "X-Content-SHA256 must be 64 hex chars");
            return -1;
        }
    } else {
        pl->digest[0] = '\0';
    }
    pl->length = n;
    return 0;
}

/* The room an offset write or a resize needs on the holder (uploadSize). mode 1: exactly room,
 * mode 2: max(room, current size). */
static void plan_room(const patch_plan *pl, int *mode, long long *room)
{
    if (!strcmp(pl->command, "resize")) {
        *mode = 1;
        *room = pl->number;
    } else {
        *mode = 2;
        *room = pl->number + pl->length;
    }
}

/* uploadMember for a PATCH: resolved, never placed. */
static int patch_member(pview *v, const char *path, const patch_plan *pl, long long *cur_size,
                        char member[POOL_ID_LEN + 1], perr *e)
{
    int mode;
    long long room;
    plan_room(pl, &mode, &room);
    if (resolve_file(v, path, mode, room, cur_size, member, e) == 0) return 0;
    if (e->kind == PK_IS_FOLDER) {
        perr_set(e, PK_IS_FOLDER, "PATCH path is a folder");
        return -1;
    }
    return -1;
}

static int read_body_to(const ok_request *req, int fd, long long length, char hex[65], perr *e)
{
    int bfd = ok_req_body_fd(req);
    if ((long long)ok_req_body_size(req) != length || (length > 0 && bfd < 0)) {
        perr_set(e, PK_INVALID, "connection closed before full body");
        e->status = 400;
        snprintf(e->code, sizeof e->code, "incomplete_body");
        return -1;
    }
    pool_sha_ctx sh;
    pool_sha_init(&sh);
    char buf[65536];
    for (long long off = 0; off < length;) {
        size_t want = length - off < (long long)sizeof buf ? (size_t)(length - off) : sizeof buf;
        ssize_t r = pread(bfd, buf, want, (off_t)off);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) {
            perr_set(e, PK_INVALID, "connection closed before full body");
            e->status = 400;
            snprintf(e->code, sizeof e->code, "incomplete_body");
            return -1;
        }
        for (ssize_t w = 0; w < r;) {
            ssize_t k = write(fd, buf + w, (size_t)(r - w));
            if (k < 0 && errno == EINTR) continue;
            if (k <= 0) {
                int nospace = errno == ENOSPC || errno == EDQUOT;
                perr_set(e, nospace ? PK_NOSPACE : PK_INTERNAL, nospace ? "could not stage request body: local storage is full"
                                                                        : "could not stage request body");
                if (!nospace) snprintf(e->code, sizeof e->code, "io_error");
                return -1;
            }
            w += k;
        }
        pool_sha_update(&sh, buf, (size_t)r);
        off += r;
    }
    if (fsync(fd) != 0) {
        int nospace = errno == ENOSPC || errno == EDQUOT;
        perr_set(e, nospace ? PK_NOSPACE : PK_INTERNAL, nospace ? "could not stage request body: local storage is full"
                                                                : "could not stage request body");
        if (!nospace) snprintf(e->code, sizeof e->code, "io_error");
        return -1;
    }
    unsigned char d[32];
    pool_sha_final(&sh, d);
    sha_hex(d, hex);
    return 0;
}

int pool_route_patch(app *a, const ok_request *req, ok_response *res, pool_def *p, const char *path)
{
    patch_plan pl;
    perr e = { 0 };
    int rc = 0;
    long long cur_size = 0;
    char member[POOL_ID_LEN + 1];
    if (patch_precheck(a, req, res, &pl, &rc) != 0) return rc;

    /* Before the body: a first resolution without the mutex (refuses what would be refused
     * anyway), then the core's preflight of that member. */
    {
        pview v;
        if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, &e) != 0) return pw_reply_perr(res, &e);
        int r = patch_member(&v, path, &pl, &cur_size, member, &e);
        view_close(&v);
        if (r != 0) return pw_reply_perr(res, &e);
        pcli_res cr;
        const char *args[] = { "preflight", member, NULL };
        if (core_run(&cr, args) != 0 && strcmp(cr.code, "unknown_command") != 0) {
            perr_cli(&e, &cr, "");
            pcli_free(&cr);
            return pw_reply_perr(res, &e);
        }
        pcli_free(&cr);
    }

    long long reserve = 0;
    if (!strcmp(pl.command, "resize")) {
        reserve = pl.number;
    } else if (pl.length > 0) {
        long long end = pl.number + pl.length;
        long long need = cur_size > end ? cur_size : end;
        if (need > pl.limit) need = pl.limit;
        reserve = pl.length > LLONG_MAX - need ? LLONG_MAX : pl.length + need;
    }
    int budget_held = 0;
#ifdef NATIVE_HAVE_FILES
    {
        int bst = 0;
        char bcode[64], bmsg[400];
        if (files_transfer_acquire(a, reserve, &bst, bcode, sizeof bcode, bmsg, sizeof bmsg) != 0)
            return pw_reply_code(res, bst, bcode, bmsg);
        budget_held = 1;
    }
#endif
    if (!sys_staging_room(reserve)) {
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, reserve);
#endif
        return pw_reply_code(res, 507, "staging_limit", "no staging room for the request body");
    }

    /* Stage the body (not for a resize). */
    char staged[POOL_PATHBUF] = "", hex[65] = EMPTY_SHA;
    if (strcmp(pl.command, "resize") != 0) {
        int fd;
        if (pw_stage_file(staged, sizeof staged, &fd) != 0) {
            staged[0] = '\0';
#ifdef NATIVE_HAVE_FILES
            if (budget_held) files_transfer_release(a, reserve);
#endif
            return pw_reply_code(res, 500, "io_error", "could not stage request body");
        }
        int r = read_body_to(req, fd, pl.length, hex, &e);
        close(fd);
        if (r != 0) {
            unlink(staged);
#ifdef NATIVE_HAVE_FILES
            if (budget_held) files_transfer_release(a, reserve);
#endif
            return pw_reply_perr(res, &e);
        }
    }
    if (pl.digest[0] && strcmp(pl.digest, hex) != 0) {
        if (staged[0]) unlink(staged);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, reserve);
#endif
        return pw_reply_code(res, 400, "digest_mismatch", "body does not match X-Content-SHA256");
    }

    /* The decision that counts, under the mutex and the write gate. */
    if (pw_begin_write(a, p, &e) != 0) {
        if (staged[0]) unlink(staged);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, reserve);
#endif
        return pw_reply_perr(res, &e);
    }
    pview v;
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, &e) != 0) {
        pthread_mutex_unlock(&a->data_mu);
        if (staged[0]) unlink(staged);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, reserve);
#endif
        return pw_reply_perr(res, &e);
    }
    if (patch_member(&v, path, &pl, NULL, member, &e) != 0) {
        view_close(&v);
        pthread_mutex_unlock(&a->data_mu);
        if (staged[0]) unlink(staged);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, reserve);
#endif
        return pw_reply_perr(res, &e);
    }
    view_close(&v);
    char num[24], cap[24], gen[24];
    snprintf(num, sizeof num, "%lld", pl.number);
    snprintf(cap, sizeof cap, "%lld", pl.limit);
    snprintf(gen, sizeof gen, "%lld", pl.generation);
    const char *args[9];
    size_t k = 0;
    args[k++] = pl.command;
    args[k++] = member;
    args[k++] = path;
    args[k++] = num;
    args[k++] = cap;
    args[k++] = S.tmp;
    if (staged[0]) args[k++] = staged;
    if (pl.has_gen) args[k++] = gen;
    args[k] = NULL;
    pcli_res r;
    rc = core_run(&r, args);
    pthread_mutex_unlock(&a->data_mu);
    if (staged[0]) unlink(staged);
#ifdef NATIVE_HAVE_FILES
    if (budget_held) files_transfer_release(a, reserve);
#endif
    (void)budget_held;
    if (rc != 0) {
        perr_cli(&e, &r, "");
        pcli_free(&r);
        return pw_reply_perr(res, &e);
    }
    rc = pw_reply_member_result(res, 200, r.doc, member, p->id);
    pcli_free(&r);
    return rc;
}

/* ---------------- SETATTR ---------------- */

int pool_route_attrs(app *a, const ok_request *req, ok_response *res, pool_def *p)
{
    static const char *const allowed[] = { "path", "kind", "attrs", "generation", "size", NULL };
    pj_val *body;
    perr e = { 0 };
    char path[POOL_MAX_PATH + 2], kind[16] = "", attrs[96] = "", gen[24] = "";
    int done, has_size = 0;
    long long size = 0;
    if (pw_json_body(req, res, &body) != 0 || !body) return 0;
    for (size_t i = 0; i < body->n; i++) {
        int known = 0;
        for (int j = 0; allowed[j]; j++) known |= !strcmp(body->keys[i], allowed[j]);
        if (!known) {
            pj_free(body);
            return pw_reply_code(res, 400, "invalid_argument", "unknown SETATTR fields");
        }
    }
    int rc = pw_body_path(res, body, "path", path, sizeof path, &done);
    if (done) {
        pj_free(body);
        return rc;
    }
    const pj_val *kv = pj_get(body, "kind");
    if (kv && pj_str(kv) && strlen(pj_str(kv)) < sizeof kind) pool_cpy(kind, sizeof kind, pj_str(kv));
    const pj_val *at = pj_get(body, "attrs");
    if (at) {
        if (!pj_str(at) || !pw_valid_attrs_tuple(pj_str(at)) || strlen(pj_str(at)) >= sizeof attrs) {
            pj_free(body);
            return pw_reply_code(res, 400, "invalid_argument", "invalid attributes");
        }
        pool_cpy(attrs, sizeof attrs, pj_str(at));
    }
    const pj_val *sz = pj_get(body, "size");
    if (sz) {
        has_size = 1;
        if (!pj_int(sz, &size) || size < 0 || strcmp(kind, "file") != 0) {
            pj_free(body);
            return pw_reply_code(res, 400, "invalid_argument", "invalid SETATTR request");
        }
    }
    const pj_val *g = pj_get(body, "generation");
    if (g) {
        long long gv;
        if (!pj_int(g, &gv) || gv <= 0) {
            pj_free(body);
            return pw_reply_code(res, 400, "invalid_argument", "invalid SETATTR request");
        }
        snprintf(gen, sizeof gen, "%lld", gv);
    }
    pj_free(body);
    if ((strcmp(kind, "file") && strcmp(kind, "folder")) || (!attrs[0] && !has_size))
        return pw_reply_code(res, 400, "invalid_argument", "invalid SETATTR request");
    const long long limit = app_transfer_limit(a);
    if (has_size && size > limit) {
        char msg[96];
        snprintf(msg, sizeof msg, "PATCH size limit is %lld bytes", limit);
        return pw_reply_code(res, 413, "too_large", msg);
    }
    int budget_held = 0;
#ifdef NATIVE_HAVE_FILES
    if (has_size) {
        int bst = 0;
        char bcode[64], bmsg[400];
        if (files_transfer_acquire(a, size, &bst, bcode, sizeof bcode, bmsg, sizeof bmsg) != 0)
            return pw_reply_code(res, bst, bcode, bmsg);
        budget_held = 1;
    }
#endif

    if (pw_begin_write(a, p, &e) != 0) {
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, size);
#endif
        return pw_reply_perr(res, &e);
    }
    pview v;
    char member[POOL_ID_LEN + 1];
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, &e) != 0) {
        pthread_mutex_unlock(&a->data_mu);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, size);
#endif
        return pw_reply_perr(res, &e);
    }
    int r;
    if (!strcmp(kind, "folder")) {
        r = resolve_folder(&v, path, member, &e);
        if (r != 0 && e.kind == PK_NOT_FOUND) perr_set(&e, PK_NOT_FOUND, "metadata target is missing");
    } else {
        r = resolve_file(&v, path, has_size ? 1 : 0, size, NULL, member, &e);
        if (r != 0 && e.kind == PK_IS_FOLDER && has_size) perr_set(&e, PK_IS_FOLDER, "PATCH path is a folder");
        else if (r != 0 && (e.kind == PK_NOT_FOUND || e.kind == PK_IS_FOLDER)) perr_set(&e, PK_NOT_FOUND, "metadata target is missing");
    }
    view_close(&v);
    if (r != 0) {
        pthread_mutex_unlock(&a->data_mu);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, size);
#endif
        return pw_reply_perr(res, &e);
    }
    if (has_size && !sys_staging_room(size)) {
        pthread_mutex_unlock(&a->data_mu);
#ifdef NATIVE_HAVE_FILES
        if (budget_held) files_transfer_release(a, size);
#endif
        return pw_reply_code(res, 507, "staging_limit", "no staging room for the new size");
    }
    char ss[24], cs[24];
    snprintf(ss, sizeof ss, "%lld", size);
    snprintf(cs, sizeof cs, "%lld", limit);
    const char *args[] = { "setattrs", member, path, kind, attrs, gen, has_size ? ss : NULL, cs, S.tmp, NULL };
    pcli_res cr;
    rc = core_run(&cr, args);
    pthread_mutex_unlock(&a->data_mu);
#ifdef NATIVE_HAVE_FILES
    if (budget_held) files_transfer_release(a, size);
#endif
    (void)budget_held;
    if (rc != 0) {
        perr_cli(&e, &cr, "");
        pcli_free(&cr);
        return pw_reply_perr(res, &e);
    }
    rc = pw_reply_member_result(res, 200, cr.doc, member, p->id);
    pcli_free(&cr);
    return rc;
}
