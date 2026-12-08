#include "engine.h"

#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define BLOCK (256 * 1024)
#define MEDIA_SIZE (9 * BLOCK + 421)
#define MEDIA "/cafe\xcc\x81 + ? # %.bin"
#define EXPECT(expr, want) do { \
    long long got_ = (expr), want_ = (want); \
    if (got_ != want_) { fprintf(stderr, "%d: %s got %lld want %lld\n", __LINE__, #expr, got_, want_); exit(1); } \
} while (0)
#define CHECK(expr) EXPECT(!!(expr), 1)

static const unsigned char payload[] = {0, 255, 128, 7, 13, 10, 0, 47, 99, 15};
static const struct timespec times[2] = {{0, 456789123}, {1600123456, 123456789}};

struct page { const char **names; size_t n, used; off_t next; };
static int list_one(void *data, const char *name, const struct stat *st, off_t next)
{
    struct page *p = data;
    if (p->used == p->n) return 1;
    CHECK(!strcmp(p->names[p->used++], name));
    CHECK(S_ISDIR(st->st_mode) || S_ISREG(st->st_mode));
    p->next = next;
    return 0;
}

static void media_at(okfs *e, okfs_handle h, off_t offset, size_t n, size_t expected)
{
    unsigned char b[32];
    CHECK(n <= sizeof(b));
    EXPECT(okfs_read(e, h, b, n, offset), expected);
    for (size_t i = 0; i < expected; ++i) {
        uint64_t j = (uint64_t)offset + i;
        EXPECT(b[i], (j * 17 + (j >> 15)) % 251);
    }
}

static void browse(okfs *e)
{
    const char *a[] = {".", "..", "cafe\xcc\x81 + ? # %.bin"}, *b[] = {"folder", "sibling"};
    struct page p = {a, 3, 0, 0}, q = {b, 2, 0, 0};
    okfs_handle dir, second, f, f2;
    struct stat st;
    EXPECT(okfs_opendir(e, "/", &dir), 0);
    EXPECT(okfs_readdir(e, dir, 0, list_one, &p), 0);
    EXPECT(p.used, 3);
    EXPECT(okfs_readdir(e, dir, p.next, list_one, &q), 0);
    EXPECT(q.used, 2);
    EXPECT(okfs_readdir(e, dir, q.next + 1, list_one, &q), -EINVAL);
    EXPECT(okfs_opendir(e, "/", &second), 0);
    EXPECT(okfs_getattr(e, MEDIA, 0, &st), 0);
    EXPECT(st.st_size, MEDIA_SIZE);
    EXPECT(okfs_getattr(e, "/sibling", 0, &st), 0);
    for (int i = 0; i < 3; ++i) EXPECT(okfs_getattr(e, "/missing", 0, &st), -ENOENT);
    EXPECT(okfs_open(e, MEDIA, O_RDONLY, &f), 0);
    EXPECT(okfs_open(e, MEDIA, O_RDONLY, &f2), 0);
    media_at(e, f, MEDIA_SIZE, 1, 0);
    media_at(e, f, 5, 13, 13);
    media_at(e, f2, 123, 13, 13);
    media_at(e, f2, MEDIA_SIZE - 5, 13, 5);
    media_at(e, f, 3 * BLOCK - 5, 13, 13);
    EXPECT(okfs_release(e, f), 0);
    EXPECT(okfs_release(e, f), -EBADF);
    EXPECT(okfs_release(e, f2), 0);
    EXPECT(okfs_releasedir(e, dir), 0);
    EXPECT(okfs_releasedir(e, second), 0);
}

struct append { okfs *e; okfs_handle h; unsigned char value; };
static void *append(void *arg)
{
    struct append *a = arg;
    for (int i = 0; i < 3; ++i) EXPECT(okfs_write(a->e, a->h, &a->value, 1, 0), 1);
    return NULL;
}

static void write_and_move(okfs *e)
{
    struct stat st;
    struct statvfs space;
    okfs_handle a, b, old, page;
    EXPECT(okfs_statfs(e, &space), 0);
    CHECK(space.f_blocks && space.f_bavail <= space.f_bfree && space.f_bfree <= space.f_blocks);
    EXPECT(okfs_mkdir(e, "/dir with &", 0755), 0);
    EXPECT(okfs_mkdir(e, "/dir with &", 0755), -EEXIST);
    EXPECT(okfs_opendir(e, "/dir with &", &page), 0);
    EXPECT(okfs_create(e, "/dir with &/part", 0644, O_RDWR | O_EXCL, &a), 0);
    EXPECT(okfs_create(e, "/dir with &/part", 0600, O_RDWR | O_EXCL, &b), -EEXIST);
    EXPECT(okfs_open(e, "/dir with &/part", O_RDWR | O_APPEND, &b), 0);
    EXPECT(okfs_write(e, a, payload, sizeof(payload), 4), sizeof(payload));
    EXPECT(okfs_fsync(e, a, 1), 0);
    unsigned char data[32];
    EXPECT(okfs_read(e, b, data, sizeof(data), 0), 4 + sizeof(payload));
    CHECK(!memcmp(data, "\0\0\0\0", 4) && !memcmp(data + 4, payload, sizeof(payload)));
    EXPECT(okfs_truncate(e, "/wrong-path-ignored", a, 4 + sizeof(payload)), 0);
    EXPECT(okfs_truncate(e, NULL, a, 1), 0);
    EXPECT(okfs_write(e, a, payload, sizeof(payload), 0), sizeof(payload));
    EXPECT(okfs_release(e, a), 0);
    EXPECT(okfs_open(e, "/dir with &/part", O_RDWR | O_APPEND, &a), 0);
    struct append ab[] = {{e, a, 'a'}, {e, b, 'b'}};
    pthread_t threads[2];
    for (int i = 0; i < 2; ++i) EXPECT(pthread_create(&threads[i], NULL, append, &ab[i]), 0);
    for (int i = 0; i < 2; ++i) EXPECT(pthread_join(threads[i], NULL), 0);
    EXPECT(okfs_read(e, a, data, sizeof(data), 0), 16);
    CHECK(!memcmp(data, payload, sizeof(payload)));
    unsigned na = 0, nb = 0;
    for (size_t i = sizeof(payload); i < 16; ++i) { na += data[i] == 'a'; nb += data[i] == 'b'; }
    EXPECT(na, 3); EXPECT(nb, 3);
    EXPECT(okfs_chmod(e, NULL, a, 0555), 0);
    EXPECT(okfs_utimens(e, NULL, a, times), 0);
    EXPECT(okfs_create(e, "/replace", 0600, O_RDWR | O_EXCL, &old), 0);
    EXPECT(okfs_write(e, old, "the old contents", 16, 0), 16);
    EXPECT(okfs_rmdir(e, "/dir with &"), -ENOTEMPTY);
    EXPECT(okfs_rename(e, "/dir with &/part", "/replace"), 0);
    EXPECT(okfs_getattr(e, "/dir with &/part", 0, &st), -ENOENT);
    EXPECT(okfs_getattr(e, NULL, a, &st), 0);
    EXPECT(st.st_mode & 0777, 0500);
    EXPECT(st.st_size, 16);
    EXPECT(st.st_atimespec.tv_nsec, times[0].tv_nsec);
    EXPECT(st.st_mtimespec.tv_sec, times[1].tv_sec);
    EXPECT(st.st_mtimespec.tv_nsec, times[1].tv_nsec);
    EXPECT(okfs_getattr(e, "/replace", old, &st), -ESTALE);
    EXPECT(okfs_read(e, old, data, sizeof(data), 0), -ESTALE);
    EXPECT(okfs_release(e, old), 0);
    EXPECT(okfs_write(e, a, "!", 1, 0), 1);
    EXPECT(okfs_utimens(e, NULL, b, times), 0);
    EXPECT(okfs_open(e, "/replace", O_WRONLY, &old), -EACCES);
    const char *just_dots[] = {".", ".."};
    struct page p = {just_dots, 2, 0, 0};
    EXPECT(okfs_readdir(e, page, 0, list_one, &p), 0); /* original open snapshot */
    EXPECT(p.used, 2);
    EXPECT(okfs_releasedir(e, page), 0);
    EXPECT(okfs_rmdir(e, "/dir with &"), 0);
    EXPECT(okfs_open(e, "/sibling", O_RDWR | O_TRUNC, &old), 0);
    EXPECT(okfs_read(e, old, data, sizeof(data), 0), 0);
    EXPECT(okfs_release(e, old), 0);
    EXPECT(okfs_unlink(e, "/sibling"), 0);
    EXPECT(okfs_getattr(e, "/sibling", 0, &st), -ENOENT);
    EXPECT(okfs_drain(e), 0);
    EXPECT(okfs_read(e, a, data, sizeof(data), 0), -EBUSY);
    EXPECT(okfs_write(e, a, "?", 1, 0), -EBUSY);
    EXPECT(okfs_flush(e, a), 0);
    EXPECT(okfs_flush(e, a), 0);
    EXPECT(okfs_fsync(e, a, 0), 0);
    EXPECT(okfs_fsync(e, a, 1), 0);
    EXPECT(okfs_release(e, a), 0);
    EXPECT(okfs_release(e, a), -EBADF);
    EXPECT(okfs_resume(e), 0);
    EXPECT(okfs_read(e, b, data, sizeof(data), 16), 1);
    EXPECT(data[0], '!');
    EXPECT(okfs_release(e, b), 0);
}

static void restarted(okfs *e)
{
    unsigned char data[32];
    struct stat st;
    okfs_handle h, handles[256];
    EXPECT(okfs_getattr(e, "/replace", 0, &st), 0);
    EXPECT(st.st_size, 17);
    EXPECT(st.st_mode & 0777, 0500);
    EXPECT(st.st_mtimespec.tv_nsec, times[1].tv_nsec);
    EXPECT(okfs_open(e, "/replace", O_RDONLY, &h), 0);
    EXPECT(okfs_read(e, h, data, sizeof(data), 0), 17);
    CHECK(!memcmp(data, payload, sizeof(payload)) && data[16] == '!');
    EXPECT(okfs_write(e, h, data, 0, 0), -EBADF);
    EXPECT(okfs_release(e, h), 0);
    EXPECT(okfs_getattr(e, "/../replace", 0, &st), -EINVAL);
    EXPECT(okfs_getattr(e, "/replace/", 0, &st), -EINVAL);
    for (size_t i = 0; i < 256; ++i) EXPECT(okfs_open(e, "/replace", O_RDONLY, &handles[i]), 0);
    EXPECT(okfs_open(e, "/replace", O_RDONLY, &h), -EMFILE);
    for (size_t i = 0; i < 256; ++i) EXPECT(okfs_release(e, handles[i]), 0);
    EXPECT(okfs_getattr(e, NULL, handles[0], &st), -EBADF);
}

static void conflict(okfs *e)
{
    okfs_handle h;
    EXPECT(okfs_open(e, "/conflict", O_RDWR, &h), 0);
    puts("open"); fflush(stdout);
    CHECK(getchar() != EOF);
    EXPECT(okfs_write(e, h, "z", 1, 0), -ESTALE);
    EXPECT(okfs_fsync(e, h, 0), -ESTALE);
    EXPECT(okfs_release(e, h), -ESTALE);
    EXPECT(okfs_drain(e), 0);
}

static void ambiguous(okfs *e)
{
    okfs_handle h;
    EXPECT(okfs_open(e, "/disconnect", O_RDWR, &h), 0);
    EXPECT(okfs_write(e, h, payload, sizeof(payload), 0), -EIO);
    EXPECT(okfs_flush(e, h), -EIO);
    EXPECT(okfs_fsync(e, h, 0), -EIO);
    EXPECT(okfs_release(e, h), -EIO);
    EXPECT(okfs_drain(e), -EIO);
    EXPECT(okfs_resume(e), 0);
    EXPECT(okfs_destroy(e), -EIO);
}

int main(int argc, char **argv)
{
    CHECK(argc == 5);
    okfs *e;
    const struct okfs_config c = {"127.0.0.1", argv[2], argv[3], argv[4], getuid(), getgid()};
    EXPECT(okfs_init(&c, &e), 0);
    if (!strcmp(argv[1], "browse")) browse(e);
    else if (!strcmp(argv[1], "write")) write_and_move(e);
    else if (!strcmp(argv[1], "restarted")) restarted(e);
    else if (!strcmp(argv[1], "conflict")) conflict(e);
    else if (!strcmp(argv[1], "ambiguous")) { ambiguous(e); return 0; }
    else CHECK(0);
    EXPECT(okfs_destroy(e), 0);
    return 0;
}
