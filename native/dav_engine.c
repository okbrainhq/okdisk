/* dav_engine.c - see dav_engine.h. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "dav_engine.h"
#include "dav_util.h"
#include "okdisk.h"
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static void set_err(de_err *e, const char *code, const char *msg) {
    snprintf(e->code, sizeof e->code, "%s", code);
    snprintf(e->msg, sizeof e->msg, "%s", msg ? msg : "");
}

/* Run one engine command. On success returns the parsed reply (caller frees); NULL with e set. */
static dj *run(app *a, de_err *e, int argc, const char *const *argv) {
    if (!du_state_ok(a)) {
        set_err(e, "unavailable", "state directory is not ROOT/state");
        return NULL;
    }
    char *args[16];
    if (argc < 1 || argc > 16) {
        set_err(e, "internal", "bad engine call");
        return NULL;
    }
    for (int i = 0; i < argc; i++) args[i] = (char *)argv[i];
    int code = 0;
    char *out = okd_execute(a->state, argc, args, &code);
    if (!out) {
        set_err(e, "internal", "engine out of memory");
        return NULL;
    }
    dj *doc = dj_parse(out, strlen(out));
    free(out);
    if (!doc || doc->t != DJ_OBJ) {
        dj_free(doc);
        set_err(e, "internal", "engine reply is not a JSON object");
        return NULL;
    }
    if (dj_true(dj_get(doc, "ok"))) return doc;
    const char *c = dj_str(dj_get(doc, "error")), *m = dj_str(dj_get(doc, "message"));
    set_err(e, c && *c ? c : "internal", m);
    dj_free(doc);
    return NULL;
}

int de_cmd(app *a, de_err *e, int argc, const char *const *argv) {
    dj *doc = run(a, e, argc, argv);
    dj_free(doc);
    return doc ? 0 : -1;
}

int de_dirs(app *a, de_dir **out, size_t *n, de_err *e) {
    *out = NULL;
    *n = 0;
    const char *argv[] = {"status"};
    dj *doc = run(a, e, 1, argv);
    if (!doc) return -1;
    const dj *dirs = dj_get(doc, "dirs");
    size_t cap = dirs && dirs->t == DJ_ARR ? dirs->n : 0;
    de_dir *v = calloc(cap ? cap : 1, sizeof *v);
    if (!v) {
        dj_free(doc);
        set_err(e, "internal", "out of memory");
        return -1;
    }
    size_t k = 0;
    for (const dj *d = dirs ? dirs->child : NULL; d; d = d->next) {
        const char *id = dj_str(dj_get(d, "id")), *name = dj_str(dj_get(d, "name"));
        if (!id || !name || !du_is_hex(id, 32) || !du_valid_segment(name, strlen(name))) continue;
        memcpy(v[k].id, id, 33);
        snprintf(v[k].name, sizeof v[k].name, "%s", name);
        k++;
    }
    dj_free(doc);
    *out = v;
    *n = k;
    return 0;
}

int de_find_dir(app *a, const char *name, char id[33], de_err *e) {
    de_dir *v;
    size_t n;
    if (de_dirs(a, &v, &n, e)) return -1;
    int found = 0;
    for (size_t i = 0; i < n; i++)
        if (!strcmp(v[i].name, name)) {
            if (!found) memcpy(id, v[i].id, 33);
            found++;
        }
    free(v);
    if (found == 1) return 0;
    set_err(e, "not_found", found ? "ambiguous directory name" : "no such directory");
    return -1;
}

void de_entries_free(de_entry *v, size_t n) {
    for (size_t i = 0; i < n; i++) free(v[i].name);
    free(v);
}

static int u64_of(const dj *v, uint64_t *out) {
    long long x;
    if (dj_int(v, &x) || x < 0) return -1;
    *out = (uint64_t)x;
    return 0;
}

/* attrs.mtime.seconds of an engine row, as linux/dav/core_bridge.c reads it */
static void row_mtime(const dj *x, int *has, int64_t *sec) {
    long long v;
    const dj *m = dj_get(dj_get(x, "attrs"), "mtime");
    *has = 0;
    *sec = -1;
    if (m && !dj_int(dj_get(m, "seconds"), &v)) {
        *has = 1;
        *sec = v;
    }
}

