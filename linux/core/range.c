/* Optional Merkle index. The trusted state anchor is separate from the tree:
 * SHA256(domain || catalog ID || whole-object SHA || decimal size || binary tree root).
 * Tree nodes are 32 bytes in heap order (node 1 at offset 0), padded to a power of
 * two with zero digests. Leaf and internal-node domains are distinct. A missing,
 * partial, or invalid file conveys no authority. See linux/testing/RANGE-READ.md. */
#include "okd.h"
#include <errno.h>
#include <fcntl.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

#define RANGE_PUBLISH_LIMIT ((long long)OKD_BLOCK_BYTES << OKD_RANGE_DEPTH)

static void start_hash(okd_sha *h, unsigned char domain) {
    sha_init(h);
    sha_update(h, &domain, 1);
}

static void parent_hash(const unsigned char left[32], const unsigned char right[32], unsigned char out[32]) {
    okd_sha h;
    start_hash(&h, 1);
    sha_update(&h, left, 32);
    sha_update(&h, right, 32);
    sha_final(&h, out);
}

static void anchor_hash(const char *catalog, const char *object, long long size,
                        const unsigned char root[32], unsigned char out[32]) {
    okd_sha h;
    char identity[OKD_ID_HEX + OKD_SHA_HEX + 48];
    int n = snprintf(identity, sizeof identity, "okdisk-range-v1:%s:%s:%lld:", catalog, object, size);
    sha_init(&h);
    sha_update(&h, identity, (size_t)n);
    sha_update(&h, root, 32);
    sha_final(&h, out);
}

void range_discard(okd_range_builder *b) {
    free(b->leaves);
    memset(b, 0, sizeof *b);
}

static int save_leaf(okd_range_builder *b) {
    if (b->count == b->capacity) {
        size_t cap = b->capacity ? b->capacity * 2 : 16;
        void *p = realloc(b->leaves, cap * sizeof *b->leaves);
        if (!p) { range_discard(b); return -1; }
        b->leaves = p;
        b->capacity = cap;
    }
    sha_final(&b->block, b->leaves[b->count++]);
    b->used = 0;
    return 0;
}

void range_feed(okd_range_builder *b, const void *data, size_t n) {
    if (!b->limit) return;
    if (b->total + (long long)n > b->limit || b->total + (long long)n > RANGE_PUBLISH_LIMIT) {
        range_discard(b);
        return;
    }
    b->total += (long long)n;
    const unsigned char *p = data;
    while (n) {
        if (!b->used) start_hash(&b->block, 0);
        size_t take = OKD_BLOCK_BYTES - b->used;
        if (take > n) take = n;
        sha_update(&b->block, p, take);
        b->used += take;
        p += take;
        n -= take;
        if (b->used == OKD_BLOCK_BYTES && save_leaf(b)) break;
    }
}

static size_t tree_base(long long size) {
    if (size <= 0 || size > RANGE_PUBLISH_LIMIT) return 0;
    size_t base = 1, count = (size_t)((size + OKD_BLOCK_BYTES - 1) / OKD_BLOCK_BYTES);
    while (base < count) base *= 2;
    return base;
}

static int hex_id(const char *id, size_t len) {
    return strlen(id) == len && strspn(id, "0123456789abcdef") == len;
}

