#include "core_bridge.h"
#include "okd.h"

#ifdef __APPLE__
#include <libproc.h>
#include <sys/mount.h>
#include <sys/param.h>
#else
#include <sys/statvfs.h>
#endif

#include <errno.h>
#include <fcntl.h>
#include <inttypes.h>
#include <limits.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <unistd.h>

/* ---------------- inherited fd validation ---------------- */

static int check_sock_type(int fd, int expected) {
    int val = 0;
    socklen_t len = sizeof val;
    if (getsockopt(fd, SOL_SOCKET, SO_TYPE, &val, &len) != 0) return -1;
    if (val != expected) { errno = EINVAL; return -1; }
    return 0;
}

static int check_listening(int fd) {
#ifdef __APPLE__
    struct socket_fdinfo info;
    int n = proc_pidfdinfo(getpid(), fd, PROC_PIDFDSOCKETINFO, &info, sizeof info);
    if (n == (int)sizeof info && (info.psi.soi_options & SO_ACCEPTCONN)) return 0;
    if (n <= 0) return -1;
#else
    int enabled = 0;
    socklen_t len = sizeof enabled;
    if (getsockopt(fd, SOL_SOCKET, SO_ACCEPTCONN, &enabled, &len) != 0) return -1;
    if (enabled) return 0;
#endif
    errno = EINVAL;
    return -1;
}

int okd_dav_validate_fds(int listen_fd, int control_fd, char *err_buf, size_t err_cap) {
    struct sockaddr_storage peer;
    socklen_t plen = sizeof peer;
    if (check_sock_type(listen_fd, SOCK_STREAM) != 0 ||
        check_listening(listen_fd) != 0 ||
        check_sock_type(control_fd, SOCK_STREAM) != 0 ||
        getpeername(control_fd, (struct sockaddr *)&peer, &plen) != 0 ||
        fcntl(listen_fd, F_SETFD, FD_CLOEXEC) < 0 ||
        fcntl(control_fd, F_SETFD, FD_CLOEXEC) < 0) {
        snprintf(err_buf, err_cap, "DAV inherited sockets: %s", strerror(errno));
        return -1;
    }
    return 0;
}

/* ---------------- error mapping & JSON extraction ---------------- */

static int err_to_http_read(const okd_err *e) {
    if (!e || !e->code[0]) return 500;
    if (!strcmp(e->code, "not_found") || !strcmp(e->code, "dir_not_found")) return 404;
    if (!strcmp(e->code, "invalid_argument")) return 404; /* browse parent is a file */
    if (!strcmp(e->code, "conflict")) return 409;
    if (!strcmp(e->code, "no_space") || !strcmp(e->code, "insufficient_storage")) return 507;
    if (!strcmp(e->code, "io_error") || !strcmp(e->code, "corrupt")) return 500;
    return 503;
}

static int err_to_http_write(const okd_err *e) {
    if (!e || !e->code[0]) return 500;
    if (!strcmp(e->code, "too_large")) return 413;
    if (!strcmp(e->code, "precondition_failed") || !strcmp(e->code, "not_sync")) return 412;
    if (!strcmp(e->code, "not_found") || !strcmp(e->code, "dir_not_found")) return 404;
    if (!strcmp(e->code, "not_directory") || !strcmp(e->code, "is_directory") ||
        !strcmp(e->code, "conflict") || !strcmp(e->code, "exists") || !strcmp(e->code, "not_empty"))
        return 409;
    if (!strcmp(e->code, "invalid_path") || !strcmp(e->code, "invalid_argument") ||
        !strcmp(e->code, "unsafe_path"))
        return 400;
    if (!strcmp(e->code, "refused")) return 403;
    if (!strcmp(e->code, "insufficient_storage") || !strcmp(e->code, "no_space")) return 507;
    if (!strcmp(e->code, "replica_unavailable") || !strcmp(e->code, "replica_stale") ||
        !strcmp(e->code, "insufficient_stores") || !strcmp(e->code, "locked") ||
        !strcmp(e->code, "in_doubt") || !strcmp(e->code, "frozen") || !strcmp(e->code, "read_only") ||
        !strcmp(e->code, "not_initialized") || !strcmp(e->code, "unavailable") ||
        !strcmp(e->code, "busy"))
        return 503;
    return 500;
}

static int wrap_out_json(okd_ctx *c, char **json_out) {
    if (!json_out) return 0;
    size_t len = c->out.b.len;
    char *s = malloc(len + 3);
    if (!s) return 503;
    s[0] = '{';
    if (len) memcpy(s + 1, c->out.b.p, len);
    s[len + 1] = '}';
    s[len + 2] = '\0';
    *json_out = s;
    return 0;
}

