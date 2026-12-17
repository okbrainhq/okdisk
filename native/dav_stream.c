/* dav_stream.c - see dav_stream.h. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE 1
#endif
#include "dav_stream.h"
#include "dav_util.h"
#include "okd.h"
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <poll.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

static uint64_t merkle_tree_base(uint64_t size) {
    if (size == 0 || size > DAV_MERKLE_MAX_SIZE) return 0;
    uint64_t count = (size + DAV_MERKLE_BLOCK - 1) / DAV_MERKLE_BLOCK;
    uint64_t base = 1;
    while (base < count) base <<= 1;
    return base;
}

static void merkle_anchor_hash(const char *catalog, const char *sha, uint64_t size,
                               const unsigned char root[32], unsigned char out[32]) {
    char id[OKD_ID_HEX + OKD_SHA_HEX + 48];
    int n = snprintf(id, sizeof id, "okdisk-range-v1:%s:%s:%llu:", catalog, sha, (unsigned long long)size);
    okd_sha h;
    sha_init(&h);
    sha_update(&h, id, (size_t)n);
    sha_update(&h, root, 32);
    sha_final(&h, out);
}

static void merkle_parent_hash(const unsigned char left[32], const unsigned char right[32], unsigned char out[32]) {
    unsigned char buf[65];
    buf[0] = 1;
    memcpy(buf + 1, left, 32);
    memcpy(buf + 33, right, 32);
    okd_sha h;
    sha_init(&h);
    sha_update(&h, buf, sizeof buf);
    sha_final(&h, out);
}

static int pread_full(int fd, void *buf, size_t n, uint64_t off) {
    unsigned char *p = buf;
    size_t done = 0;
    while (done < n) {
        ssize_t r = pread(fd, p + done, n - done, (off_t)(off + done));
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) return -1;
        done += (size_t)r;
    }
    return 0;
}

static int pwrite_full(int fd, const void *buf, size_t n, uint64_t off) {
    const unsigned char *p = buf;
    size_t done = 0;
    while (done < n) {
        ssize_t w = pwrite(fd, p + done, n - done, (off_t)(off + done));
        if (w < 0 && errno == EINTR) continue;
        if (w <= 0) return -1;
        done += (size_t)w;
    }
    return 0;
}

/* Open <state>/range-v1/<catalog>/<sha[:2]> read-only, refusing symlinks and group/world-writable dirs
 * (mirrors linux/core/range.c:index_dir). */