static int index_dir(const char *state, const char *catalog, const char *object, int create) {
    if (!hex_id(catalog, OKD_ID_HEX) || !hex_id(object, OKD_SHA_HEX)) return -1;
    char shard[] = {object[0], object[1], 0};
    const char *const parts[] = {"range-v1", catalog, shard};
    int fd = open(state, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    for (size_t i = 0; fd >= 0 && i < sizeof parts / sizeof *parts; i++) {
        if (create) {
            if (mkdirat(fd, parts[i], 0700) == 0) (void)fsync(fd);
            else if (errno != EEXIST) { close(fd); return -1; }
        }
        int sub = openat(fd, parts[i], O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
        close(fd);
        fd = sub;
        if (fd >= 0) {
            struct stat st;
            if (fstat(fd, &st) || st.st_uid != geteuid() || (st.st_mode & 0022)) {
                close(fd);
                return -1;
            }
        }
    }
    return fd;
}

static int publish_file(int dir, const char *name, const void *data, size_t n) {
    char token[OKD_ID_HEX + 1], tmp[48];
    okd_err err = {0};
    if (okd_random_id(token, &err)) return -1;
    snprintf(tmp, sizeof tmp, ".%s.tmp", token);
    int fd = openat(dir, tmp, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, 0600);
    if (fd < 0) return -1;
    int rc = write_all(fd, data, n) || fchmod(fd, 0400) || fsync(fd);
    if (close(fd)) rc = -1;
    if (!rc && !renameat(dir, tmp, dir, name)) return 0;
    unlinkat(dir, tmp, 0);
    return -1;
}

void range_publish(okd_range_builder *b, const char *state, const char *catalog, const char *object,
                   long long size, long long file_limit) {
    size_t base = tree_base(size);
    if (!base || !b->limit || b->total != size || (2 * base - 1) * 32 > file_limit) return;
    if (b->used && save_leaf(b)) return;
    int dir = index_dir(state, catalog, object, 1);
    if (dir < 0) return;
    unsigned char (*tree)[32] = calloc(2 * base, sizeof *tree);
    if (tree) {
        memcpy(tree + base, b->leaves, b->count * sizeof *tree);
        for (size_t i = base - 1; i; i--) parent_hash(tree[2*i], tree[2*i+1], tree[i]);
        unsigned char anchor[32];
        anchor_hash(catalog, object, size, tree[1], anchor);
        char name[OKD_SHA_HEX + 6];
        snprintf(name, sizeof name, "%s.tree", object);
        /* Concurrent lazy publishers have independently verified the same object and
         * publish identical files. A crash between renames only loses the optimization. */
        if (!publish_file(dir, name, tree[1], (2 * base - 1) * sizeof *tree)) {
            snprintf(name, sizeof name, "%s.root", object);
            if (!publish_file(dir, name, anchor, sizeof anchor)) (void)fsync(dir);
        }
        free(tree);
    }
    close(dir);
}

static int open_exact(int dir, const char *name, off_t size) {
    int fd = openat(dir, name, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
    if (fd < 0) return -1;
    struct stat st;
    if (fstat(fd, &st) || !S_ISREG(st.st_mode) || st.st_size != size) { close(fd); return -1; }
    return fd;
}

static int read_node(int fd, off_t offset, unsigned char out[32], long long *bytes) {
    size_t done = 0;
    while (done < 32) {
        ssize_t n = pread(fd, out + done, 32 - done, offset + (off_t)done);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) return -1;
        done += (size_t)n;
        *bytes += n;
    }
    return 0;
}

void range_open(okd_range_index *idx, const char *state, const char *catalog, const char *object, long long size) {
    idx->base = tree_base(size);
    if (!idx->base) return;
    int dir = index_dir(state, catalog, object, 0);
    if (dir < 0) return;
    char name[OKD_SHA_HEX + 6];
    snprintf(name, sizeof name, "%s.root", object);
    int anchor = open_exact(dir, name, 32);
    if (anchor >= 0) {
        unsigned char expected[32], actual[32];
        snprintf(name, sizeof name, "%s.tree", object);
        idx->fd = open_exact(dir, name, (off_t)((2 * idx->base - 1) * 32));
        if (idx->fd >= 0) {
            if (read_node(anchor, 0, expected, &idx->bytes_read) ||
                read_node(idx->fd, 0, idx->root, &idx->bytes_read)) range_close(idx);
            else {
                anchor_hash(catalog, object, size, idx->root, actual);
                if (memcmp(expected, actual, 32)) range_close(idx);
            }
        }
        close(anchor);
    }
    close(dir);
}

void range_close(okd_range_index *idx) {
    if (idx->fd >= 0) close(idx->fd);
    idx->fd = -1;
}

int range_leaf(okd_range_index *idx, size_t block, unsigned char out[32]) {
    size_t node = idx->base + block;
    unsigned char hash[32];
    if (read_node(idx->fd, (off_t)((node - 1) * 32), out, &idx->bytes_read)) return -1;
    memcpy(hash, out, sizeof hash);
    /* Adjacent leaves share most siblings. Cache only within this request, never
     * across opens; proofs must still reach the trusted root for every block. */
    for (size_t level = 0; node > 1; node /= 2, level++) {
        size_t other = node ^ 1;
        unsigned char *sibling = idx->siblings[level].digest;
        if (idx->siblings[level].node != other) {
            if (read_node(idx->fd, (off_t)((other - 1) * 32), sibling, &idx->bytes_read)) return -1;
            idx->siblings[level].node = other;
        }
        if (node & 1) parent_hash(sibling, hash, hash);
        else parent_hash(hash, sibling, hash);
    }
    return memcmp(hash, idx->root, 32) ? -1 : 0;
}

int range_block_matches(const void *data, size_t n, const unsigned char want[32]) {
    okd_sha h;
    unsigned char hash[32];
    start_hash(&h, 0);
    sha_update(&h, data, n);
    sha_final(&h, hash);
    return memcmp(hash, want, 32) == 0;
}