static int open_ro(okd_ctx *c, const char *state_dir) {
    memset(c, 0, sizeof *c);
    c->lock_fd = -1;
    jw_init(&c->out);
    buf_init(&c->warnings);
    if (ctx_open(c, state_dir, 0, 0, DB_READ_STRICT) != 0) {
        int code = err_to_http_read(&c->err);
        ctx_close(c);
        jw_free(&c->out);
        buf_free(&c->warnings);
        return code;
    }
    if (db_exec(c, "PRAGMA temp_store=MEMORY") != 0) {
        ctx_close(c);
        jw_free(&c->out);
        buf_free(&c->warnings);
        return 500;
    }
    return 0;
}

static int open_rw(okd_ctx *c, const char *state_dir) {
    memset(c, 0, sizeof *c);
    c->lock_fd = -1;
    jw_init(&c->out);
    buf_init(&c->warnings);
    if (ctx_open(c, state_dir, 0, 1, 0) != 0) {
        int code = err_to_http_write(&c->err);
        ctx_close(c);
        jw_free(&c->out);
        buf_free(&c->warnings);
        return code;
    }
    return 0;
}

static void close_ctx(okd_ctx *c) {
    ctx_close(c);
    jw_free(&c->out);
    buf_free(&c->warnings);
}

/* Resolve a top-level live directory by name in one SQLite query (without probing offline stores). */
static int find_live_dir_by_name(okd_ctx *c, const char *name, okd_dir *out) {
    sqlite3_stmt *st = db_prep(c, "SELECT dir_id FROM dirs WHERE name=? AND trash_id=''");
    if (!st) return 500;
    sqlite3_bind_text(st, 1, name, -1, SQLITE_TRANSIENT);
    int row = db_row(c, st, "dirs");
    char id[OKD_ID_HEX + 1] = {0};
    if (row == 1) {
        const unsigned char *v = sqlite3_column_text(st, 0);
        if (v) snprintf(id, sizeof id, "%s", (const char *)v);
    }
    sqlite3_finalize(st);
    if (row < 0) return 500;
    if (row == 0 || !is_hex_id(id, OKD_ID_HEX)) return 404;
    int lr = dir_load(c, id, out);
    if (lr < 0) return 500;
    if (lr != 1 || out->trash_id[0]) return 404;
    return 0;
}

/* Parse a packed attrs string ("mode:atime:mtime") to extract mtime seconds. */
static int parse_packed_mtime_sec(const char *attrs, int64_t *sec_out) {
    if (!attrs || !*attrs) return 0;
    long long vals[4];
    if (attrs_parse(attrs, vals, 0) != 0) return 0;
    if (vals[2] < 0) return 0;
    *sec_out = (int64_t)(vals[2] / 1000000000LL);
    return 1;
}

/* ---------------- single-open lookup & file open ---------------- */

static int parse_fields_doc(okd_ctx *c, int rc, jnode **doc) {
    *doc = NULL;
    if (rc) return err_to_http_read(&c->err);
    okd_buf b;
    buf_init(&b);
    buf_puts(&b, "{");
    buf_put(&b, c->out.b.p, c->out.b.len);
    buf_puts(&b, "}");
    *doc = json_parse(b.p, b.len, NULL);
    buf_free(&b);
    jw_free(&c->out);
    jw_init(&c->out);
    return *doc ? 0 : 500;
}

static void emit_entry_json(okd_jw *w, const char *name, const char *dir_id, const char *rel,
                            int collection, long long size, const char *sha,
                            int has_mtime, int64_t mtime_sec, long long gen) {
    jw_obj(w, NULL);
    jw_str(w, "name", name);
    jw_str(w, "dir_id", dir_id);
    jw_str(w, "rel", rel);
    jw_bool(w, "collection", collection);
    jw_int(w, "size", size);
    jw_str(w, "sha256", sha ? sha : "");
    jw_bool(w, "has_mtime", has_mtime);
    jw_int(w, "mtime_sec", has_mtime ? (long long)mtime_sec : -1);
    jw_int(w, "generation", gen);
    jw_end_obj(w);
}

