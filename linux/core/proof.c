/* proof.c - prove that the catalog index agrees with the verified on-store history.
 *
 * The SQLite index (STATE/okdisk.db) is authoritative for "which generation is current", but it
 * has no page checksums: a lost write, a zeroed sector or a restored older copy can make it
 * silently disagree with the commit chains on the stores. Everything that answers "this is the
 * current content", "this file does not exist" or "this object is garbage" therefore checks two
 * things here first:
 *
 *  1. currency (the read fence): no reachable member holds a generation beyond the catalog head
 *     (other than the catalog's own in-doubt decision), and at least one reachable member holds
 *     exactly the head record. A newer generation means the catalog is behind: refuse.
 *  2. agreement: the index rows of the directory (head row, members, entries incl. tombstones,
 *     idempotency rows, retirements) equal the rows obtained by folding the hash-verified chain
 *     (1..head, anchored at the catalog's head hash) into an empty in-memory index with the very
 *     same db_apply_record(). Any difference is "corrupt".
 *
 * Agreement is summarised as a digest: the head row, the ordered member rows, and for entries,
 * idempotency and retirement rows a count plus a 256-bit multiset sum of per-row SHA-256 digests
 * (so the digest of the next head can be derived from a verified one in O(1) after a put/delete).
 * Digests derived from a verified replay are cached in STATE/proof/<dir_id>, keyed by the head
 * hash. The cache is advisory: it is self-checksummed, a miss or mismatch falls back to a replay,
 * and it only ever lets an index *pass* when the index rows hash to exactly what the verified
 * history produced for that very head hash.
 */
#include "okd.h"
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

static const char *Q_HEAD = "SELECT head_gen, head_hash, epoch, replicas FROM dirs WHERE dir_id=?";
static const char *Q_MEMBERS = "SELECT pos, store_id FROM members WHERE dir_id=? ORDER BY pos";
static const char *Q_SET[OKD_NSET] = {
    "SELECT path, generation, object, size, deleted, attrs FROM entries WHERE dir_id=?",
    "SELECT key, generation, txid, op, path, object, size FROM idem WHERE dir_id=?",
    "SELECT store_id, epoch, generation FROM retired WHERE dir_id=?",
    "SELECT path, generation, attrs FROM folders WHERE dir_id=?",
    "SELECT trash_id, kind, path, generation, object, size, attrs FROM trash WHERE dir_id=?",
    "SELECT trash_id, kind, path, generation, time FROM trash_items WHERE dir_id=?",
    "SELECT name, trash_id, trashed_gen, trashed_at FROM dirs WHERE dir_id=?",
};
static const char *Q_SET_SORTED[OKD_NSET] = {
    "SELECT path, generation, object, size, deleted, attrs FROM entries WHERE dir_id=? ORDER BY path",
    "SELECT key, generation, txid, op, path, object, size FROM idem WHERE dir_id=? ORDER BY key",
    "SELECT store_id, epoch, generation FROM retired WHERE dir_id=? ORDER BY store_id, epoch",
    "SELECT path, generation, attrs FROM folders WHERE dir_id=? ORDER BY path",
    "SELECT trash_id, kind, path, generation, object, size, attrs FROM trash WHERE dir_id=? ORDER BY trash_id, kind, path",
    "SELECT trash_id, kind, path, generation, time FROM trash_items WHERE dir_id=? ORDER BY trash_id",
    "SELECT name, trash_id, trashed_gen, trashed_at FROM dirs WHERE dir_id=?",
};
static const char *SET_TAG[OKD_NSET] = {"E", "I", "R", "F", "T", "B", "N"};
static const char *SET_NAME[OKD_NSET] = {"entries", "idem", "retired", "folders", "trash", "trash_items", "dirs"};
/* key columns per set for the row-level diff */
static const int SET_KEYS[OKD_NSET] = {1, 1, 2, 1, 3, 1, 0};

/* ---------------- canonical rows and 256-bit multiset sums ---------------- */

/* type-tagged, length-delimited canonical form of the current row of st */
static void canon_row(sqlite3_stmt *st, const char *tag, okd_buf *b) {
    buf_reset(b);
    buf_puts(b, tag);
    int n = sqlite3_column_count(st);
    for (int i = 0; i < n; i++) {
        switch (sqlite3_column_type(st, i)) {
        case SQLITE_INTEGER: buf_printf(b, "|i%lld", (long long)sqlite3_column_int64(st, i)); break;
        case SQLITE_FLOAT: buf_printf(b, "|f%.17g", sqlite3_column_double(st, i)); break;
        case SQLITE_NULL: buf_puts(b, "|n"); break;
        case SQLITE_BLOB: {
            int len = sqlite3_column_bytes(st, i);
            buf_printf(b, "|b%d:", len);
            buf_put(b, sqlite3_column_blob(st, i), (size_t)len);
            break;
        }
        default: {
            const unsigned char *t = sqlite3_column_text(st, i);
            int len = sqlite3_column_bytes(st, i);
            buf_printf(b, "|t%d:", len);
            if (t) buf_put(b, t, (size_t)len);
        }
        }
    }
}

static void hex_to_limbs(const char hex[OKD_SHA_HEX + 1], unsigned long long w[4]) {
    for (int i = 0; i < 4; i++) {
        unsigned long long v = 0;
        for (int k = 0; k < 16; k++) {
            char ch = hex[i * 16 + k];
            v = (v << 4) | (unsigned long long)(ch >= 'a' ? ch - 'a' + 10 : ch - '0');
        }
        w[3 - i] = v; /* w[0] least significant */
    }
}

static void sum_add(unsigned long long s[4], const unsigned long long x[4], int subtract) {
    unsigned long long y[4];
    if (subtract) { /* two's complement: s - x = s + ~x + 1 */
        unsigned long long carry = 1;
        for (int i = 0; i < 4; i++) {
            unsigned long long v = ~x[i];
            y[i] = v + carry;
            carry = carry && y[i] == 0;
        }
    } else {
        memcpy(y, x, sizeof y);
    }
    unsigned long long carry = 0;
    for (int i = 0; i < 4; i++) {
        unsigned long long a = s[i], r = a + y[i];
        unsigned long long c1 = r < a;
        unsigned long long r2 = r + carry;
        unsigned long long c2 = r2 < r;
        s[i] = r2;
        carry = c1 | c2;
    }
}

static void row_digest(sqlite3_stmt *st, const char *tag, okd_buf *b, unsigned long long w[4]) {
    char h[OKD_SHA_HEX + 1];
    canon_row(st, tag, b);
    sha_hex(b->p, b->len, h);
    hex_to_limbs(h, w);
}

/* ---------------- digest of one directory's index rows ---------------- */

static sqlite3_stmt *prep(sqlite3 *db, const char *sql, const char *dir_id, okd_err *e) {
    sqlite3_stmt *st = NULL;
    int prc = sqlite3_prepare_v2(db, sql, -1, &st, NULL);
    if (prc != SQLITE_OK) {
        db_fail(e, db, prc, "catalog index unreadable", NULL);
        sqlite3_finalize(st);
        return NULL;
    }
    if (dir_id) sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    return st;
}