int de_list(app *a, const char *dir, const char *rel, de_entry **out, size_t *n, de_err *e) {
    *out = NULL;
    *n = 0;
    const char *argv[] = {"browse", dir, rel};
    dj *doc = run(a, e, *rel ? 3 : 2, argv);
    if (!doc) return -1;
    /* Go's lookup serves only a proven directory (okd_dav_lookup: 503 otherwise). */
    const dj *iv = dj_get(doc, "index_verified"), *hp = dj_get(doc, "head_proven");
    if ((iv && !dj_true(iv)) || (hp && !dj_true(hp))) {
        dj_free(doc);
        set_err(e, "replica_unavailable", "the directory cannot be proven current now");
        return -1;
    }
    const dj *ents = dj_get(doc, "entries");
    if (!ents || ents->t != DJ_ARR) {
        dj_free(doc);
        set_err(e, "internal", "engine listing has no entries");
        return -1;
    }
    de_entry *v = calloc(ents->n ? ents->n : 1, sizeof *v);
    if (!v) {
        dj_free(doc);
        set_err(e, "internal", "out of memory");
        return -1;
    }
    size_t k = 0;
    int bad = 0;
    for (const dj *x = ents->child; x; x = x->next) {
        const char *name = dj_str(dj_get(x, "name")), *kind = dj_str(dj_get(x, "kind"));
        if (!name || !kind || !du_valid_segment(name, strlen(name))) { bad = 1; break; }
        de_entry *en = &v[k];
        en->folder = !strcmp(kind, "folder");
        if (!en->folder) {
            const char *sha = dj_str(dj_get(x, "sha256"));
            if (strcmp(kind, "file") || !sha || !du_is_hex(sha, 64) || u64_of(dj_get(x, "size"), &en->size)) {
                bad = 1;
                break;
            }
            memcpy(en->sha, sha, 65);
        }
        row_mtime(x, &en->has_mtime, &en->mtime);
        if (dj_int(dj_get(x, "generation"), &en->gen)) en->gen = 0;
        en->name = strdup(name);
        if (!en->name) { bad = 1; break; }
        k++;
    }
    dj_free(doc);
    if (bad) {
        de_entries_free(v, k);
        set_err(e, "internal", "unexpected engine listing");
        return -1;
    }
    *out = v;
    *n = k;
    return 0;
}

int de_stat(app *a, const char *dir, const char *rel, de_item *it, de_err *e) {
    memset(it, 0, sizeof *it);
    it->parent_ok = 1;
    it->mtime = -1;
    if (!*rel) {
        /* the directory root: proven like any lookup (a cheap listing of its top level) */
        de_entry *v;
        size_t n;
        if (de_list(a, dir, "", &v, &n, e)) return -1;
        de_entries_free(v, n);
        it->exists = it->folder = 1;
        return 0;
    }
    char parent[DU_MAX_PATH + 1];
    const char *name;
    du_split(rel, parent, sizeof parent, &name);
    de_entry *v;
    size_t n;
    if (de_list(a, dir, parent, &v, &n, e)) {
        /* browse says not_found for a missing folder, invalid_argument when it is a file */
        if (*parent && (!strcmp(e->code, "not_found") || !strcmp(e->code, "invalid_argument"))) {
            it->parent_ok = 0;
            return 0;
        }
        return -1;
    }
    for (size_t i = 0; i < n; i++)
        if (!strcmp(v[i].name, name)) {
            it->exists = 1;
            it->folder = v[i].folder;
            it->size = v[i].size;
            memcpy(it->sha, v[i].sha, sizeof it->sha);
            it->has_mtime = v[i].has_mtime;
            it->mtime = v[i].mtime;
            it->gen = v[i].gen;
            break;
        }
    de_entries_free(v, n);
    return 0;
}

void de_get_close(app *a, int fd, long long reserved) {
    if (fd >= 0) close(fd);
    if (reserved >= 0) app_transfer_release(a, reserved, 0);
}

