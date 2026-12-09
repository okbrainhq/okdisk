/* Read-only snapshot of effective capacity for one live directory. */
#include "okd.h"
#include "capacity.h"
#include <errno.h>
#include <fcntl.h>
#include <inttypes.h>

#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#ifdef __APPLE__
#include <sys/mount.h>
#else
#include <sys/statvfs.h>
#endif
#include <unistd.h>

static int64_t smaller(int64_t a, int64_t b) { return a < b ? a : b; }
static int64_t left(int64_t a, int64_t b) { return a > b ? a - b : 0; }

/* Saturate before multiplying; rounding down later can only understate the capacity.
 * Stay within the exact signed integer range used by the CLI and the HTTP consumer. */
static int64_t bytes(uintmax_t blocks, uintmax_t unit) {
    if (!unit) return 0;
    return blocks > INT64_MAX / unit ? INT64_MAX : (int64_t)(blocks * unit);
}

static int64_t known(uint64_t n, uint64_t unit) {
    /* An unknown counter is not evidence of free blocks or inodes. */
    return n == UINT64_MAX ? 0 : bytes(n, unit);
}

okd_capacity capacity_from_counts(okd_space_counts v) {
    okd_capacity r;
    r.total_bytes = known(v.blocks, v.unit);
    r.free_bytes = smaller(r.total_bytes, known(v.bfree, v.unit));
    r.avail_bytes = smaller(r.free_bytes, known(v.bavail, v.unit));
    r.total_files = known(v.files, 1);
    r.free_files = smaller(r.total_files, known(v.ffree, 1));
    r.avail_files = smaller(r.free_files, known(v.favail, 1));
    return r;
}

static void limit(okd_capacity *a, okd_capacity b) {
    a->total_bytes = smaller(a->total_bytes, b.total_bytes);
    a->free_bytes = smaller(a->free_bytes, b.free_bytes);
    a->avail_bytes = smaller(a->avail_bytes, b.avail_bytes);
    a->total_files = smaller(a->total_files, b.total_files);
    a->free_files = smaller(a->free_files, b.free_files);
    a->avail_files = smaller(a->avail_files, b.avail_files);
}

okd_capacity capacity_estimate(const okd_space_sample *members, int count,
                               const okd_space_sample *state, const okd_space_sample *stage,
                               int64_t reserve, int64_t budget, int64_t scratch) {
    if (count < 1 || count > OKD_MAX_R) return (okd_capacity){0};
    okd_capacity r = {INT64_MAX, INT64_MAX, INT64_MAX, INT64_MAX, INT64_MAX, INT64_MAX};
    int writable = state->writable && stage->writable;
    int64_t stage_bytes = left(left(stage->cap.avail_bytes, reserve), scratch);
    int stage_inodes = stage->dev == state->dev ? 3 : 2; /* allow a catalog journal on a shared fs */
    for (int i = 0; i < count; i++) {
        okd_capacity g = members[i].cap;
        int copies = 0;
        for (int j = 0; j < count; j++) {
            if (members[j].dev != members[i].dev) continue;
            copies++;
            limit(&g, members[j].cap); /* a lower snapshot wins if free space moved */
        }
        writable = writable && members[i].writable;
        int shared = members[i].dev == stage->dev;
        /* Allow an object, its possible new hash bucket, and prepare + commit per replica. */
        int inodes = 4 * copies;
        int64_t avail_bytes = g.avail_bytes / copies;
        int64_t avail_inodes = g.avail_files;
        if (shared) {
            /* On the shared fs replicas and the upload body draw from the same
             * pool, after leaving room for the maximum PATCH scratch file. */
            avail_bytes = left(left(smaller(g.avail_bytes, stage->cap.avail_bytes), reserve), scratch) / (copies + 1);
            avail_inodes = left(smaller(avail_inodes, stage->cap.avail_files), 2);
        }
        if (members[i].dev == state->dev) avail_inodes = left(avail_inodes, 1);
        limit(&r, (okd_capacity){g.total_bytes / copies, g.free_bytes / copies, avail_bytes,
                                g.total_files / inodes, g.free_files / inodes, avail_inodes / inodes});
    }
    /* PATCH admission reserves its configured scratch bound plus the request body.
     * Physically, a PATCH can also need the body and the scratch file at once. */
    r.avail_bytes = smaller(r.avail_bytes, smaller(stage_bytes, left(budget, scratch)));
    if (!writable || !state->cap.avail_bytes || !state->cap.avail_files ||
        stage->cap.avail_files < stage_inodes || !r.avail_files || !r.avail_bytes)
        r.avail_bytes = r.avail_files = 0;
    return r;
}

