/* Benchmark helper: list device byte ranges for dense, block-aligned APFS objects. */
#include <err.h>
#include <fcntl.h>
#include <inttypes.h>
#include <stdio.h>
#include <string.h>
#include <sys/mount.h>
#include <sys/stat.h>
#include <unistd.h>

int main(int argc, char **argv) {
    for (int i = 1; i < argc; i++) {
        int fd = open(argv[i], O_RDONLY | O_NOFOLLOW);
        struct stat st;
        struct statfs fs;
        if (fd < 0 || fstat(fd, &st) || fstatfs(fd, &fs)) err(1, "%s", argv[i]);
        if (strcmp(fs.f_fstypename, "apfs") || !S_ISREG(st.st_mode) || st.st_size % fs.f_bsize)
            errx(1, "not a block-aligned APFS regular file: %s", argv[i]);
        for (off_t pos = 0; pos < st.st_size;) {
            struct log2phys map = {.l2p_contigbytes = st.st_size - pos, .l2p_devoffset = pos};
            if (fcntl(fd, F_LOG2PHYS_EXT, &map) < 0) err(1, "F_LOG2PHYS_EXT %s", argv[i]);
            off_t n = map.l2p_contigbytes, start = map.l2p_devoffset;
            if (n > st.st_size - pos) n = st.st_size - pos;
            if (start < 0 || n <= 0 || start % fs.f_bsize || n % fs.f_bsize || start > INT64_MAX - n)
                errx(1, "hole or invalid extent in %s", argv[i]);
            printf("%ju %jd %jd\n", (uintmax_t)st.st_dev, (intmax_t)start, (intmax_t)(start + n));
            pos += n;
        }
        close(fd);
    }
    return 0;
}