int proof_db_sum(sqlite3 *db, const char *dir_id, okd_dirsum *out, okd_err *e) {
    memset(out, 0, sizeof *out);
    snprintf(out->dir_id, sizeof out->dir_id, "%s", dir_id);
    okd_buf b;
    buf_init(&b);
    int rc = -1, step;
    sqlite3_stmt *st = prep(db, Q_HEAD, dir_id, e);
    if (!st) goto out;
    step = sqlite3_step(st);
    if (step != SQLITE_ROW) {
        sqlite3_finalize(st);
        if (step == SQLITE_DONE) okd_fail(e, "corrupt", "catalog index has no head row for directory %s", dir_id);
        else db_fail(e, db, step, "catalog index unreadable", "dirs"); /* EIO is io_error, not corrupt */
        goto out;
    }
    out->head_gen = sqlite3_column_int64(st, 0);
    const unsigned char *hh = sqlite3_column_text(st, 1);
    snprintf(out->head_hash, sizeof out->head_hash, "%s", hh ? (const char *)hh : "");
    canon_row(st, "H", &b);
    sha_hex(b.p, b.len, out->head_row);
    step = sqlite3_step(st);
    sqlite3_finalize(st);
    if (step == SQLITE_ROW) { okd_fail(e, "corrupt", "catalog index has duplicate head rows for %s", dir_id); goto out; }
    if (step != SQLITE_DONE) { db_fail(e, db, step, "catalog index unreadable", "dirs"); goto out; }

    st = prep(db, Q_MEMBERS, dir_id, e);
    if (!st) goto out;
    okd_sha ms;
    sha_init(&ms);
    while ((step = sqlite3_step(st)) == SQLITE_ROW) {
        canon_row(st, "M", &b);
        char h[OKD_SHA_HEX + 1];
        sha_hex(b.p, b.len, h);
        sha_update(&ms, h, OKD_SHA_HEX);
    }
    sqlite3_finalize(st);
    if (step != SQLITE_DONE) { db_fail(e, db, step, "catalog index unreadable", "members"); goto out; }
    sha_final_hex(&ms, out->members);

    for (int k = 0; k < OKD_NSET; k++) {
        st = prep(db, Q_SET[k], dir_id, e);
        if (!st) goto out;
        while ((step = sqlite3_step(st)) == SQLITE_ROW) {
            unsigned long long w[4];
            row_digest(st, SET_TAG[k], &b, w);
            sum_add(out->s[k], w, 0);
            out->n[k]++;
        }
        sqlite3_finalize(st);
        if (step != SQLITE_DONE) {
            db_fail(e, db, step, "catalog index unreadable", SET_NAME[k]);
            goto out;
        }
    }
    rc = 0;
out:
    buf_free(&b);
    return rc;
}

int proof_sum_equal(const okd_dirsum *a, const okd_dirsum *b) {
    if (strcmp(a->dir_id, b->dir_id) || a->head_gen != b->head_gen || strcmp(a->head_hash, b->head_hash) ||
        strcmp(a->head_row, b->head_row) || strcmp(a->members, b->members))
        return 0;
    for (int k = 0; k < OKD_NSET; k++)
        if (a->n[k] != b->n[k] || memcmp(a->s[k], b->s[k], sizeof a->s[k])) return 0;
    return 1;
}

/* ---------------- replay: fold the verified chain into an empty in-memory index ---------------- */

int proof_fold(okd_record *chain, long long n, sqlite3 **mem, okd_err *e) {
    *mem = NULL;
    okd_ctx m;
    memset(&m, 0, sizeof m);
    m.lock_fd = -1;
    if (sqlite3_open(":memory:", &m.db) != SQLITE_OK || db_schema_create(m.db, e)) {
        if (m.db) sqlite3_close(m.db);
        return okd_fail(e, "internal", "cannot create the replay index");
    }
    db_exec(&m, "BEGIN");
    for (long long g = 1; g <= n; g++)
        if (db_apply_record(&m, &chain[g - 1])) {
            okd_fail(e, "corrupt", "verified history does not fold at generation %lld: %s", g, m.err.msg);
            sqlite3_close(m.db);
            return -1;
        }
    db_exec(&m, "COMMIT");
    *mem = m.db;
    return 0;
}

/* dirs.trash_id of dir_id ("" when there is no row); -1 on a read error */
static int bin_id(sqlite3 *db, const char *dir_id, char out[OKD_ID_HEX + 1], okd_err *e) {
    out[0] = 0;
    sqlite3_stmt *st = prep(db, "SELECT trash_id FROM dirs WHERE dir_id=?", dir_id, e);
    if (!st) return -1;
    int step = sqlite3_step(st);
    if (step == SQLITE_ROW) snprintf(out, OKD_ID_HEX + 1, "%s", (const char *)sqlite3_column_text(st, 0));
    sqlite3_finalize(st);
    return step == SQLITE_ROW || step == SQLITE_DONE ? 0 : db_fail(e, db, step, "catalog index unreadable", "dirs");
}

/* 1 if db holds any detached_purge receipt (whole-dir or item) for dir_id, 0 none, -1 read error */
static int has_detached_receipt(sqlite3 *db, const char *dir_id, okd_err *e) {
    sqlite3_stmt *st = prep(db, "SELECT EXISTS(SELECT 1 FROM meta WHERE " OKD_DETACHED_ANY ")", dir_id, e);
    if (!st) return -1;
    int step = sqlite3_step(st);
    int res = step == SQLITE_ROW ? sqlite3_column_int(st, 0) : -1;
    sqlite3_finalize(st);
    if (res < 0) return db_fail(e, db, step, "catalog index unreadable", "meta");
    return res ? 1 : 0;
}

/* The whole-directory half of proof_apply_detached. The receipt is the digest of the index as the
 * purge left it, so it vouches for these very rows at this very head: any other row is corrupt. */
static int apply_detached_dir(sqlite3 *db, const char *dir_id, sqlite3 *mem, const char *have, const char *was,
                              int *applied, okd_err *e) {
    sqlite3_stmt *st = prep(db, "SELECT EXISTS(SELECT 1 FROM meta WHERE " OKD_DETACHED_DIR ")", dir_id, e);
    if (!st) return -1;
    int step = sqlite3_step(st);
    int present = step == SQLITE_ROW ? sqlite3_column_int(st, 0) : -1;
    sqlite3_finalize(st);
    if (present < 0) return db_fail(e, db, step, "catalog index unreadable", "meta");
    if (!present) return 0; /* no whole-dir receipt: any difference stays visible */
    okd_ctx live = {0}, m = {0};
    live.lock_fd = m.lock_fd = -1;
    live.db = db;
    m.db = mem;
    okd_dirsum sum;
    if (proof_db_sum(db, dir_id, &sum, e)) return -1;
    int rc = proof_check_detached_receipt(&live, dir_id, &sum);
    if (rc < 0) { *e = live.err; return -1; }
    if (rc == 0) return 0;
    if (strcmp(have, OKD_PURGED_DIR))
        return okd_fail(e, "corrupt", "detached purge receipt exists for directory %s which is not purged", dir_id);
    if (!was[0])
        return okd_fail(e, "corrupt", "detached purge receipt of directory %s does not match a binned directory in its verified history",
                        dir_id);
    if (!strcmp(was, OKD_PURGED_DIR)) return 0; /* already purged in history (e.g. zero-member receipt) */
    if (db_purge_dir_rows(&m, dir_id, was, 0)) { *e = m.err; return -1; }
    if (applied) (*applied)++;
    return 0;
}