int okd_dav_lookup(const char *state_dir, const char *dav_path, int include_children, char **json_out) {
    *json_out = NULL;
    if (!dav_path || dav_path[0] != '/') return 400;

    okd_ctx c;
    int rc = open_ro(&c, state_dir);
    if (rc) return rc;

    okd_jw out;
    jw_init(&out);

    /* Root "/" */
    if (dav_path[1] == '\0') {
        jw_obj(&out, "self");
        jw_str(&out, "name", "OKDisk");
        jw_str(&out, "dir_id", "");
        jw_str(&out, "rel", "");
        jw_bool(&out, "collection", 1);
        jw_int(&out, "size", 0);
        jw_str(&out, "sha256", "");
        jw_bool(&out, "has_mtime", 0);
        jw_int(&out, "mtime_sec", -1);
        jw_int(&out, "generation", 0);
        jw_end_obj(&out);
        if (include_children) {
            jw_arr(&out, "children");
            sqlite3_stmt *st = db_prep(&c, "SELECT dir_id, name, head_gen FROM dirs WHERE trash_id='' ORDER BY name");
            if (!st) { jw_free(&out); close_ctx(&c); return 500; }
            int row;
            while ((row = db_row(&c, st, "dirs")) == 1) {
                const char *id = (const char *)sqlite3_column_text(st, 0);
                const char *name = (const char *)sqlite3_column_text(st, 1);
                long long gen = sqlite3_column_int64(st, 2);
                if (!id || !name || !is_hex_id(id, OKD_ID_HEX) || !valid_name(name) || strchr(name, '/'))
                    continue;
                emit_entry_json(&out, name, id, "", 1, 0, "", 0, -1, gen);
            }
            sqlite3_finalize(st);
            jw_end_arr(&out);
            if (row < 0) { jw_free(&out); close_ctx(&c); return 500; }
        }
        size_t len = out.b.len;
        char *res = malloc(len + 3);
        if (!res) { jw_free(&out); close_ctx(&c); return 503; }
        res[0] = '{';
        if (len) memcpy(res + 1, out.b.p, len);
        res[len + 1] = '}';
        res[len + 2] = '\0';
        *json_out = res;
        jw_free(&out);
        close_ctx(&c);
        return 0;
    }

    /* Parse top-level dir and relative path */
    const char *p = dav_path + 1;
    const char *slash = strchr(p, '/');
    char top[OKD_MAX_NAME + 1];
    const char *rel = "";
    if (slash) {
        size_t n = (size_t)(slash - p);
        if (n == 0 || n > OKD_MAX_NAME) { jw_free(&out); close_ctx(&c); return 400; }
        memcpy(top, p, n);
        top[n] = '\0';
        rel = slash + 1;
    } else {
        size_t n = strlen(p);
        if (n == 0 || n > OKD_MAX_NAME) { jw_free(&out); close_ctx(&c); return 400; }
        memcpy(top, p, n + 1);
    }

    okd_dir d;
    rc = find_live_dir_by_name(&c, top, &d);
    if (rc) { jw_free(&out); close_ctx(&c); return rc; }

    /* Single proof_dir check per Lookup request! */
    okd_proof pf;
    if (proof_dir(&c, &d, PROOF_READ, &pf) != 0) {
        rc = err_to_http_read(&c.err);
        jw_free(&out);
        close_ctx(&c);
        return rc;
    }
    if (!pf.index_verified || !pf.head_proven) {
        jw_free(&out);
        close_ctx(&c);
        return 503;
    }

    int is_collection = 1;
    long long self_size = 0, self_gen = d.head_gen;
    char self_sha[OKD_SHA_HEX + 1] = {0};
    int has_mtime = 0;
    int64_t mtime_sec = -1;
    const char *self_name = top;

    if (*rel) {
        if (!valid_logical_path(rel)) { jw_free(&out); close_ctx(&c); return 400; }
        const char *last_slash = strrchr(rel, '/');
        self_name = last_slash ? last_slash + 1 : rel;

        /* Check if file first (fast primary-key point lookup!) */
        sqlite3_stmt *q = db_prep(&c, "SELECT object, size, generation, attrs, deleted FROM entries WHERE dir_id=? AND path=?");
        if (!q) { jw_free(&out); close_ctx(&c); return 500; }
        sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(q, 2, rel, -1, SQLITE_TRANSIENT);
        int row = db_row(&c, q, "entries");
        if (row < 0) { sqlite3_finalize(q); jw_free(&out); close_ctx(&c); return 500; }
        if (row == 1 && !sqlite3_column_int(q, 4)) {
            is_collection = 0;
            const char *obj = (const char *)sqlite3_column_text(q, 0);
            self_size = sqlite3_column_int64(q, 1);
            self_gen = sqlite3_column_int64(q, 2);
            const char *attrs = (const char *)sqlite3_column_text(q, 3);
            if (!obj || !is_hex_id(obj, OKD_SHA_HEX) || self_size < 0) {
                sqlite3_finalize(q); jw_free(&out); close_ctx(&c); return 500;
            }
            memcpy(self_sha, obj, OKD_SHA_HEX + 1);
            has_mtime = parse_packed_mtime_sec(attrs, &mtime_sec);
            sqlite3_finalize(q);
        } else {
            sqlite3_finalize(q);
            /* Check if explicit or implied folder */
            int exists = tree_folder_exists(&c, d.id, rel);
            if (exists < 0) { jw_free(&out); close_ctx(&c); return 500; }
            if (!exists) { jw_free(&out); close_ctx(&c); return 404; }
            is_collection = 1;
            /* Read explicit folder attrs/generation if present */
            sqlite3_stmt *fq = db_prep(&c, "SELECT generation, attrs FROM folders WHERE dir_id=? AND path=?");
            if (fq) {
                sqlite3_bind_text(fq, 1, d.id, -1, SQLITE_TRANSIENT);
                sqlite3_bind_text(fq, 2, rel, -1, SQLITE_TRANSIENT);
                if (db_row(&c, fq, "folders") == 1) {
                    self_gen = sqlite3_column_int64(fq, 0);
                    const char *attrs = (const char *)sqlite3_column_text(fq, 1);
                    has_mtime = parse_packed_mtime_sec(attrs, &mtime_sec);
                }
                sqlite3_finalize(fq);
            }
        }
    }

    jw_obj(&out, "self");
    jw_str(&out, "name", self_name);
    jw_str(&out, "dir_id", d.id);
    jw_str(&out, "rel", rel);
    jw_bool(&out, "collection", is_collection);
    jw_int(&out, "size", self_size);
    jw_str(&out, "sha256", self_sha);
    jw_bool(&out, "has_mtime", has_mtime);
    jw_int(&out, "mtime_sec", has_mtime ? (long long)mtime_sec : -1);
    jw_int(&out, "generation", self_gen);
    jw_end_obj(&out);

    if (include_children && is_collection) {
        jnode *doc = NULL;
        rc = parse_fields_doc(&c, op_browse(&c, d.id, *rel ? rel : NULL), &doc);
        if (rc) { jw_free(&out); close_ctx(&c); return rc; }
        const jnode *entries = jget(doc, "entries");
        if (!entries || entries->t != JN_ARR) {
            json_free(doc); jw_free(&out); close_ctx(&c); return 500;
        }
        jw_arr(&out, "children");
        for (const jnode *e = entries->kids; e; e = e->next) {
            const char *ename = jstr(e, "name");
            const char *ekind = jstr(e, "kind");
            if (!ename || !ekind) continue;
            int col = !strcmp(ekind, "folder");
            long long esize = 0, egen = 0, emtime = -1;
            int ehas_mtime = 0;
            const char *esha = "";
            if (!col) {
                esha = jstr(e, "sha256");
                if (!esha || jint(e, "size", &esize) || esize < 0) continue;
            }
            (void)jint(e, "generation", &egen);
            if (!jint(jget(jget(e, "attrs"), "mtime"), "seconds", &emtime)) {
                ehas_mtime = 1;
            }
            char child_rel[OKD_MAX_PATH + 1];
            if (*rel) snprintf(child_rel, sizeof child_rel, "%s/%s", rel, ename);
            else snprintf(child_rel, sizeof child_rel, "%s", ename);
            emit_entry_json(&out, ename, d.id, child_rel, col, esize, esha, ehas_mtime, (int64_t)emtime, egen);
        }
        jw_end_arr(&out);
        json_free(doc);
    }

    size_t len = out.b.len;
    char *res = malloc(len + 3);
    if (!res) { jw_free(&out); close_ctx(&c); return 503; }
    res[0] = '{';
    if (len) memcpy(res + 1, out.b.p, len);
    res[len + 1] = '}';
    res[len + 2] = '\0';
    *json_out = res;
    jw_free(&out);
    close_ctx(&c);
    return 0;
}