static int open_range_dir(const char *state, const char *catalog, const char *sha) {
    if (!state || !catalog || !sha || !du_is_hex(catalog, OKD_ID_HEX) || !du_is_hex(sha, OKD_SHA_HEX)) return -1;
    char shard[3] = {sha[0], sha[1], 0};
    const char *const parts[] = {"range-v1", catalog, shard};
    int fd = open(state, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    for (size_t i = 0; fd >= 0 && i < 3; i++) {
        int sub = openat(fd, parts[i], O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
        close(fd);
        fd = sub;
        if (fd >= 0) {
            struct stat st;
            if (fstat(fd, &st) != 0 || st.st_uid != geteuid() || (st.st_mode & 0022)) {
                close(fd);
                return -1;
            }
        }
    }
    return fd;
}

static int open_exact_at(int dir, const char *name, off_t expected_size) {
    int fd = openat(dir, name, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
    if (fd < 0) return -1;
    struct stat st;
    if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) || st.st_size != expected_size) {
        close(fd);
        return -1;
    }
    return fd;
}

static int range_sidecar_exists(const char *state, const char *catalog, const char *sha) {
    int dir = open_range_dir(state, catalog, sha);
    if (dir < 0) return 0;
    char name[OKD_SHA_HEX + 8];
    snprintf(name, sizeof name, "%s.root", sha);
    int fd = open_exact_at(dir, name, 32);
    close(dir);
    if (fd < 0) return 0;
    close(fd);
    return 1;
}

static int merkle_read_node(const dav_merkle *ms, uint64_t node, unsigned char out[32]) {
    uint64_t off = (node - 1) * 32;
    if (ms->tree_data) {
        if (off + 32 > ms->tree_len) return -1;
        memcpy(out, ms->tree_data + off, 32);
        return 0;
    }
    if (ms->tree_fd < 0) return -1;
    return pread_full(ms->tree_fd, out, 32, off);
}

static int merkle_auth_leaf(dav_merkle *ms, uint64_t block_idx, unsigned char leaf_out[32]) {
    uint64_t node = ms->base + block_idx;
    if (merkle_read_node(ms, node, leaf_out) != 0) return -1;
    unsigned char hash[32];
    memcpy(hash, leaf_out, 32);
    for (int level = 0; node > 1; node >>= 1, level++) {
        if (level >= DAV_MERKLE_DEPTH) return -1;
        uint64_t other = node ^ 1;
        unsigned char *sib = ms->siblings[level].digest;
        if (ms->siblings[level].node != other) {
            if (merkle_read_node(ms, other, sib) != 0) return -1;
            ms->siblings[level].node = other;
        }
        if (node & 1) merkle_parent_hash(sib, hash, hash);
        else merkle_parent_hash(hash, sib, hash);
    }
    return memcmp(hash, ms->root, 32) == 0 ? 0 : -1;
}

/* Fill ms->raw_buf with up to DAV_MERKLE_READ_BLOCKS (256 KiB) verified blocks starting at
 * ms->cur's block boundary. When close_bad is 0 (initial probe in dav_merkle_open), failed
 * replica fds are NOT closed so the caller keeps ownership if open falls back.
 * Returns 0 on success, -1 on replica/IO failure, -2 on Merkle tree proof failure. */
static int merkle_fill(dav_merkle *ms, int close_bad) {
    uint64_t bstart = ms->cur - (ms->cur % DAV_MERKLE_BLOCK);
    uint64_t nblocks = 1;
    if (ms->end - bstart > DAV_MERKLE_BLOCK) {
        uint64_t rem = (ms->end - bstart + DAV_MERKLE_BLOCK - 1) / DAV_MERKLE_BLOCK;
        nblocks = rem > DAV_MERKLE_READ_BLOCKS ? DAV_MERKLE_READ_BLOCKS : rem;
    }
    uint64_t total_len = nblocks * DAV_MERKLE_BLOCK;
    if (bstart + total_len > ms->obj_size) total_len = ms->obj_size - bstart;
    if (total_len == 0) return -1;
    if (ms->raw_cap < (size_t)total_len) {
        unsigned char *nb = malloc((size_t)total_len);
        if (!nb) return -1;
        free(ms->raw_buf);
        ms->raw_buf = nb;
        ms->raw_cap = (size_t)total_len;
    }

    unsigned char leaves[DAV_MERKLE_READ_BLOCKS][32];
    uint64_t first_idx = bstart / DAV_MERKLE_BLOCK;
    for (uint64_t i = 0; i < nblocks; i++) {
        if (merkle_auth_leaf(ms, first_idx + i, leaves[i]) != 0) return -2;
    }

    int bad_slots[DAV_MAX_REPLICAS] = {0};
    for (int attempt = 0; attempt < ms->nfds; attempt++) {
        int slot = (ms->active + attempt) % ms->nfds;
        int fd = ms->fds[slot];
        if (fd < 0) continue;
        if (pread_full(fd, ms->raw_buf, (size_t)total_len, bstart) == 0) {
            int ok = 1;
            for (uint64_t i = 0; i < nblocks; i++) {
                uint64_t lo = i * DAV_MERKLE_BLOCK;
                uint64_t hi = lo + DAV_MERKLE_BLOCK;
                if (hi > total_len) hi = total_len;
                if (!range_block_matches(ms->raw_buf + lo, (size_t)(hi - lo), leaves[i])) {
                    ok = 0;
                    break;
                }
            }
            if (ok) {
                if (close_bad) {
                    for (int j = 0; j < ms->nfds; j++)
                        if (bad_slots[j] && ms->fds[j] >= 0) {
                            close(ms->fds[j]);
                            ms->fds[j] = -1;
                        }
                }
                ms->active = slot;
                ms->buf_start = bstart;
                ms->buf_len = (size_t)total_len;
                return 0;
            }
        }
        bad_slots[slot] = 1;
        if (close_bad) {
            close(fd);
            ms->fds[slot] = -1;
        }
    }
    return -1;
}

int dav_merkle_open(dav_merkle *ms, const char *state_dir, const char *catalog, const char *sha,
                    uint64_t obj_size, uint64_t start, uint64_t length, int *fds, int nfds) {
    memset(ms, 0, sizeof *ms);
    ms->tree_fd = -1;
    for (int i = 0; i < DAV_MAX_REPLICAS; i++) ms->fds[i] = -1;

    if (!fds || nfds <= 0 || nfds > DAV_MAX_REPLICAS || length == 0 || length > obj_size ||
        start > obj_size - length)
        return -1;
    uint64_t base = merkle_tree_base(obj_size);
    if (!base) return -1;

    int dir = open_range_dir(state_dir, catalog, sha);
    if (dir < 0) return -1;

    char name[OKD_SHA_HEX + 8];
    snprintf(name, sizeof name, "%s.root", sha);
    int rfd = open_exact_at(dir, name, 32);
    if (rfd < 0) {
        close(dir);
        return -1;
    }
    unsigned char expected_anchor[32];
    int rok = pread_full(rfd, expected_anchor, 32, 0);
    close(rfd);
    if (rok != 0) {
        close(dir);
        return -1;
    }

    uint64_t tree_size = (2 * base - 1) * 32;
    snprintf(name, sizeof name, "%s.tree", sha);
    int tfd = open_exact_at(dir, name, (off_t)tree_size);
    close(dir);
    if (tfd < 0) return -1;

    int load_tree_mem = tree_size <= DAV_MERKLE_MEM_TREE_CAP &&
                        (tree_size <= DAV_MERKLE_BLOCK || length > (uint64_t)DAV_MERKLE_READ_BLOCKS * DAV_MERKLE_BLOCK);
    if (load_tree_mem) {
        unsigned char *td = malloc((size_t)tree_size);
        if (!td || pread_full(tfd, td, (size_t)tree_size, 0) != 0) {
            free(td);
            close(tfd);
            return -1;
        }
        close(tfd);
        ms->tree_data = td;
        ms->tree_len = (size_t)tree_size;
        memcpy(ms->root, td, 32);
    } else {
        if (pread_full(tfd, ms->root, 32, 0) != 0) {
            close(tfd);
            return -1;
        }
        ms->tree_fd = tfd;
    }

    unsigned char actual_anchor[32];
    merkle_anchor_hash(catalog, sha, obj_size, ms->root, actual_anchor);
    if (memcmp(actual_anchor, expected_anchor, 32) != 0) {
        dav_merkle_close(ms);
        return -1;
    }

    ms->base = base;
    ms->obj_size = obj_size;
    ms->cur = start;
    ms->end = start + length;
    ms->nfds = nfds;
    for (int i = 0; i < nfds; i++) ms->fds[i] = fds[i];

    /* Pre-verify first batch without closing caller's fds on failure. */
    if (merkle_fill(ms, 0) != 0) {
        for (int i = 0; i < nfds; i++) ms->fds[i] = -1;
        ms->nfds = 0;
        dav_merkle_close(ms);
        return -1;
    }
    /* Take ownership of caller's fds now that first batch is verified. */
    for (int i = 0; i < nfds; i++) fds[i] = -1;
    return 0;
}

int dav_merkle_next_chunk(dav_merkle *ms, const unsigned char **ptr_out, size_t *len_out) {
    *ptr_out = NULL;
    *len_out = 0;
    if (!ms || ms->cur >= ms->end) return 0;
    if (ms->buf_len == 0 || ms->cur < ms->buf_start || ms->cur >= ms->buf_start + ms->buf_len) {
        int rc = merkle_fill(ms, 1);
        if (rc != 0) return rc;
    }
    size_t off = (size_t)(ms->cur - ms->buf_start);
    size_t avail = ms->buf_len - off;
    uint64_t rem = ms->end - ms->cur;
    if ((uint64_t)avail > rem) avail = (size_t)rem;
    *ptr_out = ms->raw_buf + off;
    *len_out = avail;
    ms->cur += avail;
    return 1;
}

ssize_t dav_merkle_read(dav_merkle *ms, void *out, size_t cap) {
    if (!ms || cap == 0 || ms->cur >= ms->end) return 0;
    if (ms->buf_len == 0 || ms->cur < ms->buf_start || ms->cur >= ms->buf_start + ms->buf_len) {
        int rc = merkle_fill(ms, 1);
        if (rc != 0) return rc;
    }
    size_t off = (size_t)(ms->cur - ms->buf_start);
    size_t avail = ms->buf_len - off;
    uint64_t rem = ms->end - ms->cur;
    if ((uint64_t)avail > rem) avail = (size_t)rem;
    if (avail > cap) avail = cap;
    memcpy(out, ms->raw_buf + off, avail);
    ms->cur += avail;
    return (ssize_t)avail;
}

void dav_merkle_close(dav_merkle *ms) {
    if (!ms) return;
    for (int i = 0; i < ms->nfds; i++) {
        if (ms->fds[i] >= 0) close(ms->fds[i]);
        ms->fds[i] = -1;
    }
    if (ms->tree_fd >= 0) {
        close(ms->tree_fd);
        ms->tree_fd = -1;
    }
    free(ms->tree_data);
    ms->tree_data = NULL;
    free(ms->raw_buf);
    ms->raw_buf = NULL;
    ms->nfds = 0;
    ms->buf_len = 0;
    ms->raw_cap = 0;
}

static int merkle_take_fds(dav_merkle *ms, int fds_out[DAV_MAX_REPLICAS]) {
    int n = 0;
    for (int i = 0; i < ms->nfds; i++) {
        if (ms->fds[i] >= 0) {
            fds_out[n++] = ms->fds[i];
            ms->fds[i] = -1;
        }
    }
    return n;
}

static void close_fds(int *fds, int nfds) {
    if (!fds) return;
    for (int i = 0; i < nfds; i++) {
        if (fds[i] >= 0) {
            close(fds[i]);
            fds[i] = -1;
        }
    }
}

/* Whole-file SHA-NI verification over open replica fds[] with optional slice copy to mem_out or
 * fd_out (at fd_out_off) and optional lazy range-v1 publish.
 * Returns 0 on verified match, -1 on corrupt/unreadable replicas, -2 on fd_out write error (errno set). */
static int verify_whole_replicas(const char *state_dir, const char *catalog, const char *sha,
                                 uint64_t obj_size, uint64_t start, uint64_t length,
                                 const int *fds, int nfds, void *mem_out, int fd_out,
                                 uint64_t fd_out_off, int try_lazy_publish, int force_publish) {
    if (obj_size == 0) {
        static const char empty_sha[] = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";
        return strcmp(sha, empty_sha) == 0 ? 0 : -1;
    }
    if (!fds || nfds <= 0) return -1;

    unsigned char stack_buf[OKD_BLOCK_BYTES];
    size_t bcap = sizeof stack_buf;
    unsigned char *heap = obj_size > sizeof stack_buf ? malloc(256 * 1024) : NULL;
    unsigned char *buf = heap ? (bcap = 256 * 1024, heap) : stack_buf;

    int do_publish = try_lazy_publish && state_dir && catalog &&
                     obj_size <= (uint64_t)OKD_RANGE_LAZY_LIMIT &&
                     (force_publish || !range_sidecar_exists(state_dir, catalog, sha));
    uint64_t end = start + length;
    int verified = 0;
    int write_err = 0;

    for (int i = 0; i < nfds && !verified; i++) {
        int fd = fds[i];
        if (fd < 0) continue;
        okd_sha h;
        sha_init(&h);
        okd_range_builder build;
        memset(&build, 0, sizeof build);
        if (do_publish) build.limit = (long long)obj_size;

        uint64_t pos = 0;
        int ok = 1;
        while (pos < obj_size) {
            size_t want = obj_size - pos < bcap ? (size_t)(obj_size - pos) : bcap;
            ssize_t r = pread(fd, buf, want, (off_t)pos);
            if (r < 0 && errno == EINTR) continue;
            if (r <= 0) { ok = 0; break; }
            sha_update(&h, buf, (size_t)r);
            if (build.limit) range_feed(&build, buf, (size_t)r);
            if (length > 0) {
                uint64_t lo = pos < start ? start : pos;
                uint64_t hi = pos + (uint64_t)r > end ? end : pos + (uint64_t)r;
                if (lo < hi) {
                    const unsigned char *src = buf + (size_t)(lo - pos);
                    size_t cnt = (size_t)(hi - lo);
                    if (mem_out) {
                        memcpy((unsigned char *)mem_out + (size_t)(lo - start), src, cnt);
                    } else if (fd_out >= 0) {
                        if (pwrite_full(fd_out, src, cnt, fd_out_off + (lo - start)) != 0) {
                            write_err = errno ? errno : EIO;
                            ok = 0;
                            break;
                        }
                    }
                }
            }
            pos += (uint64_t)r;
        }
        if (write_err) {
            range_discard(&build);
            break;
        }
        if (ok && pos == obj_size) {
            unsigned char extra;
            ssize_t tail;
            do { tail = pread(fd, &extra, 1, (off_t)obj_size); } while (tail < 0 && errno == EINTR);
            char got[OKD_SHA_HEX + 1];
            sha_final_hex(&h, got);
            if (tail == 0 && strcmp(got, sha) == 0) {
                verified = 1;
                if (build.limit)
                    range_publish(&build, state_dir, catalog, sha, (long long)obj_size, LLONG_MAX);
            }
        }
        range_discard(&build);
    }

    free(heap);
    if (write_err) {
        errno = write_err;
        return -2;
    }
    return verified ? 0 : -1;
}

int dav_read_verified_mem(const char *state_dir, const char *catalog, const char *sha, uint64_t obj_size,
                          uint64_t start, uint64_t length, int *fds, int nfds, void *mem_out) {
    if (length > obj_size || start > obj_size - length) {
        close_fds(fds, nfds);
        return -1;
    }
    if (length == 0) {
        static const char empty_sha[] = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";
        int ok = obj_size > 0 || strcmp(sha, empty_sha) == 0;
        close_fds(fds, nfds);
        return ok ? 0 : -1;
    }
    /* For small whole-file reads (<= 64 KiB, i.e. 1 block), whole-file SHA-NI avoids opening
     * .root/.tree sidecars completely (0 extra syscalls) and verifies the canonical sha256 directly!
     * For partial ranges or larger files, use Merkle range-v1 streaming first. */
    int merkle_tried = 0;
    if (start > 0 || length < obj_size || obj_size > DAV_MERKLE_BLOCK) {
        merkle_tried = 1;
        dav_merkle ms;
        if (dav_merkle_open(&ms, state_dir, catalog, sha, obj_size, start, length, fds, nfds) == 0) {
            uint64_t got = 0;
            ssize_t r = 1;
            while (got < length) {
                r = dav_merkle_read(&ms, (unsigned char *)mem_out + got, (size_t)(length - got));
                if (r <= 0) break;
                got += (uint64_t)r;
            }
            if (r >= 0 && got == length) {
                dav_merkle_close(&ms);
                return 0;
            }
            if (r == -2) {
                /* Mid-stream Merkle tree corruption: recover remaining replica fds and fall back. */
                int rem[DAV_MAX_REPLICAS];
                int nrem = merkle_take_fds(&ms, rem);
                dav_merkle_close(&ms);
                int rc = verify_whole_replicas(state_dir, catalog, sha, obj_size, start, length,
                                               rem, nrem, mem_out, -1, 0, 1, 1);
                close_fds(rem, nrem);
                return rc == 0 ? 0 : -1;
            }
            dav_merkle_close(&ms);
            return -1;
        }
    }
    int rc = verify_whole_replicas(state_dir, catalog, sha, obj_size, start, length,
                                   fds, nfds, mem_out, -1, 0, obj_size > DAV_MERKLE_BLOCK, merkle_tried);
    close_fds(fds, nfds);
    return rc == 0 ? 0 : -1;
}

int dav_verify_hash_only(const char *state_dir, const char *catalog, const char *sha, uint64_t obj_size,
                         int *fds, int nfds) {
    int rc = verify_whole_replicas(state_dir, catalog, sha, obj_size, 0, 0, fds, nfds, NULL, -1, 0, 0, 0);
    close_fds(fds, nfds);
    return rc == 0 ? 0 : -1;
}

static void set_err(char code[48], char msg[200], const char *c, const char *m) {
    if (code) snprintf(code, 48, "%s", c);
    if (msg) snprintf(msg, 200, "%s", m ? m : "");
}

int dav_stage_verified_fd(app *a, const char *state_dir, const char *catalog, const char *sha,
                          uint64_t obj_size, uint64_t start, uint64_t length, uint64_t sparse_full_size,
                          int use_memfd, int *fds, int nfds, int *fd_out, long long *reserved_out,
                          char err_code[48], char err_msg[200]) {
    *fd_out = -1;
    if (reserved_out) *reserved_out = -1;
    if (length > obj_size || start > obj_size - length || length > (uint64_t)LLONG_MAX) {
        close_fds(fds, nfds);
        set_err(err_code, err_msg, "too_large", "file is larger than this server stages");
        return -1;
    }

    char sdir[PATH_MAX];
    if (du_stage_dir(a, sdir, sizeof sdir)) {
        close_fds(fds, nfds);
        set_err(err_code, err_msg, "io_error", "cannot prepare a staging directory");
        return -1;
    }

    if (length == 0) {
        static const char empty_sha[] = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";
        close_fds(fds, nfds);
        if (obj_size == 0 && strcmp(sha, empty_sha) != 0) {
            set_err(err_code, err_msg, "corrupt", "empty object hash mismatch");
            return -1;
        }
        int fd = du_open_memfd(a);
        if (fd < 0) {
            set_err(err_code, err_msg, "io_error", "cannot create staging file");
            return -1;
        }
        if (sparse_full_size > 0 && ftruncate(fd, (off_t)sparse_full_size) != 0) {
            close(fd);
            set_err(err_code, err_msg, "io_error", "cannot size staging file");
            return -1;
        }
        *fd_out = fd;
        return 0;
    }

    long long resv = -1;
    if (reserved_out) {
        char bcode[48] = "", bmsg[200] = "";
        if (app_transfer_acquire(a, sdir, (long long)length, 0, NULL, bcode, sizeof bcode, bmsg, sizeof bmsg)) {
            close_fds(fds, nfds);
            set_err(err_code, err_msg, bcode[0] ? bcode : "no_space",
                    bmsg[0] ? bmsg : "not enough local temp space");
            return -1;
        }
        resv = (long long)length;
    }

    int out_fd = use_memfd ? du_open_memfd(a) : du_open_anon_tmp(a);
    if (out_fd < 0) {
        int er = errno;
        close_fds(fds, nfds);
        if (resv >= 0) app_transfer_release(a, resv, 0);
        set_err(err_code, err_msg, er == ENOSPC || er == EDQUOT ? "no_space" : "io_error",
                "cannot create staging file");
        return -1;
    }

    uint64_t write_off = sparse_full_size > 0 ? start : 0;
    if (sparse_full_size > 0 && ftruncate(out_fd, (off_t)sparse_full_size) != 0) {
        int er = errno;
        close(out_fd);
        close_fds(fds, nfds);
        if (resv >= 0) app_transfer_release(a, resv, 0);
        set_err(err_code, err_msg, er == ENOSPC || er == EDQUOT ? "no_space" : "io_error",
                "cannot size sparse staging file");
        return -1;
    }

    /* Fast path for small whole-file payloads (<= 64 KiB, single block): verify straight into
     * a stack/heap buffer via whole-file SHA-NI, then one pwrite (no .root/.tree open needed). */
    if (start == 0 && length == obj_size && length <= DAV_MERKLE_BLOCK) {
        unsigned char buf[DAV_MERKLE_BLOCK];
        int ok = verify_whole_replicas(state_dir, catalog, sha, obj_size, 0, length,
                                       fds, nfds, buf, -1, 0, 0, 0);
        close_fds(fds, nfds);
        if (ok != 0) {
            close(out_fd);
            if (resv >= 0) app_transfer_release(a, resv, 0);
            set_err(err_code, err_msg, "corrupt", "all replicas failed verification");
            return -1;
        }
        int wr = pwrite_full(out_fd, buf, (size_t)length, write_off);
        int er = errno;
        if (wr != 0) {
            close(out_fd);
            if (resv >= 0) app_transfer_release(a, resv, 0);
            set_err(err_code, err_msg, er == ENOSPC || er == EDQUOT ? "no_space" : "io_error",
                    "cannot write verified payload");
            return -1;
        }
        *fd_out = out_fd;
        if (reserved_out) *reserved_out = resv;
        return 0;
    }

    /* Try verified Merkle range-v1 streaming first (256 KiB zero-copy batches, SHA-NI, per-block failover). */
    dav_merkle ms;
    int fallback_fds[DAV_MAX_REPLICAS];
    int nfallback = 0;
    int *use_fds = fds;
    int use_nfds = nfds;
    if (dav_merkle_open(&ms, state_dir, catalog, sha, obj_size, start, length, fds, nfds) == 0) {
        uint64_t written = 0;
        int werr = 0;
        int rc = 1;
        while (written < length) {
            const unsigned char *ptr = NULL;
            size_t clen = 0;
            rc = dav_merkle_next_chunk(&ms, &ptr, &clen);
            if (rc <= 0) break;
            if (pwrite_full(out_fd, ptr, clen, write_off + written) != 0) {
                werr = errno ? errno : EIO;
                break;
            }
            written += clen;
        }
        if (!werr && rc >= 0 && written == length) {
            dav_merkle_close(&ms);
            *fd_out = out_fd;
            if (reserved_out) *reserved_out = resv;
            return 0;
        }
        if (!werr && rc == -2) {
            /* Mid-stream Merkle tree corruption: fall back to whole-file SHA-NI verification. */
            nfallback = merkle_take_fds(&ms, fallback_fds);
            dav_merkle_close(&ms);
            use_fds = fallback_fds;
            use_nfds = nfallback;
            if (sparse_full_size == 0 && ftruncate(out_fd, 0) != 0) {
                close(out_fd);
                close_fds(use_fds, use_nfds);
                if (resv >= 0) app_transfer_release(a, resv, 0);
                set_err(err_code, err_msg, "io_error", "cannot reset staging file");
                return -1;
            }
        } else {
            dav_merkle_close(&ms);
            close(out_fd);
            if (resv >= 0) app_transfer_release(a, resv, 0);
            if (werr)
                set_err(err_code, err_msg, werr == ENOSPC || werr == EDQUOT ? "no_space" : "io_error",
                        "cannot write verified stream");
            else
                set_err(err_code, err_msg, "corrupt", "verified stream failed");
            return -1;
        }
    }

    /* Fallback: whole-file SHA-NI verification from open replicas + lazy range-v1 publish. */
    int rc = verify_whole_replicas(state_dir, catalog, sha, obj_size, start, length,
                                   use_fds, use_nfds, NULL, out_fd, write_off, 1, 1);
    int er = errno;
    close_fds(use_fds, use_nfds);
    if (rc != 0) {
        close(out_fd);
        if (resv >= 0) app_transfer_release(a, resv, 0);
        if (rc == -2)
            set_err(err_code, err_msg, er == ENOSPC || er == EDQUOT ? "no_space" : "io_error",
                    "cannot write verified payload");
        else
            set_err(err_code, err_msg, "corrupt", "all replicas failed verification");
        return -1;
    }

    *fd_out = out_fd;
    if (reserved_out) *reserved_out = resv;
    return 0;
}

/* ---------------- asynchronous verified Merkle streaming (ok_res_stream) ---------------- */

#ifdef OK_HAS_RES_STREAM

#define DAV_STREAM_SOCKBUF (256 * 1024)
#define DAV_STREAM_STALL_DEFAULT_MS 60000u
#define DAV_STREAM_POLL_MS 250
#define DAV_STREAM_SHUTDOWN_SEC 5

static pthread_mutex_t g_stream_mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t g_stream_cv = PTHREAD_COND_INITIALIZER;
static int g_stream_active;
static int g_stream_stop;

typedef struct {
    dav_merkle ms;         /* owns replica fds, tree_fd / tree_data, raw_buf */
    int write_fd;          /* AF_UNIX SOCK_STREAM write end, O_NONBLOCK */
    uint64_t total_len;    /* exact Content-Length committed to OkCore */
    unsigned stall_ms;     /* max stall without write progress before abort */
} dav_stream_prod;

static uint64_t stream_mono_ms(void) {
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0) return 0;
    return (uint64_t)ts.tv_sec * 1000ULL + (uint64_t)(ts.tv_nsec / 1000000L);
}

