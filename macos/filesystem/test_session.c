#include "session.h"

#include <assert.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

#define ID "c6c68842-a177-4cc4-9cd9-7a53e830f39f"

static void put(const char *path, const void *data, size_t size, int flags)
{
    int fd = open(path, O_WRONLY | O_CREAT | flags, 0600);
    assert(fd >= 0);
    assert(write(fd, data, size) == (ssize_t)size);
    assert(close(fd) == 0);
}

static void bad(const char *path)
{
    int fd = 1;
    char id[37] = "unchanged";
    struct okdisk_fskit_record got;
    memset(&got, 1, sizeof(got));
    assert(okdisk_fskit_session(path, 1, &fd, &got, id) > 0);
    assert(fd == -1 && !*id && !*got.host);
}

int main(int argc, char **argv)
{
    assert(argc == 2);
    char file[4096], alias[4096], aliasDir[4096], throughAlias[4096];
    int len = snprintf(file, sizeof(file), "%s/" ID OKDISK_FSKIT_SUFFIX, argv[1]);
    assert(len > 0 && (size_t)len < sizeof(file));
    len = snprintf(alias, sizeof(alias), "%s/11111111-1111-4111-8111-111111111111" OKDISK_FSKIT_SUFFIX, argv[1]);
    assert(len > 0 && (size_t)len < sizeof(alias));
    len = snprintf(aliasDir, sizeof(aliasDir), "%s/symlink-dir", argv[1]);
    assert(len > 0 && (size_t)len < sizeof(aliasDir));
    len = snprintf(throughAlias, sizeof(throughAlias), "%s/" ID OKDISK_FSKIT_SUFFIX, aliasDir);
    assert(len > 0 && (size_t)len < sizeof(throughAlias));
    const struct okdisk_fskit_record good = {
        .magic = OKDISK_FSKIT_MAGIC, .host = "::1", .port = "48321",
        .directory_id = "0123456789abcdef0123456789abcdef", .remote_root = "still/private & scoped",
        .volume_name = "OKDisk - Session",
    };
    put(file, &good, sizeof(good), O_EXCL);
    struct okdisk_fskit_record got;
    int fd, probe;
    char id[37];
    assert(okdisk_fskit_session(file, 1, &fd, &got, id) == 0);
    assert(!memcmp(&got, &good, sizeof(good)) && !strcmp(id, ID));
    assert(okdisk_fskit_session(file, 0, &probe, &got, id) == 0);
    assert(close(probe) == 0);
    bad(file); // Duplicate load, not duplicate probe.
    assert(close(fd) == 0);
    assert(chmod(file, 0640) == 0);
    bad(file);
    assert(chmod(file, 0600) == 0);
    assert(link(file, alias) == 0);
    bad(file);
    assert(unlink(alias) == 0);
    assert(symlink(file, alias) == 0);
    bad(alias);
    assert(unlink(alias) == 0);
    assert(symlink(argv[1], aliasDir) == 0);
    bad(throughAlias);
    assert(unlink(aliasDir) == 0);
    assert(mkfifo(alias, 0600) == 0);
    bad(alias);
    assert(unlink(alias) == 0);

    struct okdisk_fskit_record malformed = good;
    strcpy(malformed.host, "http://127.0.0.1");
    put(file, &malformed, sizeof(malformed), O_TRUNC);
    bad(file);
    malformed = good;
    strcpy(malformed.remote_root, "x/../other");
    put(file, &malformed, sizeof(malformed), O_TRUNC);
    bad(file);
    malformed = good;
    malformed.volume_name[sizeof(malformed.volume_name) - 1] = 'x';
    put(file, &malformed, sizeof(malformed), O_TRUNC);
    bad(file);
    malformed = good;
    memset(malformed.remote_root, 'A', sizeof(malformed.remote_root));
    put(file, &malformed, sizeof(malformed), O_TRUNC);
    bad(file);
    put(file, &good, sizeof(good) - 1, O_TRUNC);
    bad(file);
    assert(unlink(file) == 0);
    bad(file);
    puts("Private FSKit session records and rejection cases passed.");
    return 0;
}
