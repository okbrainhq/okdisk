/* dav_stream.h - verified Merkle (range-v1) streaming reader and whole-file SHA-NI fallback
 * for native WebDAV and the OKPhotos direct API (mirrors linux/dav/stream.go and core_bridge.c).
 *
 * Security / integrity invariant: no unverified byte is ever returned to callers or staged into a
 * returned file descriptor. Replica I/O or digest mismatches trigger transparent failover to the
 * next open replica; if all replicas fail, an error is returned. */
#ifndef NATIVE_DAV_STREAM_H
#define NATIVE_DAV_STREAM_H

#include "app.h"
#include <stddef.h>
#include <stdint.h>
#include <sys/types.h>

#define DAV_MAX_REPLICAS 16
#define DAV_MERKLE_BLOCK 65536u
#define DAV_MERKLE_DEPTH 19
#define DAV_MERKLE_READ_BLOCKS 4u
#define DAV_MERKLE_MAX_SIZE ((uint64_t)DAV_MERKLE_BLOCK << DAV_MERKLE_DEPTH) /* 32 GiB */
#define DAV_MERKLE_MEM_TREE_CAP (4u << 20)                                   /* 4 MiB -> covers up to 4 GiB */
#define DAV_STREAM_MIN_SIZE (1ULL << 20)                                     /* 1 MiB -> ok_res_stream threshold */
#define DAV_STREAM_MAX_PRODUCERS 16                                          /* cap concurrent streaming producers */

typedef struct {
    int fds[DAV_MAX_REPLICAS];
    int nfds;
    int active;
    int tree_fd;
    unsigned char *tree_data;
    size_t tree_len;
    uint64_t base;
    unsigned char root[32];
    struct {
        uint64_t node;
        unsigned char digest[32];
    } siblings[DAV_MERKLE_DEPTH];
    uint64_t obj_size;
    uint64_t cur;
    uint64_t end;
    unsigned char *raw_buf;
    size_t raw_cap;
    uint64_t buf_start;
    size_t buf_len;
} dav_merkle;

/* Open a hardware-accelerated Merkle stream over already-open replica fds[0..nfds-1].
 * Pre-verifies the first batch before returning 0 so corrupt sidecars or replicas fail before
 * HTTP headers are sent.
 * Ownership: on 0 (success), takes ownership of fds and sets fds[i] = -1. On -1 (fallback
 * needed: missing/corrupt range-v1 sidecar or pre-verify failure), leaves fds[0..nfds-1] open
 * and untouched so the caller can fall back to whole-file verification. */
int dav_merkle_open(dav_merkle *ms, const char *state_dir, const char *catalog, const char *sha,
                    uint64_t obj_size, uint64_t start, uint64_t length, int *fds, int nfds);

/* Read up to cap verified bytes. Returns >0 bytes read, 0 on EOF, -1 on replica/IO failure,
 * -2 on Merkle tree proof corruption (caller may fall back to whole-file verify if fds remain). */
ssize_t dav_merkle_read(dav_merkle *ms, void *out, size_t cap);

/* Zero-copy chunk view into the next verified batch (valid until next call or close).
 * Returns >0 (*ptr_out, *len_out set), 0 on EOF, -1 on replica/IO failure, -2 on tree proof error. */
int dav_merkle_next_chunk(dav_merkle *ms, const unsigned char **ptr_out, size_t *len_out);

void dav_merkle_close(dav_merkle *ms);

/* Verify and read [start, start+length) into mem_out[length] using Merkle streaming first, then
 * whole-file SHA-NI fallback (with lazy range-v1 publish when unindexed). Always closes fds[].
 * Returns 0 on success, -1 on corrupt/unreadable replicas. */
int dav_read_verified_mem(const char *state_dir, const char *catalog, const char *sha, uint64_t obj_size,
                          uint64_t start, uint64_t length, int *fds, int nfds, void *mem_out);

/* Stream-verify an entire object against its catalog sha256 using hardware SHA-NI directly from
 * open replica fds (with failover; zero disk staging, zero full-file memory buffer). Always closes
 * fds[]. Returns 0 on verified match, -1 on corrupt/unreadable replicas. */
int dav_verify_hash_only(const char *state_dir, const char *catalog, const char *sha, uint64_t obj_size,
                         int *fds, int nfds);

/* Verify [start, start+length) from open replica fds[] into a private unlinked regular fd (either
 * memfd for small payloads or unlinked O_TMPFILE under RUN/dav without fsync), holding
 * transfer-budget reservation for `reserve_bytes` when `reserved_out` is non-NULL.
 * When sparse_full_size > 0, the returned fd is truncated to sparse_full_size and verified bytes
 * are written at `start` (for zero-overhead HTTP 206 Range replies via ok_res_file).
 * Always closes fds[]. Returns 0 on success, -1 with err_code/err_msg set. */
int dav_stage_verified_fd(app *a, const char *state_dir, const char *catalog, const char *sha,
                          uint64_t obj_size, uint64_t start, uint64_t length, uint64_t sparse_full_size,
                          int use_memfd, int *fds, int nfds, int *fd_out, long long *reserved_out,
                          char err_code[48], char err_msg[200]);

typedef struct {
    const char *name;
    const char *value;
} dav_stream_hdr;

/* Serve a large (>= DAV_STREAM_MIN_SIZE) full [0, obj_size) object asynchronously via
 * ok_res_stream() backed by a bounded AF_UNIX socketpair producer reading verified Merkle chunks
 * via dav_merkle_next_chunk(). Pre-verifies the initial batch before setting HTTP headers; any
 * later verification/IO error fails closed by closing the write end short of Content-Length.
 * The background producer owns only its dav_merkle handle and write fd (never accesses app/req).
 *
 * Returns:
 *   0  - response + hdrs[] set and producer running (fds[] taken and set to -1)
 *   1  - fallback needed (< DAV_STREAM_MIN_SIZE, prior SDK without OK_HAS_RES_STREAM, missing/
 *        corrupt range-v1 sidecar, pre-verify failure, or > DAV_MERKLE_MAX_SIZE); fds[] left open
 *        and untouched, res untouched
 *  -1  - busy (concurrent producer cap reached, shutdown in progress, or resource limit); fds[]
 *        closed and set to -1, caller should answer 503 / offline
 *  -2  - response setter error after touching res; fds[] closed and set to -1 */
int dav_stream_serve_full(ok_response *res, const char *state_dir, const char *catalog,
                          const char *sha, uint64_t obj_size, const char *mime,
                          const dav_stream_hdr *hdrs, size_t nhdrs,
                          unsigned stall_ms, int *fds, int nfds);

/* Cancel any active stream producers and wait (bounded) for them to exit cleanly at shutdown. */
void dav_stream_shutdown(void);

#endif