static void stream_release_slot(void) {
    pthread_mutex_lock(&g_stream_mu);
    if (g_stream_active > 0) g_stream_active--;
    pthread_cond_broadcast(&g_stream_cv);
    pthread_mutex_unlock(&g_stream_mu);
}

#if !defined(SOCK_CLOEXEC) || !defined(SOCK_NONBLOCK)
static int stream_set_nonblock(int fd) {
    int fl = fcntl(fd, F_GETFL, 0);
    if (fl < 0) return -1;
    return fcntl(fd, F_SETFL, fl | O_NONBLOCK);
}
#endif

static int stream_open_socketpair(int sv[2]) {
    sv[0] = sv[1] = -1;
#if defined(SOCK_CLOEXEC) && defined(SOCK_NONBLOCK)
    if (socketpair(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC | SOCK_NONBLOCK, 0, sv) != 0) return -1;
#else
    if (socketpair(AF_UNIX, SOCK_STREAM, 0, sv) != 0) return -1;
    if (fcntl(sv[0], F_SETFD, FD_CLOEXEC) != 0 || fcntl(sv[1], F_SETFD, FD_CLOEXEC) != 0 ||
        stream_set_nonblock(sv[0]) != 0 || stream_set_nonblock(sv[1]) != 0) {
        close(sv[0]);
        close(sv[1]);
        sv[0] = sv[1] = -1;
        return -1;
    }
#endif
    int buf_sz = DAV_STREAM_SOCKBUF;
    (void)setsockopt(sv[1], SOL_SOCKET, SO_SNDBUF, &buf_sz, sizeof buf_sz);
    (void)setsockopt(sv[0], SOL_SOCKET, SO_RCVBUF, &buf_sz, sizeof buf_sz);
#ifdef SO_NOSIGPIPE
    int one = 1;
    (void)setsockopt(sv[1], SOL_SOCKET, SO_NOSIGPIPE, &one, sizeof one);
#endif
    return 0;
}