int okd_sample_fd(int fd, okd_space_sample *s) {
    struct stat info;
    if (fd < 0 || fstat(fd, &info)) return -1;
#ifdef __APPLE__
    /* Darwin statvfs narrows filesystem counters to 32 bits. fstatfs uses
     * 64-bit counters and has just one free-inode count. */
    struct statfs v;
    if (fstatfs(fd, &v)) return -1;
    okd_space_counts raw = {v.f_bsize, v.f_blocks, v.f_bfree, v.f_bavail, v.f_files, v.f_ffree, v.f_ffree};
    int readonly = v.f_flags & MNT_RDONLY;
#else
    struct statvfs v;
    if (fstatvfs(fd, &v)) return -1;
#define COUNT(field, type) (v.field == (type)-1 ? UINT64_MAX : (uint64_t)v.field)
    okd_space_counts raw = {v.f_frsize ? v.f_frsize : v.f_bsize,
        COUNT(f_blocks, fsblkcnt_t), COUNT(f_bfree, fsblkcnt_t), COUNT(f_bavail, fsblkcnt_t),
        COUNT(f_files, fsfilcnt_t), COUNT(f_ffree, fsfilcnt_t), COUNT(f_favail, fsfilcnt_t)};
#undef COUNT
    int readonly = v.f_flag & ST_RDONLY;
#endif
    s->dev = info.st_dev;
    s->writable = !readonly && !faccessat(fd, ".", W_OK | X_OK, 0);
    s->cap = capacity_from_counts(raw);
    return 0;
}