int okd_dav_open_file(const char *state_dir, const char *dav_path, int open_fds,
                      okd_dav_open_result *res) {
    memset(res, 0, sizeof *res);
    res->mtime_sec = -1;
    for (int i = 0; i < OKD_DAV_MAX_REPLICAS; i++) res->fds[i] = -1;

    if (!dav_path || dav_path[0] != '/') return 400;
    if (dav_path[1] == '\0') {
        res->is_collection = 1;
        return 0;
    }

    const char *p = dav_path + 1;
    const char *slash = strchr(p, '/');
    char top[OKD_MAX_NAME + 1];
    const char *rel = "";
    if (slash) {
        size_t n = (size_t)(slash - p);
        if (n == 0 || n > OKD_MAX_NAME) return 400;
        memcpy(top, p, n);
        top[n] = '\0';
        rel = slash + 1;
    } else {
        size_t n = strlen(p);
        if (n == 0 || n > OKD_MAX_NAME) return 400;
        memcpy(top, p, n + 1);
    }

    okd_ctx c;
    int rc = open_ro(&c, state_dir);
    if (rc) return rc;

    okd_dir d;
    rc = find_live_dir_by_name(&c, top, &d);
    if (rc) { close_ctx(&c); return rc; }

    okd_proof pf;
    if (proof_dir(&c, &d, PROOF_READ, &pf) != 0) {
        rc = err_to_http_read(&c.err);
        close_ctx(&c);
        return rc;
    }
    if (!pf.index_verified || !pf.head_proven) {
        close_ctx(&c);
        return 503;
    }

    memcpy(res->catalog_id, c.catalog_id, OKD_ID_HEX + 1);
    memcpy(res->dir_id, d.id, OKD_ID_HEX + 1);

    if (!*rel) {
        res->is_collection = 1;
        close_ctx(&c);
        return 0;
    }
    if (!valid_logical_path(rel)) {
        close_ctx(&c);
        return 400;
    }

    sqlite3_stmt *q = db_prep(&c, "SELECT object, size, attrs, deleted FROM entries WHERE dir_id=? AND path=?");
    if (!q) { close_ctx(&c); return 500; }
    sqlite3_bind_text(q, 1, d.id, -1, SQLITE_TRANSIENT);
    sqlite3_bind_text(q, 2, rel, -1, SQLITE_TRANSIENT);
    int row = db_row(&c, q, "entries");
    if (row < 0) { sqlite3_finalize(q); close_ctx(&c); return 500; }
    if (row == 1 && !sqlite3_column_int(q, 3)) {
        const char *obj = (const char *)sqlite3_column_text(q, 0);
        long long fsize = sqlite3_column_int64(q, 1);
        const char *attrs = (const char *)sqlite3_column_text(q, 2);
        if (!obj || !is_hex_id(obj, OKD_SHA_HEX) || fsize < 0) {
            sqlite3_finalize(q); close_ctx(&c); return 500;
        }
        memcpy(res->sha256, obj, OKD_SHA_HEX + 1);
        res->size = (uint64_t)fsize;
        res->has_mtime = parse_packed_mtime_sec(attrs, &res->mtime_sec);
        res->is_collection = 0;
        sqlite3_finalize(q);

        if (open_fds && res->size > 0) {
            char obj_rel_path[128];
            object_rel(res->sha256, obj_rel_path);
            for (int i = 0; i < d.nmembers && res->nfds < OKD_DAV_MAX_REPLICAS; i++) {
                okd_store *s = ctx_store(&c, d.members[i]);
                if (!s || !s->path || store_open(s, c.catalog_id, 1) != 0) continue;
                int ofd = openat(s->fd, obj_rel_path, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
                if (ofd < 0) continue;
                struct stat ost;
                if (fstat(ofd, &ost) != 0 || !S_ISREG(ost.st_mode) || (uint64_t)ost.st_size != res->size) {
                    close(ofd);
                    continue;
                }
                res->fds[res->nfds++] = ofd;
            }
        }
        close_ctx(&c);
        return 0;
    }
    sqlite3_finalize(q);

    int exists = tree_folder_exists(&c, d.id, rel);
    close_ctx(&c);
    if (exists < 0) return 500;
    if (!exists) return 404;
    res->is_collection = 1;
    return 0;
}

/* ---------------- legacy read queries ---------------- */

int okd_dav_status(const char *state_dir, char **json_out) {
    *json_out = NULL;
    okd_ctx c;
    int rc = open_ro(&c, state_dir);
    if (rc) return rc;
    if (op_status(&c) != 0) {
        rc = err_to_http_read(&c.err);
    } else {
        rc = wrap_out_json(&c, json_out);
    }
    close_ctx(&c);
    return rc;
}

int okd_dav_browse(const char *state_dir, const char *dir_id, const char *rel_path, char **json_out) {
    *json_out = NULL;
    okd_ctx c;
    int rc = open_ro(&c, state_dir);
    if (rc) return rc;
    if (op_browse(&c, dir_id, (rel_path && *rel_path) ? rel_path : NULL) != 0) {
        rc = err_to_http_read(&c.err);
    } else {
        rc = wrap_out_json(&c, json_out);
    }
    close_ctx(&c);
    return rc;
}

int okd_dav_quota(const char *state_dir, uint64_t *avail_out, uint64_t *used_out) {
    *avail_out = 0;
    *used_out = 0;
    okd_ctx c;
    int rc = open_ro(&c, state_dir);
    if (rc) return rc;
    uint64_t min_avail = UINT64_MAX;
    uint64_t max_used = 0;
    int found = 0;
    for (int i = 0; i < c.nstores; i++) {
        okd_store *s = &c.stores[i];
        if (!s->path || store_open(s, c.catalog_id, 1) != 0) continue;
#ifdef __APPLE__
        struct statfs sf;
        if (fstatfs(s->fd, &sf) == 0) {
            uint64_t bsize = (uint64_t)sf.f_bsize;
            uint64_t avail = (uint64_t)sf.f_bavail * bsize;
            uint64_t total = (uint64_t)sf.f_blocks * bsize;
            uint64_t freeb = (uint64_t)sf.f_bfree * bsize;
            uint64_t used = total > freeb ? total - freeb : 0;
            if (avail < min_avail) min_avail = avail;
            if (used > max_used) max_used = used;
            found = 1;
        }
#else
        struct statvfs sv;
        if (fstatvfs(s->fd, &sv) == 0) {
            uint64_t bsize = (uint64_t)(sv.f_frsize ? sv.f_frsize : sv.f_bsize);
            uint64_t avail = (uint64_t)sv.f_bavail * bsize;
            uint64_t total = (uint64_t)sv.f_blocks * bsize;
            uint64_t freeb = (uint64_t)sv.f_bfree * bsize;
            uint64_t used = total > freeb ? total - freeb : 0;
            if (avail < min_avail) min_avail = avail;
            if (used > max_used) max_used = used;
            found = 1;
        }
#endif
    }
    close_ctx(&c);
    if (!found) return 503;
    *avail_out = min_avail;
    *used_out = max_used;
    return 0;
}

/* ---------------- fallback verified reader (for unindexed objects) ---------------- */

enum { STREAM_EMPTY = 0, STREAM_MEM = 2, STREAM_FD = 3 };

struct okd_dav_stream {
    int kind;
    unsigned char *mem;
    size_t mem_pos;
    size_t mem_len;
    int tmp_fd;
    uint64_t tmp_rem;
};

static int open_unlinked_tmp(void) {
    const char *base = getenv("TMPDIR");
    char tpl[PATH_MAX];
    int n = snprintf(tpl, sizeof tpl, "%s/okdisk-dav-stream-XXXXXX", (base && *base) ? base : "/tmp");
    if (n < 0 || (size_t)n >= sizeof tpl) return -1;
    int fd = mkstemp(tpl);
    if (fd < 0) return -1;
    (void)fcntl(fd, F_SETFD, FD_CLOEXEC);
    if (unlink(tpl) != 0) {
        close(fd);
        return -1;
    }
    return fd;
}

int okd_dav_stream_open(const char *state_dir, const char *dir_id, const char *rel_path,
                        const char *expected_sha, uint64_t expected_size,
                        uint64_t start, uint64_t length,
                        okd_dav_stream **stream_out) {
    *stream_out = NULL;
    if (!state_dir || !dir_id || !rel_path || !expected_sha) return 400;
    if (!is_hex_id(dir_id, OKD_ID_HEX) || !is_hex_id(expected_sha, OKD_SHA_HEX) ||
        !valid_logical_path(rel_path))
        return 400;
    if (length > expected_size || start > expected_size - length) return 416;

    okd_ctx c;
    int rc = open_ro(&c, state_dir);
    if (rc) return rc;

    okd_dir d;
    if (lookup_live_dir(&c, dir_id, &d) != 0) {
        rc = err_to_http_read(&c.err);
        close_ctx(&c);
        return rc;
    }
    okd_proof pf;
    if (proof_dir(&c, &d, PROOF_READ, &pf) != 0) {
        rc = err_to_http_read(&c.err);
        close_ctx(&c);
        return rc;
    }
    if (!pf.index_verified || !pf.head_proven) {
        close_ctx(&c);
        return 503;
    }

    int fds[OKD_MAX_R];
    int nfds = 0;
    char obj_rel_path[128];
    object_rel(expected_sha, obj_rel_path);
    for (int i = 0; i < d.nmembers; i++) {
        okd_store *s = ctx_store(&c, d.members[i]);
        if (!s || !s->path || store_open(s, c.catalog_id, 1) != 0) continue;
        int ofd = openat(s->fd, obj_rel_path, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
        if (ofd < 0) continue;
        struct stat ost;
        if (fstat(ofd, &ost) != 0 || !S_ISREG(ost.st_mode) || (uint64_t)ost.st_size != expected_size) {
            close(ofd);
            continue;
        }
        fds[nfds++] = ofd;
    }
    char catalog_copy[OKD_ID_HEX + 1];
    char state_copy[PATH_MAX];
    memcpy(catalog_copy, c.catalog_id, sizeof catalog_copy);
    snprintf(state_copy, sizeof state_copy, "%s", c.state_dir);
    close_ctx(&c);

    if (nfds == 0) return 503;

    int use_mem = length <= (4u << 20);
    unsigned char *mem_buf = NULL;
    int tmp_fd = -1;
    if (use_mem) {
        mem_buf = malloc(length ? (size_t)length : 1);
        if (!mem_buf) {
            for (int i = 0; i < nfds; i++) close(fds[i]);
            return 503;
        }
    } else {
        tmp_fd = open_unlinked_tmp();
        if (tmp_fd < 0) {
            for (int i = 0; i < nfds; i++) close(fds[i]);
            return 507;
        }
    }

    int verified = 0;
    uint64_t end = start + length;
    unsigned char buf[OKD_BLOCK_BYTES];
    for (int i = 0; i < nfds && !verified; i++) {
        int fd = fds[i];
        if (lseek(fd, 0, SEEK_SET) < 0) continue;
        if (!use_mem && (ftruncate(tmp_fd, 0) != 0 || lseek(tmp_fd, 0, SEEK_SET) < 0)) {
            verified = -1;
            break;
        }
        okd_sha h;
        sha_init(&h);
        okd_range_builder build = {0};
        if (expected_size <= (uint64_t)OKD_RANGE_LAZY_LIMIT) build.limit = (long long)expected_size;

        uint64_t pos = 0;
        int ok = 1;
        while (pos < expected_size) {
            size_t want = expected_size - pos >= sizeof buf ? sizeof buf : (size_t)(expected_size - pos);
            ssize_t n = read(fd, buf, want);
            if (n < 0 && errno == EINTR) continue;
            if (n <= 0) { ok = 0; break; }
            sha_update(&h, buf, (size_t)n);
            if (build.limit) range_feed(&build, buf, (size_t)n);
            uint64_t lo = pos < start ? start : pos;
            uint64_t hi = pos + (uint64_t)n > end ? end : pos + (uint64_t)n;
            if (lo < hi) {
                const unsigned char *src = buf + (size_t)(lo - pos);
                size_t cnt = (size_t)(hi - lo);
                if (use_mem) {
                    memcpy(mem_buf + (size_t)(lo - start), src, cnt);
                } else if (write_all(tmp_fd, src, cnt) != 0) {
                    ok = 0;
                    verified = -1;
                    break;
                }
            }
            pos += (uint64_t)n;
        }
        if (ok && pos == expected_size) {
            unsigned char extra;
            ssize_t tail = read(fd, &extra, 1);
            char got[OKD_SHA_HEX + 1];
            sha_final_hex(&h, got);
            if (tail == 0 && strcmp(got, expected_sha) == 0) {
                verified = 1;
                if (build.limit)
                    range_publish(&build, state_copy, catalog_copy, expected_sha, (long long)expected_size, LLONG_MAX);
            }
        }
        range_discard(&build);
        if (verified < 0) break;
    }

    for (int i = 0; i < nfds; i++) close(fds[i]);

    if (verified != 1) {
        free(mem_buf);
        if (tmp_fd >= 0) close(tmp_fd);
        return verified < 0 ? 507 : 500;
    }

    okd_dav_stream *st = calloc(1, sizeof *st);
    if (!st) {
        free(mem_buf);
        if (tmp_fd >= 0) close(tmp_fd);
        return 503;
    }
    st->tmp_fd = -1;
    if (use_mem) {
        st->kind = STREAM_MEM;
        st->mem = mem_buf;
        st->mem_len = (size_t)length;
    } else {
        if (lseek(tmp_fd, 0, SEEK_SET) < 0) {
            close(tmp_fd);
            free(st);
            return 500;
        }
        st->kind = STREAM_FD;
        st->tmp_fd = tmp_fd;
        st->tmp_rem = length;
    }
    *stream_out = st;
    return 0;
}

int64_t okd_dav_stream_read(okd_dav_stream *s, void *buf, size_t cap) {
    if (!s || cap == 0 || s->kind == STREAM_EMPTY) return 0;
    if (s->kind == STREAM_MEM) {
        size_t rem = s->mem_len - s->mem_pos;
        if (rem == 0) return 0;
        size_t take = cap < rem ? cap : rem;
        memcpy(buf, s->mem + s->mem_pos, take);
        s->mem_pos += take;
        return (int64_t)take;
    }
    if (s->tmp_rem == 0) return 0;
    size_t want = cap < s->tmp_rem ? cap : (size_t)s->tmp_rem;
    ssize_t n;
    do { n = read(s->tmp_fd, buf, want); } while (n < 0 && errno == EINTR);
    if (n <= 0) return -1;
    s->tmp_rem -= (uint64_t)n;
    return (int64_t)n;
}

void okd_dav_stream_close(okd_dav_stream *s) {
    if (!s) return;
    free(s->mem);
    if (s->tmp_fd >= 0) close(s->tmp_fd);
    free(s);
}

/* ---------------- write operations ---------------- */

int okd_dav_put(const char *state_dir, const char *dir_id, const char *rel_path,
                const char *input_path, int create_only, const char *attrs, char **json_out) {
    if (json_out) *json_out = NULL;
    okd_ctx c;
    int rc = open_rw(&c, state_dir);
    if (rc) return rc;
    if (op_put(&c, dir_id, rel_path, input_path, NULL, create_only ? 1 : 0,
               (attrs && *attrs) ? attrs : NULL) != 0) {
        rc = err_to_http_write(&c.err);
    } else {
        rc = wrap_out_json(&c, json_out);
    }
    close_ctx(&c);
    return rc;
}

int okd_dav_folder_create(const char *state_dir, const char *dir_id, const char *rel_path,
                          const char *attrs, char **json_out) {
    if (json_out) *json_out = NULL;
    okd_ctx c;
    int rc = open_rw(&c, state_dir);
    if (rc) return rc;
    if (op_folder_create(&c, dir_id, rel_path, (attrs && *attrs) ? attrs : NULL) != 0) {
        rc = err_to_http_write(&c.err);
    } else {
        rc = wrap_out_json(&c, json_out);
    }
    close_ctx(&c);
    return rc;
}

int okd_dav_delete(const char *state_dir, const char *dir_id, const char *rel_path,
                   int is_folder, char **json_out) {
    if (json_out) *json_out = NULL;
    okd_ctx c;
    int rc = open_rw(&c, state_dir);
    if (rc) return rc;
    int op_rc = is_folder ? op_folder_delete(&c, dir_id, rel_path)
                          : op_delete(&c, dir_id, rel_path);
    if (op_rc != 0) {
        rc = err_to_http_write(&c.err);
    } else {
        rc = wrap_out_json(&c, json_out);
    }
    close_ctx(&c);
    return rc;
}

int okd_dav_move(const char *state_dir, const char *dir_id, const char *src_rel,
                 const char *dst_rel, char **json_out) {
    if (json_out) *json_out = NULL;
    okd_ctx c;
    int rc = open_rw(&c, state_dir);
    if (rc) return rc;
    if (op_move(&c, dir_id, src_rel, dst_rel) != 0) {
        rc = err_to_http_write(&c.err);
    } else {
        rc = wrap_out_json(&c, json_out);
    }
    close_ctx(&c);
    return rc;
}

int okd_dav_setattrs(const char *state_dir, const char *dir_id, const char *rel_path,
                     int is_folder, const char *attrs, const char *guard, char **json_out) {
    if (json_out) *json_out = NULL;
    okd_ctx c;
    int rc = open_rw(&c, state_dir);
    if (rc) return rc;
    if (op_setattrs(&c, dir_id, rel_path, is_folder ? "folder" : "file",
                    attrs ? attrs : "", guard ? guard : "", NULL, NULL, NULL) != 0) {
        rc = err_to_http_write(&c.err);
    } else {
        rc = wrap_out_json(&c, json_out);
    }
    close_ctx(&c);
    return rc;
}

int okd_dav_trash_restore(const char *state_dir, const char *trash_id, const char *target_rel,
                          char **json_out) {
    if (json_out) *json_out = NULL;
    okd_ctx c;
    int rc = open_rw(&c, state_dir);
    if (rc) return rc;
    if (op_trash_restore(&c, trash_id, (target_rel && *target_rel) ? target_rel : NULL) != 0) {
        rc = err_to_http_write(&c.err);
    } else {
        rc = wrap_out_json(&c, json_out);
    }
    close_ctx(&c);
    return rc;
}