static int stream_send_chunk(int fd, const unsigned char *buf, size_t len, unsigned stall_ms) {
    size_t off = 0;
    uint64_t last_progress = stream_mono_ms();
    int send_flags = MSG_DONTWAIT;
#ifdef MSG_NOSIGNAL
    send_flags |= MSG_NOSIGNAL;
#endif
    while (off < len) {
        if (__atomic_load_n(&g_stream_stop, __ATOMIC_ACQUIRE)) return -1;
        ssize_t w = send(fd, buf + off, len - off, send_flags);
        if (w > 0) {
            off += (size_t)w;
            last_progress = stream_mono_ms();
            continue;
        }
        if (w == 0) return -1;
        if (errno == EINTR) continue;
        if (errno != EAGAIN && errno != EWOULDBLOCK) return -1;

        uint64_t now = stream_mono_ms();
        uint64_t elapsed = now >= last_progress ? now - last_progress : 0;
        if (elapsed >= stall_ms) return -1;
        uint64_t rem = stall_ms - elapsed;
        int wait_ms = rem > DAV_STREAM_POLL_MS ? DAV_STREAM_POLL_MS : (int)rem;
        if (wait_ms < 1) wait_ms = 1;

        struct pollfd pfd;
        pfd.fd = fd;
        pfd.events = POLLOUT;
        pfd.revents = 0;
        int pr = poll(&pfd, 1, wait_ms);
        if (pr < 0) {
            if (errno == EINTR) continue;
            return -1;
        }
        if (pr > 0 && (pfd.revents & (POLLERR | POLLHUP | POLLNVAL))) return -1;
    }
    return 0;
}