static int sample_path(const char *path, okd_space_sample *s, int state) {
    int fd = open(path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    int rc = okd_sample_fd(fd, s);
    if (!rc && state && faccessat(fd, "okdisk.db", W_OK, 0)) s->writable = 0;
    if (!rc && !state) {
        /* The service's disk-reserve policy samples the parent (tmp root).
         * Do not claim capacity if uploads was mounted on a different fs. */
        int parent = openat(fd, "..", O_RDONLY | O_DIRECTORY | O_CLOEXEC);
        okd_space_sample tmp;
        if (okd_sample_fd(parent, &tmp) || tmp.dev != s->dev) s->writable = 0;
        else limit(&s->cap, tmp.cap);
        if (parent >= 0) close(parent);
    }
    if (fd >= 0) close(fd);
    return rc;
}

static void check_store_dir(int store, const char *path, int optional, okd_space_sample *s) {
    okd_space_sample d;
    int fd = openat(store, path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0 && optional && errno == ENOENT) return; /* prepare is created on first mutation */
    if (okd_sample_fd(fd, &d) || d.dev != s->dev) s->writable = 0;
    else {
        s->writable = s->writable && d.writable;
        limit(&s->cap, d.cap);
    }
    if (fd >= 0) close(fd);
}

static int nonnegative(const char *s, int64_t *n) {
    if (!*s || strspn(s, "0123456789") != strlen(s)) return -1;
    errno = 0;
    intmax_t i = strtoimax(s, NULL, 10);
    if (errno || i > INT64_MAX) return -1;
    *n = (int64_t)i;
    return 0;
}

int op_capacity(okd_ctx *c, const char *dir_id, const char *staging, const char *reserve_str,
                const char *budget_str, const char *scratch_str) {
    int64_t reserve, budget, scratch;
    if (nonnegative(reserve_str, &reserve) || nonnegative(budget_str, &budget) || nonnegative(scratch_str, &scratch))
        return okd_fail(&c->err, "invalid_argument", "invalid staging capacity inputs");
    okd_dir d;
    if (lookup_live_dir(c, dir_id, &d)) return -1;
    okd_capacity r = {0};
    okd_store *ms[OKD_MAX_R];
    if (d.nmembers != d.replicas || d.nmembers < 1 || d.nmembers > OKD_MAX_R ||
        strcmp(c->kind, "authoritative") || strcmp(d.state, "ok") || d.has_pending ||
        load_member_stores(c, d.members, d.nmembers, ms, 0, 1)) goto report;
    for (int i = 0; i < d.nmembers; i++)
        if (verify_member_fence(c, &d, ms[i], &c->err)) goto report;
    okd_proof pf;
    if (proof_dir(c, &d, PROOF_WRITE, &pf)) goto report;

    okd_space_sample state = {0}, stage = {0}, members[OKD_MAX_R];
    if (sample_path(c->state_dir, &state, 1)) state = (okd_space_sample){0};
    if (sample_path(staging, &stage, 0)) stage = (okd_space_sample){0};
    char dir[80], commits[80], prepare[80];
    snprintf(dir, sizeof(dir), "dirs/%s", d.id);
    snprintf(commits, sizeof(commits), "dirs/%s/commits", d.id);
    snprintf(prepare, sizeof(prepare), "dirs/%s/prepare", d.id);
    for (int i = 0; i < d.nmembers; i++) {
        int fd = ms[i]->fd;
        if (okd_sample_fd(fd, &members[i])) goto report;
        check_store_dir(fd, "tmp", 0, &members[i]);
        check_store_dir(fd, "objects", 0, &members[i]);
        check_store_dir(fd, dir, 0, &members[i]);
        check_store_dir(fd, commits, 0, &members[i]);
        check_store_dir(fd, prepare, 1, &members[i]);
    }
    r = capacity_estimate(members, d.nmembers, &state, &stage, reserve, budget, scratch);
report:
    memset(&c->err, 0, sizeof(c->err));
    jw_int(&c->out, "total_bytes", r.total_bytes);
    jw_int(&c->out, "free_bytes", r.free_bytes);
    jw_int(&c->out, "available_bytes", r.avail_bytes);
    jw_int(&c->out, "total_files", r.total_files);
    jw_int(&c->out, "free_files", r.free_files);
    jw_int(&c->out, "available_files", r.avail_files);
    return 0;
}

static int query_pair_i64(okd_ctx *c, const char *sql, const char *bind1, long long *a, long long *b) {
    sqlite3_stmt *st = db_prep(c, sql);
    if (!st) return -1;
    if (bind1) sqlite3_bind_text(st, 1, bind1, -1, SQLITE_TRANSIENT);
    int row = db_row(c, st, "insights");
    if (row == 1) {
        *a = sqlite3_column_int64(st, 0);
        if (b) *b = sqlite3_column_int64(st, 1);
    }
    sqlite3_finalize(st);
    return row == 1 ? 0 : -1;
}

static long long sat_add(long long a, long long b) {
    if (b > 0 && a > INT64_MAX - b) return INT64_MAX;
    return a + b;
}

static long long sat_mul(long long a, long long b) {
    if (a <= 0 || b <= 0) return 0;
    return a > INT64_MAX / b ? INT64_MAX : a * b;
}

/* Read-only storage insights: per-store capacity & directory footprint, per-dir sizes, top items & largest files. */
int op_insights(okd_ctx *c) {
    jw_bool(&c->out, "initialized", 1);
    jw_str(&c->out, "catalog_id", c->catalog_id);
    jw_str(&c->out, "kind", c->kind);

    int stores_online_total = 0;
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (s->path) store_open(s, c->catalog_id, 1);
        else snprintf(s->reason, sizeof s->reason, "path_unknown");
        if (s->online) stores_online_total++;
    }

    jw_arr(&c->out, "stores");
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "id", s->id);
        jw_str(&c->out, "path", s->path);
        jw_bool(&c->out, "online", s->online);
        if (!s->online) jw_str(&c->out, "reason", s->reason);
        int shared = 0;
        for (int k = 0; k < c->nstores; k++)
            if (k != i && c->stores[k].online && s->online && c->stores[k].cur_dev == s->cur_dev) shared = 1;
        jw_bool(&c->out, "shares_filesystem", shared);
        if (s->online) {
            jw_int(&c->out, "fs_dev", s->cur_dev);
            okd_space_sample sp = {0};
            if (okd_sample_fd(s->fd, &sp) == 0) {
                long long used = sp.cap.total_bytes > sp.cap.free_bytes ? sp.cap.total_bytes - sp.cap.free_bytes : 0;
                jw_bool(&c->out, "writable", sp.writable);
                jw_int(&c->out, "total_bytes", sp.cap.total_bytes);
                jw_int(&c->out, "used_bytes", used);
                jw_int(&c->out, "free_bytes", sp.cap.free_bytes);
                jw_int(&c->out, "available_bytes", sp.cap.avail_bytes);
            }
        }

        sqlite3_stmt *sd = db_prep(c,
            "SELECT d.dir_id, d.name, d.replicas,"
            " CASE WHEN p.dir_id IS NOT NULL THEN 'in_doubt' ELSE d.state END,"
            " COALESCE(SUM(e.size), 0) AS bytes,"
            " COUNT(e.path) AS files"
            " FROM members m"
            " JOIN dirs d ON d.dir_id = m.dir_id"
            " LEFT JOIN pending p ON p.dir_id = d.dir_id"
            " LEFT JOIN entries e ON e.dir_id = d.dir_id AND e.deleted = 0"
            " WHERE m.store_id = ? AND d.trash_id = ''"
            " GROUP BY d.dir_id"
            " ORDER BY bytes DESC, d.name ASC");
        if (!sd) return -1;
        sqlite3_bind_text(sd, 1, s->id, -1, SQLITE_TRANSIENT);
        long long s_live_bytes = 0, s_files = 0, s_dirs = 0;
        jw_arr(&c->out, "dirs");
        int row;
        while ((row = db_row(c, sd, "store dirs")) == 1) {
            long long bytes = sqlite3_column_int64(sd, 4);
            long long files = sqlite3_column_int64(sd, 5);
            s_live_bytes = sat_add(s_live_bytes, bytes);
            s_files = sat_add(s_files, files);
            s_dirs++;
            jw_obj(&c->out, NULL);
            jw_str(&c->out, "id", (const char *)sqlite3_column_text(sd, 0));
            jw_str(&c->out, "name", (const char *)sqlite3_column_text(sd, 1));
            jw_int(&c->out, "replicas", sqlite3_column_int64(sd, 2));
            jw_str(&c->out, "state", (const char *)sqlite3_column_text(sd, 3));
            jw_int(&c->out, "size_bytes", bytes);
            jw_int(&c->out, "file_count", files);
            jw_end_obj(&c->out);
        }
        sqlite3_finalize(sd);
        jw_end_arr(&c->out);
        if (row < 0) return -1;

        long long s_unique = 0;
        if (query_pair_i64(c,
                "SELECT COALESCE(SUM(size), 0) FROM ("
                " SELECT DISTINCT e.object, e.size"
                " FROM entries e"
                " JOIN members m ON m.dir_id = e.dir_id"
                " JOIN dirs d ON d.dir_id = e.dir_id"
                " WHERE m.store_id = ? AND d.trash_id = '' AND e.deleted = 0)",
                s->id, &s_unique, NULL))
            return -1;

        long long s_trash_bytes = 0, s_trash_files = 0;
        long long s_bdir_bytes = 0, s_bdir_files = 0;
        if (query_pair_i64(c,
                "SELECT COALESCE(SUM(t.size), 0), COUNT(t.path)"
                " FROM members m"
                " JOIN dirs d ON d.dir_id = m.dir_id"
                " JOIN trash t ON t.dir_id = m.dir_id"
                " WHERE m.store_id = ? AND t.kind = 'file' AND d.trash_id != '" OKD_PURGED_DIR "'",
                s->id, &s_trash_bytes, &s_trash_files))
            return -1;
        if (query_pair_i64(c,
                "SELECT COALESCE(SUM(e.size), 0), COUNT(e.path)"
                " FROM members m"
                " JOIN dirs d ON d.dir_id = m.dir_id"
                " JOIN entries e ON e.dir_id = d.dir_id"
                " WHERE m.store_id = ? AND e.deleted = 0"
                " AND d.trash_id != '' AND d.trash_id != '" OKD_PURGED_DIR "'",
                s->id, &s_bdir_bytes, &s_bdir_files))
            return -1;

        jw_int(&c->out, "dir_count", s_dirs);
        jw_int(&c->out, "live_bytes", s_live_bytes);
        jw_int(&c->out, "unique_live_bytes", s_unique);
        jw_int(&c->out, "file_count", s_files);
        jw_int(&c->out, "trash_bytes", sat_add(s_trash_bytes, s_bdir_bytes));
        jw_int(&c->out, "trash_file_count", sat_add(s_trash_files, s_bdir_files));
        jw_end_obj(&c->out);
    }
    jw_end_arr(&c->out);

    long long total_live_bytes = 0, total_replicated_bytes = 0, total_live_files = 0, dir_count = 0;
    sqlite3_stmt *dq = db_prep(c,
        "SELECT d.dir_id, d.name, d.replicas,"
        " CASE WHEN p.dir_id IS NOT NULL THEN 'in_doubt' ELSE d.state END,"
        " COALESCE(SUM(e.size), 0) AS bytes,"
        " COUNT(e.path) AS files"
        " FROM dirs d"
        " LEFT JOIN pending p ON p.dir_id = d.dir_id"
        " LEFT JOIN entries e ON e.dir_id = d.dir_id AND e.deleted = 0"
        " WHERE d.trash_id = ''"
        " GROUP BY d.dir_id"
        " ORDER BY bytes DESC, d.name ASC");
    if (!dq) return -1;
    jw_arr(&c->out, "dirs");
    int drow;
    while ((drow = db_row(c, dq, "dirs")) == 1) {
        const char *did = (const char *)sqlite3_column_text(dq, 0);
        const char *dname = (const char *)sqlite3_column_text(dq, 1);
        long long reps = sqlite3_column_int64(dq, 2);
        const char *dstate = (const char *)sqlite3_column_text(dq, 3);
        long long dbytes = sqlite3_column_int64(dq, 4);
        long long dfiles = sqlite3_column_int64(dq, 5);
        long long rep_bytes = sat_mul(dbytes, reps);
        total_live_bytes = sat_add(total_live_bytes, dbytes);
        total_replicated_bytes = sat_add(total_replicated_bytes, rep_bytes);
        total_live_files = sat_add(total_live_files, dfiles);
        dir_count++;

        jw_obj(&c->out, NULL);
        jw_str(&c->out, "id", did);
        jw_str(&c->out, "name", dname);
        jw_int(&c->out, "replicas", reps);
        jw_str(&c->out, "state", dstate);
        jw_int(&c->out, "size_bytes", dbytes);
        jw_int(&c->out, "replicated_bytes", rep_bytes);
        jw_int(&c->out, "file_count", dfiles);

        sqlite3_stmt *mq = db_prep(c, "SELECT store_id FROM members WHERE dir_id=? ORDER BY pos");
        if (!mq) { sqlite3_finalize(dq); return -1; }
        sqlite3_bind_text(mq, 1, did, -1, SQLITE_TRANSIENT);
        jw_arr(&c->out, "stores");
        int online = 0, mrow;
        while ((mrow = db_row(c, mq, "members")) == 1) {
            const char *sid = (const char *)sqlite3_column_text(mq, 0);
            jw_str(&c->out, NULL, sid);
            okd_store *st = ctx_store(c, sid);
            if (st && st->online) online++;
        }
        sqlite3_finalize(mq);
        jw_end_arr(&c->out);
        if (mrow < 0) { sqlite3_finalize(dq); return -1; }
        jw_int(&c->out, "stores_online", online);

        long long tbytes = 0, tfiles = 0;
        if (query_pair_i64(c, "SELECT COALESCE(SUM(size), 0), COUNT(*) FROM trash WHERE dir_id=? AND kind='file'",
                           did, &tbytes, &tfiles)) {
            sqlite3_finalize(dq);
            return -1;
        }
        jw_int(&c->out, "trash_bytes", tbytes);
        jw_int(&c->out, "trash_file_count", tfiles);

        sqlite3_stmt *eq = db_prep(c,
            "SELECT"
            " CASE WHEN instr(path, '/') > 0 THEN substr(path, 1, instr(path, '/') - 1) ELSE path END AS top_name,"
            " CASE WHEN instr(path, '/') > 0 THEN 'folder' ELSE 'file' END AS kind,"
            " COALESCE(SUM(size), 0) AS bytes,"
            " COUNT(*) AS files"
            " FROM entries"
            " WHERE dir_id = ? AND deleted = 0"
            " GROUP BY top_name, kind"
            " ORDER BY bytes DESC, top_name ASC"
            " LIMIT 12");
        if (!eq) { sqlite3_finalize(dq); return -1; }
        sqlite3_bind_text(eq, 1, did, -1, SQLITE_TRANSIENT);
        jw_arr(&c->out, "top_entries");
        int erow;
        while ((erow = db_row(c, eq, "top_entries")) == 1) {
            jw_obj(&c->out, NULL);
            jw_str(&c->out, "name", (const char *)sqlite3_column_text(eq, 0));
            jw_str(&c->out, "kind", (const char *)sqlite3_column_text(eq, 1));
            jw_int(&c->out, "size_bytes", sqlite3_column_int64(eq, 2));
            jw_int(&c->out, "file_count", sqlite3_column_int64(eq, 3));
            jw_end_obj(&c->out);
        }
        sqlite3_finalize(eq);
        jw_end_arr(&c->out);
        if (erow < 0) { sqlite3_finalize(dq); return -1; }

        sqlite3_stmt *fq = db_prep(c,
            "SELECT path, size FROM entries WHERE dir_id = ? AND deleted = 0 ORDER BY size DESC, path ASC LIMIT 10");
        if (!fq) { sqlite3_finalize(dq); return -1; }
        sqlite3_bind_text(fq, 1, did, -1, SQLITE_TRANSIENT);
        jw_arr(&c->out, "largest_files");
        int frow;
        while ((frow = db_row(c, fq, "dir largest_files")) == 1) {
            jw_obj(&c->out, NULL);
            jw_str(&c->out, "path", (const char *)sqlite3_column_text(fq, 0));
            jw_int(&c->out, "size_bytes", sqlite3_column_int64(fq, 1));
            jw_end_obj(&c->out);
        }
        sqlite3_finalize(fq);
        jw_end_arr(&c->out);
        if (frow < 0) { sqlite3_finalize(dq); return -1; }

        jw_end_obj(&c->out);
    }
    sqlite3_finalize(dq);
    jw_end_arr(&c->out);
    if (drow < 0) return -1;

    sqlite3_stmt *gq = db_prep(c,
        "SELECT e.dir_id, d.name, e.path, e.size"
        " FROM entries e"
        " JOIN dirs d ON d.dir_id = e.dir_id"
        " WHERE e.deleted = 0 AND d.trash_id = ''"
        " ORDER BY e.size DESC, d.name ASC, e.path ASC"
        " LIMIT 20");
    if (!gq) return -1;
    jw_arr(&c->out, "largest_files");
    int grow;
    while ((grow = db_row(c, gq, "largest_files")) == 1) {
        jw_obj(&c->out, NULL);
        jw_str(&c->out, "dir_id", (const char *)sqlite3_column_text(gq, 0));
        jw_str(&c->out, "dir_name", (const char *)sqlite3_column_text(gq, 1));
        jw_str(&c->out, "path", (const char *)sqlite3_column_text(gq, 2));
        jw_int(&c->out, "size_bytes", sqlite3_column_int64(gq, 3));
        jw_end_obj(&c->out);
    }
    sqlite3_finalize(gq);
    jw_end_arr(&c->out);
    if (grow < 0) return -1;

    long long tr_bytes = 0, tr_files = 0, bd_bytes = 0, bd_files = 0;
    if (query_pair_i64(c,
            "SELECT COALESCE(SUM(t.size), 0), COUNT(t.path)"
            " FROM trash t JOIN dirs d ON d.dir_id = t.dir_id"
            " WHERE t.kind = 'file' AND d.trash_id != '" OKD_PURGED_DIR "'",
            NULL, &tr_bytes, &tr_files))
        return -1;
    if (query_pair_i64(c,
            "SELECT COALESCE(SUM(e.size), 0), COUNT(e.path)"
            " FROM entries e JOIN dirs d ON d.dir_id = e.dir_id"
            " WHERE e.deleted = 0 AND d.trash_id != '' AND d.trash_id != '" OKD_PURGED_DIR "'",
            NULL, &bd_bytes, &bd_files))
        return -1;

    jw_obj(&c->out, "summary");
    jw_int(&c->out, "total_live_bytes", total_live_bytes);
    jw_int(&c->out, "total_replicated_bytes", total_replicated_bytes);
    jw_int(&c->out, "total_live_files", total_live_files);
    jw_int(&c->out, "total_trash_bytes", sat_add(tr_bytes, bd_bytes));
    jw_int(&c->out, "total_trash_files", sat_add(tr_files, bd_files));
    jw_int(&c->out, "dir_count", dir_count);
    jw_int(&c->out, "store_count", c->nstores);
    jw_int(&c->out, "stores_online", stores_online_total);
    jw_end_obj(&c->out);
    return 0;
}
