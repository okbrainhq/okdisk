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

int de_list(app *a, const char *dir, const char *rel, de_entry **out, size_t *n, de_err *e) {
    *out = NULL;
    *n = 0;
    const char *argv[] = {"browse", dir, rel};
    dj *doc = run(a, e, *rel ? 3 : 2, argv);
    if (!doc) return -1;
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
    if (!*rel) {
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
            break;
        }
    de_entries_free(v, n);
    return 0;
}

int de_get(app *a, const char *dir, const char *rel, uint64_t max, int *fd, uint64_t *size, char sha[65], de_err *e) {
    *fd = -1;
    char path[PATH_MAX];
    if (du_stage_name(a, path, sizeof path)) {
        set_err(e, "io_error", "cannot prepare a staging file");
        return -1;
    }
    const char *argv[] = {"get", dir, rel, path};
    dj *doc = run(a, e, 4, argv);
    int f = open(path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    unlink(path);
    if (!doc) {
        if (f >= 0) close(f);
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
        set_err(e, "io_error", "staged download does not match the engine's facts");
        return -1;
    }
    if (n > max) {
        close(f);
        set_err(e, "too_large", "file is larger than this server stages");
        return -1;
    }
    *fd = f;
    *size = n;
    return 0;
}

int de_put_fd(app *a, const char *dir, const char *rel, int src_fd, uint64_t n, const char *cmd, de_err *e) {
    char path[PATH_MAX];
    int f = du_stage_file(a, path, sizeof path);
    if (f < 0) {
        set_err(e, "io_error", "cannot create a staging file");
        return -1;
    }
    int bad = (n && du_copy_fd(src_fd, f, n)) || fsync(f) != 0;
    close(f);
    if (bad) {
        unlink(path);
        set_err(e, "io_error", "cannot stage the upload");
        return -1;
    }
    const char *argv[] = {cmd, dir, rel, path};
    int r = de_cmd(a, e, 4, argv);
    unlink(path);
    return r;
}

int de_http_status(const char *c) {
    static const struct { const char *code; int st; } map[] = {
        {"not_found", 404}, {"not_initialized", 503},
        {"invalid_path", 400}, {"invalid_argument", 400}, {"usage", 400}, {"unsafe_path", 400},
        {"too_large", 413}, {"staging_limit", 507}, {"no_space", 507},
        {"exists", 405}, {"conflict", 409}, {"not_empty", 409}, {"is_directory", 409}, {"not_directory", 409},
        {"precondition_failed", 412}, {"idempotency_conflict", 409},
        {"read_only", 403}, {"frozen", 403}, {"refused", 403},
        {"replica_unavailable", 503}, {"replica_stale", 503}, {"insufficient_stores", 503}, {"locked", 503},
        {"unprovable", 503}, {"in_doubt", 503}, {"marker_missing", 503}, {"marker_invalid", 503},
        {"unavailable", 503}, {"corrupt", 500},
    };
    for (size_t i = 0; i < sizeof map / sizeof map[0]; i++)
        if (!strcmp(map[i].code, c)) return map[i].st;
    return 500;
}

const char *de_direct_code(const char *c) {
    switch (de_http_status(c)) {
    case 400: return "invalid";
    case 403: return "readonly";
    case 404: return "missing";
    case 405: case 409: case 412: return "exists";
    case 503: return "offline";
    }
    return !strcmp(c, "corrupt") ? "corrupt" : "io";
}