static void *stream_producer_main(void *arg) {
    dav_stream_prod *p = arg;
    uint64_t sent = 0;
    while (sent < p->total_len) {
        if (__atomic_load_n(&g_stream_stop, __ATOMIC_ACQUIRE)) break;
        const unsigned char *ptr = NULL;
        size_t clen = 0;
        int rc = dav_merkle_next_chunk(&p->ms, &ptr, &clen);
        if (rc <= 0) break; /* 0 = EOF, <0 = verification/IO failure -> fail closed */
        if (clen > p->total_len - sent) break; /* defensive bound: never exceed Content-Length */
        if (stream_send_chunk(p->write_fd, ptr, clen, p->stall_ms) != 0) break;
        sent += clen;
    }
    close(p->write_fd);
    dav_merkle_close(&p->ms);
    free(p);
    stream_release_slot();
    return NULL;
}

int dav_stream_serve_full(ok_response *res, const char *state_dir, const char *catalog,
                          const char *sha, uint64_t obj_size, const char *mime,
                          const dav_stream_hdr *hdrs, size_t nhdrs,
                          unsigned stall_ms, int *fds, int nfds) {
    if (!res || !mime || !fds || nfds <= 0 || obj_size < DAV_STREAM_MIN_SIZE ||
        obj_size > DAV_MERKLE_MAX_SIZE)
        return 1;

    pthread_mutex_lock(&g_stream_mu);
    if (__atomic_load_n(&g_stream_stop, __ATOMIC_ACQUIRE) ||
        g_stream_active >= DAV_STREAM_MAX_PRODUCERS) {
        pthread_mutex_unlock(&g_stream_mu);
        close_fds(fds, nfds);
        return -1;
    }
    g_stream_active++;
    pthread_mutex_unlock(&g_stream_mu);

    dav_stream_prod *p = calloc(1, sizeof *p);
    if (!p) {
        stream_release_slot();
        close_fds(fds, nfds);
        return -1;
    }
    p->write_fd = -1;

    /* Pre-verify initial Merkle batch before touching res; leaves fds[] open on fallback. */
    if (dav_merkle_open(&p->ms, state_dir, catalog, sha, obj_size, 0, obj_size, fds, nfds) != 0) {
        free(p);
        stream_release_slot();
        return 1;
    }

    int sv[2];
    if (stream_open_socketpair(sv) != 0) {
        dav_merkle_close(&p->ms);
        free(p);
        stream_release_slot();
        return -1;
    }

    int s_rc = ok_res_stream(res, 200, sv[0], (unsigned long long)obj_size, mime);
    close(sv[0]);
    if (s_rc != 0) {
        close(sv[1]);
        dav_merkle_close(&p->ms);
        free(p);
        stream_release_slot();
        return -2;
    }

    for (size_t i = 0; i < nhdrs; i++) {
        if (!hdrs[i].name || !hdrs[i].value) continue;
        if (ok_res_header(res, hdrs[i].name, hdrs[i].value) != 0) {
            close(sv[1]);
            dav_merkle_close(&p->ms);
            free(p);
            stream_release_slot();
            return -2;
        }
    }

    p->write_fd = sv[1];
    p->total_len = obj_size;
    p->stall_ms = stall_ms ? stall_ms : DAV_STREAM_STALL_DEFAULT_MS;

    pthread_attr_t attr;
    int trc = pthread_attr_init(&attr);
    if (trc == 0) {
        pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED);
        pthread_t th;
        trc = pthread_create(&th, &attr, stream_producer_main, p);
        pthread_attr_destroy(&attr);
    }
    if (trc != 0) {
        close(p->write_fd);
        dav_merkle_close(&p->ms);
        free(p);
        stream_release_slot();
        return -1;
    }
    return 0;
}