int proof_apply_detached(sqlite3 *db, const char *dir_id, sqlite3 *mem, int *applied, okd_err *e) {
    if (applied) *applied = 0;
    char have[OKD_ID_HEX + 1], was[OKD_ID_HEX + 1];
    if (bin_id(db, dir_id, have, e) || bin_id(mem, dir_id, was, e)) return -1;
    if (apply_detached_dir(db, dir_id, mem, have, was, applied, e)) return -1;
    sqlite3_stmt *st = prep(db, "SELECT key, value FROM meta WHERE " OKD_DETACHED_ITEMS, dir_id, e);
    if (!st) return -1;
    int rc = 0, step;
    size_t prefix_len = strlen(OKD_DETACHED_PREFIX) + strlen(dir_id) + 1;
    while ((step = sqlite3_step(st)) == SQLITE_ROW) {
        const char *key = (const char *)sqlite3_column_text(st, 0);
        const char *val = (const char *)sqlite3_column_text(st, 1);
        if (have[0] || was[0]) {
            rc = okd_fail(e, "corrupt", "bin item purge receipt exists for non-live directory %s", dir_id);
            break;
        }
        if (!key || strlen(key) != prefix_len + OKD_ID_HEX || !is_hex_id(key + prefix_len, OKD_ID_HEX) || !val || !*val) {
            rc = okd_fail(e, "corrupt", "malformed purge receipt for directory %s", dir_id);
            break;
        }
        const char *id = key + prefix_len;
        sqlite3_stmt *q = prep(mem, "DELETE FROM trash_items WHERE dir_id=?1 AND trash_id=?2 AND CAST(generation AS TEXT)=?3",
                               dir_id, e);
        if (!q) { rc = -1; break; }
        sqlite3_bind_text(q, 2, id, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(q, 3, val, -1, SQLITE_TRANSIENT);
        int dr = sqlite3_step(q);
        sqlite3_finalize(q);
        if (dr != SQLITE_DONE) { rc = db_fail(e, mem, dr, "apply purge receipt", dir_id); break; }
        if (sqlite3_changes(mem) != 1) {
            rc = okd_fail(e, "corrupt", "purge receipt of directory %s does not match a bin item of its verified history",
                          dir_id);
            break;
        }
        q = prep(mem, "DELETE FROM trash WHERE dir_id=?1 AND trash_id=?2", dir_id, e);
        if (!q) { rc = -1; break; }
        sqlite3_bind_text(q, 2, id, -1, SQLITE_TRANSIENT);
        dr = sqlite3_step(q);
        sqlite3_finalize(q);
        if (dr != SQLITE_DONE) { rc = db_fail(e, mem, dr, "apply purge receipt", dir_id); break; }
        if (applied) (*applied)++;
    }
    if (!rc && step != SQLITE_DONE) rc = db_fail(e, db, step, "read purge receipts", dir_id);
    sqlite3_finalize(st);
    return rc;
}

/* ---------------- cache (STATE/proof/<dir_id>) ---------------- */

static void cache_line(const okd_dirsum *s, okd_buf *b) {
    buf_reset(b);
    buf_printf(b, "okdisk-proof-v3 %s %lld %s %s %s", s->dir_id, s->head_gen, s->head_hash, s->head_row, s->members);
    for (int k = 0; k < OKD_NSET; k++)
        buf_printf(b, " %lld %016llx%016llx%016llx%016llx", s->n[k], s->s[k][3], s->s[k][2], s->s[k][1], s->s[k][0]);
}

/* Stored in the same catalog transaction as the last unregister, not the advisory cache. */
int proof_record_detached_purge(okd_ctx *c, const okd_dirsum *sum) {
    char key[64];
    snprintf(key, sizeof key, "detached_purge/%s", sum->dir_id);
    sqlite3_stmt *st = db_prep(c, "INSERT OR REPLACE INTO meta(key,value) VALUES(?,?)");
    if (!st) return -1;
    okd_buf b;
    buf_init(&b);
    cache_line(sum, &b);
    int rc = sqlite3_bind_text(st, 1, key, -1, SQLITE_STATIC);
    if (rc == SQLITE_OK) rc = sqlite3_bind_text(st, 2, buf_cstr(&b), -1, SQLITE_STATIC);
    if (rc == SQLITE_OK) rc = sqlite3_step(st);
    if (rc != SQLITE_DONE) db_fail(&c->err, c->db, rc, "record detached purge", sum->dir_id);
    sqlite3_finalize(st);
    buf_free(&b);
    return rc == SQLITE_DONE ? 0 : -1;
}

static int proof_dirfd(okd_ctx *c, int create) {
    if (!c->state_dir) return -1;
    int sfd = open(c->state_dir, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (sfd < 0) return -1;
    if (create && mkdirat(sfd, "proof", 0700) != 0 && errno != EEXIST) { close(sfd); return -1; }
    int fd = openat(sfd, "proof", O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    close(sfd);
    return fd;
}

/* 1 hit (same directory and head hash, checksum valid), 0 miss */
static int cache_load(okd_ctx *c, const char *dir_id, const char *head_hash, okd_dirsum *out) {
    int dfd = proof_dirfd(c, 0);
    if (dfd < 0) return 0;
    okd_buf b;
    buf_init(&b);
    okd_err e = {{0}, {0}};
    int rc = read_file_at(dfd, dir_id, 4096, &b, &e);
    close(dfd);
    if (rc != 1 || b.len < 80) { buf_free(&b); return 0; }
    char *text = (char *)buf_cstr(&b);
    char *nl = strchr(text, '\n');
    if (nl) *nl = 0;
    char *chk = strrchr(text, ' ');
    if (!chk || strlen(chk + 1) != OKD_SHA_HEX) { buf_free(&b); return 0; }
    *chk = 0;
    char want[OKD_SHA_HEX + 1];
    sha_hex(text, strlen(text), want);
    if (strcmp(want, chk + 1)) { buf_free(&b); return 0; }
    okd_dirsum s;
    memset(&s, 0, sizeof s);
    /* v2 line: header fields, then OKD_NSET (count, 256-bit sum) pairs; a v1 cache is a miss */
    int off = 0;
    int got = sscanf(text, "okdisk-proof-v3 %32s %lld %64s %64s %64s%n", s.dir_id, &s.head_gen, s.head_hash, s.head_row,
                     s.members, &off);
    if (got != 5) { buf_free(&b); return 0; }
    const char *pos = text + off;
    for (int k = 0; k < OKD_NSET; k++) {
        char limbs[65];
        int used = 0;
        if (sscanf(pos, " %lld %64s%n", &s.n[k], limbs, &used) != 2 || strlen(limbs) != 64) { buf_free(&b); return 0; }
        pos += used;
        for (int i = 0; i < 4; i++) {
            char part[17];
            memcpy(part, limbs + i * 16, 16);
            part[16] = 0;
            s.s[k][3 - i] = strtoull(part, NULL, 16);
        }
    }
    if (*pos) { buf_free(&b); return 0; }
    buf_free(&b);
    if (strcmp(s.dir_id, dir_id) || strcmp(s.head_hash, head_hash)) return 0;
    *out = s;
    return 1;
}

void proof_cache_store(okd_ctx *c, const okd_dirsum *s) {
    if (c->strict_readonly) return;
    int dfd = proof_dirfd(c, 1);
    if (dfd < 0) return;
    okd_buf b;
    buf_init(&b);
    cache_line(s, &b);
    char chk[OKD_SHA_HEX + 1];
    sha_hex(b.p, b.len, chk);
    buf_printf(&b, " %s\n", chk);
    char tmp[OKD_ID_HEX * 2 + 16], rid[OKD_ID_HEX + 1];
    okd_err e = {{0}, {0}};
    if (okd_random_id(rid, &e) == 0) {
        snprintf(tmp, sizeof tmp, ".%s.%s.tmp", s->dir_id, rid);
        int fd = openat(dfd, tmp, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0600);
        if (fd >= 0) {
            int bad = write_all(fd, b.p, b.len);
            if (close(fd) != 0) bad = 1;
            /* advisory: no fsync; a lost or torn cache only costs a replay (the checksum rejects it) */
            if (bad || renameat(dfd, tmp, dfd, s->dir_id) != 0) unlinkat(dfd, tmp, 0);
        }
    }
    buf_free(&b);
    close(dfd);
}

void proof_cache_invalidate(okd_ctx *c, const char *dir_id) {
    if (c->strict_readonly) return;
    int dfd = proof_dirfd(c, 0);
    if (dfd < 0) return;
    unlinkat(dfd, dir_id, 0);
    close(dfd);
}

/* ---------------- incremental derivation after a verified put/delete ---------------- */

/* digest of an existing index row (entries by path, idem by key); *found=0 when absent */
int proof_row_digest(sqlite3 *db, int set, const char *dir_id, const char *key, unsigned long long w[4], int *found,
                     okd_err *e) {
    static const char *Q[2] = {
        "SELECT path, generation, object, size, deleted, attrs FROM entries WHERE dir_id=? AND path=?",
        "SELECT key, generation, txid, op, path, object, size FROM idem WHERE dir_id=? AND key=?",
    };
    *found = 0;
    sqlite3_stmt *st = prep(db, Q[set], dir_id, e);
    if (!st) return -1;
    sqlite3_bind_text(st, 2, key, -1, SQLITE_TRANSIENT);
    int step = sqlite3_step(st);
    okd_buf b;
    buf_init(&b);
    if (step == SQLITE_ROW) {
        row_digest(st, SET_TAG[set], &b, w);
        *found = 1;
        step = sqlite3_step(st);
        if (step == SQLITE_ROW) { /* a second row for a unique key: the index is damaged */
            buf_free(&b);
            sqlite3_finalize(st);
            return okd_fail(e, "corrupt", "catalog index has duplicate rows (%s)", SET_NAME[set]);
        }
    }
    buf_free(&b);
    if (step != SQLITE_DONE) db_fail(e, db, step, "catalog index unreadable", SET_NAME[set]);
    sqlite3_finalize(st);
    if (step != SQLITE_DONE) return -1;
    return 0;
}

/* Row digests computed from the record, bound exactly the way db_apply_record binds them. */
static int bound_digest(sqlite3 *db, const char *sql, const char *tag, const okd_record *r, int kind, unsigned long long w[4],
                        char hexout[OKD_SHA_HEX + 1]) {
    sqlite3_stmt *st = NULL;
    if (sqlite3_prepare_v2(db, sql, -1, &st, NULL) != SQLITE_OK) { sqlite3_finalize(st); return -1; }
    int del = !strcmp(r->op, "delete");
    if (kind == 0) { /* entries */
        sqlite3_bind_text(st, 1, r->path, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 2, r->gen);
        sqlite3_bind_text(st, 3, del ? "" : r->object, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 4, del ? 0 : r->size);
        sqlite3_bind_int(st, 5, del);
        sqlite3_bind_text(st, 6, r->attrs, -1, SQLITE_TRANSIENT);
    } else if (kind == 1) { /* idem */
        sqlite3_bind_text(st, 1, r->idem, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 2, r->gen);
        sqlite3_bind_text(st, 3, r->txid, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 4, r->op, -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 5, r->path ? r->path : "", -1, SQLITE_TRANSIENT);
        sqlite3_bind_text(st, 6, r->object, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 7, r->size);
    } else { /* head row */
        sqlite3_bind_int64(st, 1, r->gen);
        sqlite3_bind_text(st, 2, r->hash, -1, SQLITE_TRANSIENT);
        sqlite3_bind_int64(st, 3, r->epoch);
        sqlite3_bind_int64(st, 4, r->replicas);
    }
    int rc = -1;
    if (sqlite3_step(st) == SQLITE_ROW) {
        okd_buf b;
        buf_init(&b);
        if (w) row_digest(st, tag, &b, w);
        if (hexout) { canon_row(st, tag, &b); sha_hex(b.p, b.len, hexout); }
        buf_free(&b);
        rc = 0;
    }
    sqlite3_finalize(st);
    return rc;
}

int proof_advance(okd_ctx *c, const okd_dirsum *before, const okd_record *r, const unsigned long long *old_entry,
                  const unsigned long long *old_idem) {
    if (strcmp(r->op, "put") && strcmp(r->op, "delete")) return -1;
    if (r->gen != before->head_gen + 1 || strcmp(r->parent, before->head_hash)) return -1;
    okd_dirsum n = *before;
    unsigned long long w[4];
    if (bound_digest(c->db, "SELECT ?,?,?,?,?,?", "E", r, 0, w, NULL)) return -1;
    if (old_entry) sum_add(n.s[0], old_entry, 1);
    else n.n[0]++;
    sum_add(n.s[0], w, 0);
    if (r->idem && *r->idem) {
        if (bound_digest(c->db, "SELECT ?,?,?,?,?,?,?", "I", r, 1, w, NULL)) return -1;
        if (old_idem) sum_add(n.s[1], old_idem, 1);
        else n.n[1]++;
        sum_add(n.s[1], w, 0);
    }
    if (bound_digest(c->db, "SELECT ?,?,?,?", "H", r, 2, NULL, n.head_row)) return -1;
    n.head_gen = r->gen;
    snprintf(n.head_hash, sizeof n.head_hash, "%s", r->hash);
    proof_cache_store(c, &n);
    return 0;
}

/* ---------------- derivation after a verified tree mutation ----------------
 *
 * Tree operations (bin, folders, directory rename/trash/restore) touch many rows, so their next
 * digest is derived by folding the record into a private copy of the directory's rows taken while
 * the write proof held (index == verified history, same state lock), never by reading the index
 * back after the commit: a lost index write still disagrees with the cached digest. */

static const char *SNAP_TABLES[] = {"dirs", "members", "entries", "idem", "retired", "folders", "trash", "trash_items",
                                    "meta"}; /* of meta, only the purge receipts of the directory */

sqlite3 *proof_snapshot(okd_ctx *c, const char *dir_id) {
    sqlite3 *mem = NULL;
    okd_err e = {{0}, {0}};
    if (sqlite3_open(":memory:", &mem) != SQLITE_OK || db_schema_create(mem, &e)) {
        if (mem) sqlite3_close(mem);
        return NULL;
    }
    int ok = sqlite3_exec(mem, "BEGIN", NULL, NULL, NULL) == SQLITE_OK;
    for (size_t t = 0; ok && t < sizeof SNAP_TABLES / sizeof SNAP_TABLES[0]; t++) {
        char sql[256];
        snprintf(sql, sizeof sql, "SELECT * FROM %s WHERE %s", SNAP_TABLES[t],
                 strcmp(SNAP_TABLES[t], "meta") ? "dir_id=?1" : OKD_DETACHED_ANY);
        sqlite3_stmt *q = NULL, *ins = NULL;
        if (sqlite3_prepare_v2(c->db, sql, -1, &q, NULL) != SQLITE_OK) { sqlite3_finalize(q); ok = 0; break; }
        sqlite3_bind_text(q, 1, dir_id, -1, SQLITE_TRANSIENT);
        int ncol = sqlite3_column_count(q);
        okd_buf b;
        buf_init(&b);
        buf_printf(&b, "INSERT INTO %s VALUES(", SNAP_TABLES[t]);
        for (int i = 0; i < ncol; i++) buf_puts(&b, i ? ",?" : "?");
        buf_puts(&b, ")");
        if (sqlite3_prepare_v2(mem, buf_cstr(&b), -1, &ins, NULL) != SQLITE_OK) ok = 0;
        buf_free(&b);
        int step;
        while (ok && (step = sqlite3_step(q)) == SQLITE_ROW) {
            sqlite3_reset(ins);
            for (int i = 0; i < ncol; i++) sqlite3_bind_value(ins, i + 1, sqlite3_column_value(q, i));
            if (sqlite3_step(ins) != SQLITE_DONE) ok = 0;
        }
        if (ok && step != SQLITE_DONE) ok = 0;
        sqlite3_finalize(q);
        sqlite3_finalize(ins);
    }
    if (ok) ok = sqlite3_exec(mem, "COMMIT", NULL, NULL, NULL) == SQLITE_OK;
    if (!ok) { sqlite3_close(mem); return NULL; }
    return mem;
}

void proof_advance_snapshot(okd_ctx *c, sqlite3 *snap, const okd_record *r) {
    if (!snap) return;
    okd_ctx m;
    memset(&m, 0, sizeof m);
    m.lock_fd = -1;
    m.db = snap;
    okd_dirsum n;
    if (db_apply_record(&m, r) == 0 && proof_db_sum(snap, r->dir_id, &n, &m.err) == 0 && n.head_gen == r->gen &&
        !strcmp(n.head_hash, r->hash)) {
        if (has_detached_receipt(snap, r->dir_id, &m.err) == 0) proof_cache_store(c, &n);
        else proof_cache_invalidate(c, r->dir_id);
    }
    jw_free(&m.out);
    sqlite3_close(snap);
}

/* ---------------- store-side evidence ---------------- */

/* Highest commit generation present in dirs/<id>/commits on s (0 if none). -1 if the
 * enumeration failed (unknown). Gap-robust: a lost record below a newer one is still seen. */
long long proof_store_max_gen(okd_store *s, const char *dir_id) {
    char rel[128];
    snprintf(rel, sizeof rel, "dirs/%s/commits", dir_id);
    int fd = openat(s->fd, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return errno == ENOENT ? 0 : -1;
    DIR *dh = fdopendir(fd);
    if (!dh) { close(fd); return -1; }
    long long maxg = 0;
    for (;;) {
        errno = 0;
        struct dirent *de = readdir(dh);
        if (!de) break;
        const char *nm = de->d_name;
        if (strlen(nm) != 25 || strcmp(nm + 20, ".json")) continue;
        long long g = 0;
        int ok = 1;
        for (int i = 0; i < 20; i++) {
            if (nm[i] < '0' || nm[i] > '9') { ok = 0; break; }
            int dg = nm[i] - '0';
            if (g > (LLONG_MAX - dg) / 10) { g = LLONG_MAX; break; } /* absurd name: treat as newest */
            g = g * 10 + dg;
        }
        if (ok && g > maxg) maxg = g;
    }
    int err = errno;
    closedir(dh);
    return err ? -1 : maxg;
}

static int pending_hash(okd_ctx *c, const char *dir_id, long long *gen, char hash[OKD_SHA_HEX + 1]) {
    sqlite3_stmt *st = prep(c->db, "SELECT generation, record_hash FROM pending WHERE dir_id=?", dir_id, &c->err);
    if (!st) return -1;
    int found = db_row(c, st, "pending"); /* -1: unreadable, never "no in-doubt decision" */
    if (found == 1) {
        *gen = sqlite3_column_int64(st, 0);
        const unsigned char *h = sqlite3_column_text(st, 1);
        snprintf(hash, OKD_SHA_HEX + 1, "%s", h ? (const char *)h : "");
    }
    sqlite3_finalize(st);
    return found;
}

/* Generations beyond the catalog head on s. Returns 0 none (or only our own in-doubt decision),
 * 1 newer history found (*newer = generation), -1 cannot tell (enumeration error). */
int proof_store_newer(okd_ctx *c, okd_dir *d, okd_store *s, long long *newer) {
    long long maxg = proof_store_max_gen(s, d->id);
    *newer = 0;
    if (maxg < 0) return -1;
    if (maxg <= d->head_gen) return 0;
    long long pg = 0;
    char ph[OKD_SHA_HEX + 1] = "";
    okd_err saved = c->err;
    int ph_rc = maxg == d->head_gen + 1 ? pending_hash(c, d->id, &pg, ph) : 0;
    if (ph_rc < 0) { c->err = saved; return -1; } /* cannot tell whether G+1 is our own decision */
    if (ph_rc == 1 && pg == maxg) {
        okd_record r;
        okd_err e = {{0}, {0}};
        if (store_read_commit(s, d->id, maxg, &r, &e) == 1) {
            int same = !strcmp(r.hash, ph);
            record_free(&r);
            if (same) return 0; /* the catalog's own in-doubt publication */
        }
    }
    *newer = maxg;
    return 1;
}

/* 1 present, 0 absent (ENOENT/ENOTDIR), -1 cannot tell (I/O, permission, ...) */
int proof_probe(okd_store *s, const char *rel) {
    struct stat st;
    if (fstatat(s->fd, rel, &st, AT_SYMLINK_NOFOLLOW) == 0) return 1;
    /* only ENOENT proves absence; ENOTDIR (a file where dirs/ or catalog/ should be) is layout
     * damage, and any other error is an unreadable store: both are uncertainty */
    return errno == ENOENT ? 0 : -1;
}

static int open_ro(okd_ctx *c, okd_store *s) {
    if (!s || !s->path) return -1;
    if (s->fd >= 0 && s->online) return 0;
    return store_open(s, c->catalog_id, 1);
}

/* Load the chain 1..head (hash-verified from the catalog head) from a member, else from any other
 * reachable registered store of this catalog that holds the directory. */
static int find_chain(okd_ctx *c, okd_dir *d, okd_record **chain, char src[OKD_ID_HEX + 1]) {
    *chain = NULL;
    for (int pass = 0; pass < 2 && !*chain; pass++)
        for (int i = 0; i < c->nstores && !*chain; i++) {
            okd_store *s = &c->stores[i];
            int member = 0;
            for (int m = 0; m < d->nmembers; m++)
                if (!strcmp(d->members[m], s->id)) member = 1;
            if (member != (pass == 0)) continue;
            if (open_ro(c, s) != 0) continue;
            okd_err e = {{0}, {0}};
            if (load_chain(s, d->id, d->head_gen, d->head_hash, chain, &e) == 0) snprintf(src, OKD_ID_HEX + 1, "%s", s->id);
            else *chain = NULL;
        }
    return *chain ? 0 : -1;
}

static int replay_sum_ex(okd_ctx *c, okd_dir *d, okd_dirsum *out, sqlite3 **keep_mem, char src[OKD_ID_HEX + 1],
                         int *applied) {
    okd_record *chain = NULL;
    char from[OKD_ID_HEX + 1] = "";
    if (keep_mem) *keep_mem = NULL;
    if (applied) *applied = 0;
    if (d->head_gen < 1 || find_chain(c, d, &chain, from)) return 1; /* no verified history reachable */
    sqlite3 *mem = NULL;
    int rc = proof_fold(chain, d->head_gen, &mem, &c->err);
    free_chain(chain, d->head_gen);
    if (rc) return -1;
    rc = proof_apply_detached(c->db, d->id, mem, applied, &c->err);
    if (rc == 0) rc = proof_db_sum(mem, d->id, out, &c->err);
    if (rc == 0 && keep_mem) *keep_mem = mem;
    else sqlite3_close(mem);
    if (rc == 0 && src) snprintf(src, OKD_ID_HEX + 1, "%s", from);
    return rc;
}

int proof_replay_sum(okd_ctx *c, okd_dir *d, okd_dirsum *out, sqlite3 **keep_mem, char src[OKD_ID_HEX + 1]) {
    return replay_sum_ex(c, d, out, keep_mem, src, NULL);
}

int proof_detached_bin_id(okd_ctx *c, okd_dir *d, char out[OKD_ID_HEX + 1]) {
    okd_record *chain = NULL;
    char from[OKD_ID_HEX + 1];
    if (d->head_gen < 1 || find_chain(c, d, &chain, from))
        return okd_fail(&c->err, "replica_stale", "no reachable store holds the verified history of directory %s", d->id);
    sqlite3 *mem = NULL;
    int rc = proof_fold(chain, d->head_gen, &mem, &c->err);
    free_chain(chain, d->head_gen);
    if (rc) return -1;
    rc = bin_id(mem, d->id, out, &c->err);
    sqlite3_close(mem);
    return rc;
}

/* ---------------- the per-directory proof ---------------- */

int proof_dir(okd_ctx *c, okd_dir *d, int mode, okd_proof *p) {
    memset(p, 0, sizeof *p);
    if (d->head_gen < 1) {
        if (mode == PROOF_WRITE) return okd_fail(&c->err, "read_only", "directory has no verified history");
        snprintf(p->note, sizeof p->note, "directory has no verified history in this catalog");
        return 0;
    }
    int divergent = 0;
    /* 1. currency: nothing newer than the head on any reachable store (members, retirees, staged
     * copies: a store of this catalog never legitimately holds more than the head, except the
     * catalog's own in-doubt decision); one member holds exactly the head */
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        int member = 0;
        for (int m = 0; m < d->nmembers; m++)
            if (!strcmp(d->members[m], s->id)) member = 1;
        if (!member) {
            char rel[128];
            snprintf(rel, sizeof rel, "dirs/%s", d->id);
            if (!s->path || open_ro(c, s) != 0) continue;
            int pr = proof_probe(s, rel);
            if (pr == 0) continue;
            if (pr < 0) {
                /* an unreadable non-member copy might hold newer history: never a proof */
                p->uncertain = 1;
                snprintf(p->note, sizeof p->note, "store %s: cannot tell whether it holds this directory", s->id);
                continue;
            }
        } else if (open_ro(c, s) != 0) {
            continue;
        } else {
            p->nreach++;
        }
        long long newer = 0;
        int nr = proof_store_newer(c, d, s, &newer);
        if (nr == 1)
            return okd_fail(&c->err, "conflict",
                            "store %s holds generation %lld of this directory, newer than the catalog head %lld: the "
                            "catalog is behind (restored from an older copy?); rebuild from all stores and promote",
                            s->id, newer, d->head_gen);
        if (nr < 0) {
            /* cannot tell whether this store holds newer history: never a proof of currency */
            p->uncertain = 1;
            snprintf(p->note, sizeof p->note, "store %s: the history of this directory could not be listed", s->id);
            continue;
        }
        if (!member) continue;
        okd_record r;
        okd_err e = {{0}, {0}};
        if (store_read_commit(s, d->id, d->head_gen, &r, &e) == 1) {
            if (!strcmp(r.hash, d->head_hash)) p->head_proven = 1;
            else divergent++;
            record_free(&r);
        }
    }
    if (!p->head_proven && divergent)
        return okd_fail(&c->err, "conflict",
                        "no reachable member holds the catalog head of generation %lld and %d hold a different record "
                        "there: the catalog and the stores diverge; run check, then rebuild from all stores and promote",
                        d->head_gen, divergent);
    if (p->uncertain) p->head_proven = 0;
    /* 2. agreement of the index rows with the verified history */
    okd_dirsum db, truth;
    if (proof_db_sum(c->db, d->id, &db, &c->err)) return -1;
    if (db.head_gen != d->head_gen || strcmp(db.head_hash, d->head_hash))
        return okd_fail(&c->err, "corrupt", "catalog index changed while it was read");
    int det = has_detached_receipt(c->db, d->id, &c->err);
    if (det < 0) return -1;
    /* Never trust or store the advisory cache while detached purge receipts exist: okd_dirsum
     * does not hash meta rows, so a cached post-detached digest would mask receipt loss/tamper. */
    int have = !det && cache_load(c, d->id, d->head_hash, &truth);
    if (have && proof_sum_equal(&db, &truth)) {
        p->index_verified = 1;
        p->sum = db;
    } else {
        okd_dirsum replay;
        int applied = 0;
        int rr = replay_sum_ex(c, d, &replay, NULL, NULL, &applied);
        if (rr < 0) return -1;
        if (rr == 0) {
            if (applied == 0 && !det) proof_cache_store(c, &replay);
            else proof_cache_invalidate(c, d->id);
            if (!proof_sum_equal(&db, &replay))
                return okd_fail(&c->err, "corrupt",
                                "catalog index of directory %s disagrees with its verified on-store history "
                                "(missing, extra or stale rows); run check, then rebuild from all stores and promote",
                                d->id);
            p->index_verified = 1;
            p->sum = db;
        } else if (have) {
            /* a checksummed digest of the verified history for this very head disagrees */
            return okd_fail(&c->err, "corrupt",
                            "catalog index of directory %s disagrees with the recorded proof of its history; "
                            "rebuild from all stores and promote",
                            d->id);
        } else {
            snprintf(p->note, sizeof p->note, "no reachable store holds the verified history of this directory");
        }
    }
    if (mode == PROOF_WRITE) {
        if (!p->index_verified)
            return okd_fail(&c->err, "replica_stale", "cannot verify the index against the directory history: %s; run repair",
                            p->note);
        if (!p->head_proven)
            return okd_fail(&c->err, "replica_stale", "no member proves the catalog head %lld", d->head_gen);
    }
    return 0;
}

int proof_check_detached_receipt(okd_ctx *c, const char *dir_id, const okd_dirsum *sum) {
    okd_buf b;
    buf_init(&b);
    cache_line(sum, &b);
    char key[64];
    snprintf(key, sizeof key, "detached_purge/%s", dir_id);
    sqlite3_stmt *st = db_prep(c, "SELECT value FROM meta WHERE key=?");
    if (!st) { buf_free(&b); return -1; }
    int rc = sqlite3_bind_text(st, 1, key, -1, SQLITE_STATIC);
    int row = rc == SQLITE_OK ? db_row(c, st, "detached purge evidence")
                              : db_fail(&c->err, c->db, rc, "read detached purge", dir_id);
    const unsigned char *val = row == 1 ? sqlite3_column_text(st, 0) : NULL;
    int match = val && (size_t)sqlite3_column_bytes(st, 0) == b.len && !memcmp(val, b.p, b.len);
    sqlite3_finalize(st);
    buf_free(&b);
    if (row < 0) return -1;
    if (row == 0) return 0;
    if (!match)
        return okd_fail(&c->err, "corrupt", "mismatched detached purge evidence for directory %s", dir_id);
    return 1;
}

/* This receipt verifies index agreement, not the health of the missing replicas. */
int proof_detached_purge(okd_ctx *c, okd_dir *d) {
    if (strcmp(d->trash_id, OKD_PURGED_DIR) || d->nmembers == 0) return 0;
    for (int m = 0; m < d->nmembers; m++) if (ctx_store(c, d->members[m])) return 0;

    okd_dirsum sum;
    if (proof_db_sum(c->db, d->id, &sum, &c->err)) return -1;
    int rrc = proof_check_detached_receipt(c, d->id, &sum);
    if (rrc < 0) return -1;
    if (rrc == 0)
        return okd_fail(&c->err, "corrupt", "missing or mismatched detached purge evidence for directory %s", d->id);

    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        long long newer = 0;
        if (open_ro(c, s)) {
            if (store_reason_missing(s->reason)) continue;
            return okd_fail(&c->err, "replica_unavailable", "cannot verify detached purge %s on store %s", d->id, s->id);
        }
        int rc = proof_store_newer(c, d, s, &newer);
        if (rc < 0)
            return okd_fail(&c->err, "replica_unavailable", "cannot list history of detached purge %s on store %s", d->id, s->id);
        if (rc > 0)
            return okd_fail(&c->err, "conflict", "store %s has generation %lld newer than detached purge %s", s->id, newer, d->id);
    }
    return 1;
}

/* ---------------- dir-forget receipts ----------------
 *
 * dir-forget drops every index row of a live directory whose assigned stores are all missing from
 * disk, in one catalog transaction that also writes a receipt: meta row forgotten_dir/<dir_id>.
 * The receipt is the only trace of the directory in the catalog. It says that the absence of the
 * directory row is deliberate, so the broadcast hints (catalog/<dir_id>.json) left on the other
 * stores are expected and are not evidence of a lost index row. History of the directory on a
 * registered store (dirs/<dir_id>) is never covered by a receipt: it stays an unknown directory.
 * A receipt that cannot be read or does not parse fails closed (never "not forgotten"). */

#define FORGET_PREFIX OKD_FORGET_PREFIX
#define FORGET_FORMAT "okdisk-forget-v1"

/* Written inside the forgetting transaction. A second receipt for the same id is refused. */
int proof_record_forgotten(okd_ctx *c, const okd_dir *d, const okd_dirsum *sum) {
    char key[sizeof FORGET_PREFIX + OKD_ID_HEX];
    snprintf(key, sizeof key, FORGET_PREFIX "%s", d->id);
    okd_buf digest;
    buf_init(&digest);
    cache_line(sum, &digest);
    okd_jw w;
    jw_init(&w);
    jw_obj(&w, NULL);
    jw_str(&w, "format", FORGET_FORMAT);
    jw_str(&w, "dir_id", d->id);
    jw_str(&w, "name", d->name);
    jw_int(&w, "replicas", d->replicas);
    jw_int(&w, "epoch", d->epoch);
    jw_int(&w, "generation", d->head_gen);
    jw_str(&w, "head", d->head_hash);
    jw_arr(&w, "stores");
    for (int i = 0; i < d->nmembers; i++) jw_str(&w, NULL, d->members[i]);
    jw_end_arr(&w);
    jw_int(&w, "time", okd_now());
    jw_str(&w, "digest", buf_cstr(&digest));
    jw_end_obj(&w);
    buf_free(&digest);
    sqlite3_stmt *st = db_prep(c, "INSERT INTO meta(key,value) VALUES(?,?)");
    if (!st) { jw_free(&w); return -1; }
    int rc = sqlite3_bind_text(st, 1, key, -1, SQLITE_STATIC);
    if (rc == SQLITE_OK) rc = sqlite3_bind_text(st, 2, buf_cstr(&w.b), -1, SQLITE_STATIC);
    if (rc == SQLITE_OK) rc = sqlite3_step(st);
    if ((rc & 0xff) == SQLITE_CONSTRAINT)
        okd_fail(&c->err, "corrupt", "a forget receipt already exists for directory %s, which is still in the catalog", d->id);
    else if (rc != SQLITE_DONE) db_fail(&c->err, c->db, rc, "record forget receipt", d->id);
    sqlite3_finalize(st);
    jw_free(&w);
    return rc == SQLITE_DONE ? 0 : -1;
}

/* The parsed receipt, or NULL (e set: "corrupt") when it is not a receipt for dir_id. */
static jnode *forget_parse(const char *dir_id, const char *val, size_t len, okd_err *e) {
    jnode *j = val ? json_parse(val, len, NULL) : NULL;
    const char *fmt = jstr(j, "format"), *did = jstr(j, "dir_id");
    if (!j || j->t != JN_OBJ || !fmt || strcmp(fmt, FORGET_FORMAT) || !did || strcmp(did, dir_id)) {
        json_free(j);
        okd_fail(e, "corrupt", "malformed forget receipt for directory %s", dir_id);
        return NULL;
    }
    return j;
}

int proof_forgotten(okd_ctx *c, const char *dir_id) {
    if (!is_hex_id(dir_id, OKD_ID_HEX)) return 0;
    char key[sizeof FORGET_PREFIX + OKD_ID_HEX];
    snprintf(key, sizeof key, FORGET_PREFIX "%s", dir_id);
    sqlite3_stmt *st = db_prep(c, "SELECT value FROM meta WHERE key=?");
    if (!st) return -1;
    int rc = sqlite3_bind_text(st, 1, key, -1, SQLITE_STATIC);
    int row = rc == SQLITE_OK ? db_row(c, st, "forget receipt") : db_fail(&c->err, c->db, rc, "read forget receipt", dir_id);
    if (row == 1) {
        jnode *j = forget_parse(dir_id, (const char *)sqlite3_column_text(st, 0), (size_t)sqlite3_column_bytes(st, 0), &c->err);
        if (!j) row = -1;
        json_free(j);
    }
    sqlite3_finalize(st);
    return row;
}

int proof_forgotten_each(sqlite3 *db, okd_err *e, okd_forgotten_fn fn, void *arg) {
    sqlite3_stmt *st = NULL;
    /* '0' is the character after '/': the range is exactly the keys with the receipt prefix */
    int step = sqlite3_prepare_v2(db, "SELECT key, value FROM meta WHERE key >= '" FORGET_PREFIX "' AND key < 'forgotten_dir0'"
                                      " ORDER BY key", -1, &st, NULL);
    int rc = 0;
    while (step == SQLITE_OK && !rc && (step = sqlite3_step(st)) == SQLITE_ROW) {
        step = SQLITE_OK;
        const char *key = (const char *)sqlite3_column_text(st, 0);
        const char *val = (const char *)sqlite3_column_text(st, 1);
        const char *id = key ? key + strlen(FORGET_PREFIX) : "";
        if (!is_hex_id(id, OKD_ID_HEX)) {
            rc = okd_fail(e, "corrupt", "malformed forget receipt key");
            break;
        }
        jnode *j = forget_parse(id, val, (size_t)sqlite3_column_bytes(st, 1), e);
        if (!j) { rc = -1; break; }
        if (fn && fn(arg, id, val, j)) rc = -1;
        json_free(j);
    }
    if (!rc && step != SQLITE_DONE) rc = db_fail(e, db, step, "read forget receipts", NULL); /* never "none forgotten" */
    sqlite3_finalize(st);
    return rc;
}

/* A directory id unknown to the index: refuse a definitive "not found" when a registered store of
 * this catalog holds it (the index lost it or is older than the stores). */
int proof_dir_absent(okd_ctx *c, const char *dir_id) {
    if (!is_hex_id(dir_id, OKD_ID_HEX)) return 0;
    char rel[128], hint[128];
    snprintf(rel, sizeof rel, "dirs/%s", dir_id);
    snprintf(hint, sizeof hint, "catalog/%s.json", dir_id);
    const char *unproven = NULL;
    for (int i = 0; i < c->nstores; i++) {
        okd_store *s = &c->stores[i];
        if (!s->path || open_ro(c, s) != 0) {
            if (!unproven) unproven = s->id;
            continue;
        }
        int a = proof_probe(s, rel), b = proof_probe(s, hint);
        if (a == 1 || b == 1)
            return okd_fail(&c->err, "conflict",
                            "directory %s exists on store %s but is missing from the catalog index (index lost or "
                            "older than the stores); run check, then rebuild from all stores and promote",
                            dir_id, s->id);
        if ((a < 0 || b < 0) && !unproven) unproven = s->id;
    }
    /* a definitive "directory not found" needs every registered store to say so */
    if (unproven)
        return okd_fail(&c->err, "replica_unavailable",
                        "cannot prove the directory is absent: store %s is unavailable or unreadable", unproven);
    return 0;
}

/* Scan histories and hints independently: either can outlive a lost catalog row.
 * A prepare-only directory with no hint can be an abandoned create. */
static int proof_inventory_scan(okd_ctx *c, okd_store *s, sqlite3_stmt *st, int hints) {
    const char *rel = hints ? "catalog" : "dirs";
    int fd = openat(s->fd, rel, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    DIR *dh = fd < 0 ? NULL : fdopendir(fd);
    if (!dh) {
        if (fd >= 0) close(fd);
        return okd_fail(&c->err, "replica_unavailable", "cannot list %s on store %s", rel, s->id);
    }
    int rc = 0;
    for (;;) {
        errno = 0;
        const struct dirent *de = readdir(dh);
        if (!de) {
            if (errno) rc = okd_fail(&c->err, "replica_unavailable", "cannot list %s on store %s", rel, s->id);
            break;
        }
        const char *name = de->d_name;
        if (strlen(name) != OKD_ID_HEX + (hints ? 5 : 0) || (hints && strcmp(name + OKD_ID_HEX, ".json")))
            continue;
        char id[OKD_ID_HEX + 1];
        memcpy(id, name, OKD_ID_HEX);
        id[OKD_ID_HEX] = 0;
        if (!is_hex_id(id, OKD_ID_HEX)) continue;
        sqlite3_bind_text(st, 1, id, -1, SQLITE_TRANSIENT);
        int known = db_row(c, st, "bin directory inventory");
        sqlite3_reset(st);
        if (known < 0) { rc = -1; break; }
        if (known) continue;
        long long gen = hints ? 0 : proof_store_max_gen(s, id);
        if (gen < 0) {
            rc = okd_fail(&c->err, "replica_unavailable", "cannot verify directory %s on store %s", id, s->id);
            break;
        }
        if (hints || gen) {
            /* dropped with dir-forget: the broadcast hint is expected, history on a store is not */
            int forgotten = proof_forgotten(c, id);
            if (forgotten < 0) { rc = -1; break; }
            if (forgotten && hints) continue;
            if (forgotten)
                rc = okd_fail(&c->err, "conflict", "directory %s was forgotten (dir-forget) but store %s holds its history; "
                              "unregister that store or remove the leftover directory from it", id, s->id);
            else
                rc = okd_fail(&c->err, "conflict", "directory %s exists on store %s but is missing from the catalog; rebuild and promote",
                              id, s->id);
            break;
        }
    }
    closedir(dh);
    return rc;
}

int proof_dir_inventory(okd_ctx *c) {
    sqlite3_stmt *st = db_prep(c, "SELECT 1 FROM dirs WHERE dir_id=?");
    if (!st) return -1;
    int rc = 0;
    for (int i = 0; i < c->nstores && !rc; i++) {
        okd_store *s = &c->stores[i];
        if (open_ro(c, s)) {
            if (store_reason_missing(s->reason)) {
                ctx_warn(c, "store_missing", "store %s is not on disk (%s); skipped during bin inventory check",
                         s->id, s->reason);
                continue;
            }
            rc = okd_fail(&c->err, "replica_unavailable", "cannot verify the bin inventory: store %s is unavailable", s->id);
        } else if (proof_inventory_scan(c, s, st, 0) || proof_inventory_scan(c, s, st, 1)) {
            rc = -1;
        }
    }
    sqlite3_finalize(st);
    return rc;
}

/* ---------------- whole-database checks ---------------- */

/* PRAGMA integrity_check (not quick_check: only the full check compares tables with their
 * indexes). Returns 0 ok, -1 with the first problem in msg, -2 the check could not run (a read
 * error: msg says why, sqlite3_errcode(db) has the code). */
int proof_db_integrity(sqlite3 *db, char *msg, size_t n) {
    sqlite3_stmt *st = NULL;
    snprintf(msg, n, "integrity_check could not run");
    if (sqlite3_prepare_v2(db, "PRAGMA integrity_check", -1, &st, NULL) != SQLITE_OK) {
        snprintf(msg, n, "integrity_check: %s", sqlite3_errmsg(db));
        sqlite3_finalize(st);
        return -2;
    }
    int rc = -2;
    if (sqlite3_step(st) == SQLITE_ROW) {
        const unsigned char *t = sqlite3_column_text(st, 0);
        snprintf(msg, n, "%s", t ? (const char *)t : "?");
        rc = t && !strcmp((const char *)t, "ok") ? 0 : -1;
        /* integrity_check lists pages it could not read as damage: after an OS error on the file
         * that is no verdict (the check could not run) */
        if (rc == -1 && db_os_error(db)) {
            snprintf(msg, n, "integrity_check could not read the database: %s", strerror(db_os_error(db)));
            rc = -2;
        }
    } else {
        snprintf(msg, n, "integrity_check: %s", sqlite3_errmsg(db));
    }
    sqlite3_finalize(st);
    return rc;
}

/* Rows that belong to no directory row (e.g. the dirs row was lost). Returns count, -1 on error;
 * writes up to max ids into w (array). */
long long proof_orphan_rows(sqlite3 *db, okd_jw *w, int max) {
    static const char *Q = "SELECT DISTINCT dir_id FROM ("
                           " SELECT dir_id FROM entries UNION ALL SELECT dir_id FROM members UNION ALL"
                           " SELECT dir_id FROM idem UNION ALL SELECT dir_id FROM retired UNION ALL"
                           " SELECT dir_id FROM pending UNION ALL SELECT dir_id FROM transitions UNION ALL"
                           " SELECT dir_id FROM folders UNION ALL SELECT dir_id FROM trash UNION ALL"
                           " SELECT dir_id FROM trash_items)"
                           " WHERE dir_id NOT IN (SELECT dir_id FROM dirs) ORDER BY dir_id";
    sqlite3_stmt *st = NULL;
    if (sqlite3_prepare_v2(db, Q, -1, &st, NULL) != SQLITE_OK) { sqlite3_finalize(st); return -1; }
    long long n = 0;
    int step;
    while ((step = sqlite3_step(st)) == SQLITE_ROW) {
        if (w && n < max) jw_str(w, NULL, (const char *)sqlite3_column_text(st, 0));
        n++;
    }
    sqlite3_finalize(st);
    return step == SQLITE_DONE ? n : -1;
}

/* ---------------- row-level diff for check ---------------- */

typedef struct {
    char *key;   /* canonical first column(s) */
    char *row;   /* canonical full row */
} drow;

static int cmp_drow(const void *a, const void *b) { return strcmp(((const drow *)a)->row, ((const drow *)b)->row); }

static int load_rows(sqlite3 *db, const char *sql, const char *dir_id, int keycols, drow **out, size_t *n) {
    *out = NULL;
    *n = 0;
    sqlite3_stmt *st = NULL;
    if (sqlite3_prepare_v2(db, sql, -1, &st, NULL) != SQLITE_OK) { sqlite3_finalize(st); return -1; }
    sqlite3_bind_text(st, 1, dir_id, -1, SQLITE_TRANSIENT);
    size_t cap = 0;
    okd_buf b;
    buf_init(&b);
    int step;
    while ((step = sqlite3_step(st)) == SQLITE_ROW) {
        if (*n == cap) {
            cap = cap ? cap * 2 : 64;
            *out = realloc(*out, cap * sizeof **out);
        }
        canon_row(st, "", &b);
        (*out)[*n].row = strdup(buf_cstr(&b));
        okd_buf k;
        buf_init(&k);
        for (int i = 0; i < keycols; i++) {
            const unsigned char *t = sqlite3_column_text(st, i);
            buf_printf(&k, "%s%s", i ? "@" : "", t ? (const char *)t : "");
        }
        (*out)[*n].key = buf_take(&k);
        buf_free(&k);
        (*n)++;
    }
    buf_free(&b);
    sqlite3_finalize(st);
    if (*n) qsort(*out, *n, sizeof **out, cmp_drow);
    return step == SQLITE_DONE ? 0 : -1;
}

static void free_rows(drow *v, size_t n) {
    for (size_t i = 0; i < n; i++) { free(v[i].key); free(v[i].row); }
    free(v);
}

static int key_in(drow *v, size_t n, const char *key) {
    for (size_t i = 0; i < n; i++)
        if (!strcmp(v[i].key, key)) return 1;
    return 0;
}

static void emit_problem(okd_jw *w, long long *count, int max, const char *table, const char *key, const char *problem) {
    if (w && *count < max) {
        jw_obj(w, NULL);
        jw_str(w, "table", table);
        if (key) jw_str(w, "key", key);
        jw_str(w, "problem", problem);
        jw_end_obj(w);
    }
    (*count)++;
}

/* Compare the index rows of dir_id in db against the replay in mem, row by row. Emits problem
 * objects (at most max) into w; returns the number of differences (-1 if a side is unreadable,
 * also reported into w). */
long long proof_diff(sqlite3 *db, sqlite3 *mem, const char *dir_id, okd_jw *w, int max) {
    enum { NT = 2 + OKD_NSET };
    const char *TABLES[NT], *qs[NT];
    int KEYS[NT];
    TABLES[0] = "dirs"; qs[0] = Q_HEAD; KEYS[0] = 0;
    TABLES[1] = "members"; qs[1] = Q_MEMBERS; KEYS[1] = 1;
    for (int k = 0; k < OKD_NSET; k++) {
        TABLES[2 + k] = k == OKD_NSET - 1 ? "dirs (name, bin)" : SET_NAME[k];
        qs[2 + k] = Q_SET_SORTED[k];
        KEYS[2 + k] = SET_KEYS[k];
    }
    long long count = 0;
    int unreadable = 0;
    for (int t = 0; t < NT; t++) {
        drow *a = NULL, *b = NULL;
        size_t na = 0, nb = 0;
        int ra = load_rows(db, qs[t], dir_id, KEYS[t], &a, &na);
        int rb = load_rows(mem, qs[t], dir_id, KEYS[t], &b, &nb);
        if (ra || rb) {
            emit_problem(w, &count, max, TABLES[t], NULL, ra ? "index_unreadable" : "replay_unreadable");
            unreadable = 1;
        } else {
            size_t i = 0, j = 0;
            while (i < na || j < nb) {
                int c = i < na && j < nb ? strcmp(a[i].row, b[j].row) : (i < na ? -1 : 1);
                if (c == 0) { i++; j++; continue; }
                if (c < 0) { /* only in the index */
                    emit_problem(w, &count, max, TABLES[t], a[i].key,
                                 key_in(b, nb, a[i].key) ? "differs_from_history" : "not_in_history");
                    i++;
                } else { /* only in the history */
                    if (!key_in(a, na, b[j].key)) emit_problem(w, &count, max, TABLES[t], b[j].key, "missing_from_index");
                    j++;
                }
            }
        }
        free_rows(a, na);
        free_rows(b, nb);
    }
    return unreadable ? -1 : count;
}

/* ---------------- retirement fences ---------------- */

/* Does retired store s still carry the retirement of dir_id at (epoch, gen)? A valid
 * okdisk-retired-v1 fence of this catalog and directory with epoch >= the retirement epoch, and
 * the assignment record at gen (matching assign_hash when given). 1 yes, 0 no (lost, stale or
 * rolled back), -1 cannot tell (I/O). */
int proof_retired_fence_ok(okd_ctx *c, okd_store *s, const char *dir_id, long long epoch, long long gen,
                           const char *assign_hash) {
    char rel[256];
    snprintf(rel, sizeof rel, "dirs/%s/retired.json", dir_id);
    okd_buf b;
    buf_init(&b);
    okd_err e = {{0}, {0}};
    int rc = read_file_at(s->fd, rel, 4096, &b, &e);
    if (rc < 0) { buf_free(&b); return -1; }
    if (rc == 0) { buf_free(&b); return 0; }
    jnode *j = json_parse(b.p, b.len, NULL);
    buf_free(&b);
    long long ep = -1, fg = -1;
    const char *fmt = jstr(j, "format"), *cat = jstr(j, "catalog_id"), *did = jstr(j, "dir_id");
    int ok = j && fmt && !strcmp(fmt, "okdisk-retired-v1") && cat && !strcmp(cat, c->catalog_id) && did &&
             !strcmp(did, dir_id) && !jint(j, "epoch", &ep) && !jint(j, "generation", &fg) && ep >= epoch && fg >= gen;
    json_free(j);
    if (!ok) return 0;
    okd_record r;
    int rr = store_read_commit(s, dir_id, gen, &r, &e);
    if (rr != 1) return rr == 0 ? 0 : -1;
    int same = !assign_hash || !strcmp(r.hash, assign_hash);
    record_free(&r);
    return same;
}