int de_get(app *a, const char *dir, const char *rel, uint64_t expected_size, uint64_t max, int *fd, uint64_t *size,
           char sha[65], long long *reserved_out, de_err *e) {
    *fd = -1;
    *reserved_out = -1;
    if (expected_size > max || expected_size > (uint64_t)LLONG_MAX) {
        set_err(e, "too_large", "file is larger than this server stages");
        return -1;
    }
    char sdir[PATH_MAX], path[PATH_MAX];
    if (du_stage_dir(a, sdir, sizeof sdir)) {
        set_err(e, "io_error", "cannot prepare a staging directory");
        return -1;
    }
    char bcode[48] = "", bmsg[200] = "";
    if (app_transfer_acquire(a, sdir, (long long)expected_size, 0, NULL, bcode, sizeof bcode, bmsg, sizeof bmsg)) {
        set_err(e, bcode[0] ? bcode : "no_space", bmsg[0] ? bmsg : "not enough local temp space");
        return -1;
    }
    if (du_stage_name(a, path, sizeof path)) {
        app_transfer_release(a, (long long)expected_size, 0);
        set_err(e, "io_error", "cannot prepare a staging file");
        return -1;
    }
    const char *argv[] = {"get", dir, rel, path};
    dj *doc = run(a, e, 4, argv);
    int f = open(path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    unlink(path);
    if (!doc) {
        if (f >= 0) close(f);
        app_transfer_release(a, (long long)expected_size, 0);
        return -1;
    }
    const char *s = dj_str(dj_get(doc, "sha256"));
    uint64_t n = 0;
    struct stat st;
    int ok = s && du_is_hex(s, 64) && !u64_of(dj_get(doc, "size"), &n) && f >= 0 && fstat(f, &st) == 0 &&
             S_ISREG(st.st_mode) && (uint64_t)st.st_size == n;
    if (ok) memcpy(sha, s, 65);
    dj_free(doc);
    if (!ok) {
        if (f >= 0) close(f);
        app_transfer_release(a, (long long)expected_size, 0);
        set_err(e, "io_error", "staged download does not match the engine's facts");
        return -1;
    }
    if (n > max) {
        close(f);
        app_transfer_release(a, (long long)expected_size, 0);
        set_err(e, "too_large", "file is larger than this server stages");
        return -1;
    }
    *fd = f;
    *size = n;
    *reserved_out = (long long)expected_size;
    return 0;
}

/* Stage n bytes of src_fd into a private file while holding n bytes of the shared transfer
 * reservation; path_out gets its name and *reserved_out gets the acquired byte count. 0 or -1. */
static int stage_copy(app *a, int src_fd, uint64_t n, char *path_out, size_t cap, long long *reserved_out, de_err *e) {
    *reserved_out = -1;
    if (n > (uint64_t)LLONG_MAX) {
        set_err(e, "too_large", "file is larger than this server stages");
        return -1;
    }
    char dir[PATH_MAX];
    if (du_stage_dir(a, dir, sizeof dir)) {
        set_err(e, "io_error", "cannot prepare a staging directory");
        return -1;
    }
    char bcode[48] = "", bmsg[200] = "";
    if (app_transfer_acquire(a, dir, (long long)n, 0, NULL, bcode, sizeof bcode, bmsg, sizeof bmsg)) {
        set_err(e, bcode[0] ? bcode : "no_space", bmsg[0] ? bmsg : "not enough local temp space");
        return -1;
    }
    int f = du_stage_file(a, path_out, cap);
    if (f < 0) {
        int er = errno;
        app_transfer_release(a, (long long)n, 0);
        set_err(e, er == ENOSPC || er == EDQUOT ? "no_space" : "io_error",
                er == ENOSPC || er == EDQUOT ? "local storage is full" : "cannot create a staging file");
        return -1;
    }
    int bad = (n && du_copy_fd(src_fd, f, n)) || fsync(f) != 0;
    int er = errno;
    close(f);
    if (bad) {
        unlink(path_out);
        app_transfer_release(a, (long long)n, 0);
        set_err(e, er == ENOSPC || er == EDQUOT ? "no_space" : "io_error",
                er == ENOSPC || er == EDQUOT ? "local storage is full" : "cannot stage the upload");
        return -1;
    }
    *reserved_out = (long long)n;
    return 0;
}

int de_put_fd(app *a, const char *dir, const char *rel, int src_fd, uint64_t n, const char *cmd, de_err *e) {
    char path[PATH_MAX];
    long long resv = -1;
    if (stage_copy(a, src_fd, n, path, sizeof path, &resv, e)) return -1;
    const char *argv[] = {cmd, dir, rel, path};
    int r = de_cmd(a, e, 4, argv);
    unlink(path);
    app_transfer_release(a, resv, 0);
    return r;
}

static void attrs_of(int64_t ns, char out[48]) { snprintf(out, 48, "-1:-1:%lld", (long long)ns); }

int de_setattrs(app *a, const char *dir, const char *rel, int folder, int64_t mtime_ns, long long guard, de_err *e) {
    char attrs[48], g[24] = "";
    attrs_of(mtime_ns, attrs);
    if (guard > 0) snprintf(g, sizeof g, "%lld", guard);
    const char *argv[] = {"setattrs", dir, rel, folder ? "folder" : "file", attrs, g};
    return de_cmd(a, e, 6, argv);
}

int de_put_mtime(app *a, const char *dir, const char *rel, int src_fd, uint64_t n, int create_only, int64_t mtime_ns,
                 de_put_result *out, de_err *e) {
    char path[PATH_MAX], attrs[48];
    long long resv = -1;
    if (stage_copy(a, src_fd, n, path, sizeof path, &resv, e)) return -1;
    dj *doc;
    if (create_only && mtime_ns >= 0) {
        attrs_of(mtime_ns, attrs);
        const char *argv[] = {"create-with-attrs", dir, rel, path, attrs};
        doc = run(a, e, 5, argv);
    } else {
        const char *argv[] = {create_only ? "put-if-absent" : "put", dir, rel, path};
        doc = run(a, e, 4, argv);
    }
    unlink(path);
    app_transfer_release(a, resv, 0);
    if (!doc) return -1;
    de_put_result r;
    memset(&r, 0, sizeof r);
    const char *sha = dj_str(dj_get(doc, "sha256"));
    if (sha && du_is_hex(sha, 64)) memcpy(r.sha, sha, 65);
    if (u64_of(dj_get(doc, "size"), &r.size)) r.size = UINT64_MAX;
    if (dj_int(dj_get(doc, "generation"), &r.gen)) r.gen = 0;
    dj_free(doc);
    if (!create_only && mtime_ns >= 0 && de_setattrs(a, dir, rel, 0, mtime_ns, r.gen, e)) return -1;
    if (out) *out = r;
    return 0;
}

int de_folder_create(app *a, const char *dir, const char *rel, int64_t mtime_ns, de_err *e) {
    char attrs[48];
    attrs_of(mtime_ns, attrs);
    const char *argv[] = {"folder-create", dir, rel, attrs};
    return de_cmd(a, e, mtime_ns >= 0 ? 4 : 3, argv);
}

int de_delete(app *a, const char *dir, const char *rel, int folder, char *trash_id, de_err *e) {
    const char *argv[] = {folder ? "folder-delete" : "delete", dir, rel};
    dj *doc = run(a, e, 3, argv);
    if (!doc) return -1;
    if (trash_id) {
        const char *t = dj_str(dj_get(doc, "trash_id"));
        snprintf(trash_id, 65, "%s", t && strlen(t) < 65 ? t : "");
    }
    dj_free(doc);
    return 0;
}

int de_trash_restore(app *a, const char *id, const char *target, de_err *e) {
    const char *argv[] = {"trash-restore", id, target};
    return de_cmd(a, e, target && *target ? 3 : 2, argv);
}

static int is(const char *c, const char *const *v) {
    for (; *v; v++)
        if (!strcmp(c, *v)) return 1;
    return 0;
}

/* err_to_http_write of linux/dav/core_bridge.c (local codes: io_error 500, internal 500). */
int de_http_status(const char *c) {
    static const char *const s413[] = {"too_large", NULL}, *const s412[] = {"precondition_failed", "not_sync", NULL},
                             *const s404[] = {"not_found", "dir_not_found", NULL},
                             *const s409[] = {"not_directory", "is_directory", "conflict", "exists", "not_empty", NULL},
                             *const s400[] = {"invalid_path", "invalid_argument", "unsafe_path", "usage", NULL},
                             *const s403[] = {"refused", NULL}, *const s507[] = {"insufficient_storage", "no_space", "staging_limit", NULL},
                             *const s503[] = {"replica_unavailable", "replica_stale", "insufficient_stores", "locked",
                                              "in_doubt", "frozen", "read_only", "not_initialized", "unavailable",
                                              "busy", NULL};
    if (!c || !*c) return 500;
    if (is(c, s413)) return 413;
    if (is(c, s412)) return 412;
    if (is(c, s404)) return 404;
    if (is(c, s409)) return 409;
    if (is(c, s400)) return 400;
    if (is(c, s403)) return 403;
    if (is(c, s507)) return 507;
    if (is(c, s503)) return 503;
    return 500;
}

/* err_to_http_read: a browse of a file is "invalid_argument" there, so 404. */
int de_http_read(const char *c) {
    if (!c || !*c) return 500;
    if (!strcmp(c, "not_found") || !strcmp(c, "dir_not_found") || !strcmp(c, "invalid_argument")) return 404;
    if (!strcmp(c, "conflict")) return 409;
    if (!strcmp(c, "no_space") || !strcmp(c, "insufficient_storage")) return 507;
    if (!strcmp(c, "io_error") || !strcmp(c, "corrupt") || !strcmp(c, "internal")) return 500;
    if (!strcmp(c, "too_large")) return 413; /* local: larger than this server stages */
    if (!strcmp(c, "invalid_path") || !strcmp(c, "usage")) return 400;
    return 503;
}

static const char *direct_of(int st) {
    switch (st) {
    case 400: case 413: return "invalid";
    case 403: return "readonly";
    case 404: return "missing";
    case 409: case 412: return "exists";
    case 503: return "offline";
    }
    return "io";
}

const char *de_direct_read_code(const char *c) { return direct_of(de_http_read(c)); }

/* linux/dav directStatus(httpStatusOf(err)) of an engine failure. */
const char *de_direct_code(const char *c) {
    switch (de_http_status(c)) {
    case 400: case 413: return "invalid";
    case 403: return "readonly";
    case 404: return "missing";
    case 409: case 412: return "exists";
    case 503: return "offline";
    }
    return "io";
}