void dav_stream_shutdown(void) {
    __atomic_store_n(&g_stream_stop, 1, __ATOMIC_RELEASE);
    struct timespec until;
    clock_gettime(CLOCK_REALTIME, &until);
    until.tv_sec += DAV_STREAM_SHUTDOWN_SEC;
    pthread_mutex_lock(&g_stream_mu);
    while (g_stream_active > 0) {
        if (pthread_cond_timedwait(&g_stream_cv, &g_stream_mu, &until) == ETIMEDOUT) break;
    }
    pthread_mutex_unlock(&g_stream_mu);
}

#else /* Prior OkCore SDK without ok_res_stream: fall back cleanly to staged responses. */

int dav_stream_serve_full(ok_response *res, const char *state_dir, const char *catalog,
                          const char *sha, uint64_t obj_size, const char *mime,
                          const dav_stream_hdr *hdrs, size_t nhdrs,
                          unsigned stall_ms, int *fds, int nfds) {
    (void)res;
    (void)state_dir;
    (void)catalog;
    (void)sha;
    (void)obj_size;
    (void)mime;
    (void)hdrs;
    (void)nhdrs;
    (void)stall_ms;
    (void)fds;
    (void)nfds;
    return 1;
}

void dav_stream_shutdown(void) {}

#endif
