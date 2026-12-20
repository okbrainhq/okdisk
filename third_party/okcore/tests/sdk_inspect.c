/* third_party/okcore/tests/sdk_inspect.c - checks that a bundled SDK binary (bin/ok-embed) or
 * static archive (lib/libokcore.a, every object member) is built for the expected target,
 * without executing it, so all four bundled platforms can be checked on any host.
 *
 *   sdk_inspect EXPECT FILE...
 *     EXPECT: elf-x86_64 | elf-aarch64 | macho-x86_64:MINOS | macho-arm64:MINOS  (MINOS e.g. 11.0)
 *   Prints one line per checked object; exits 1 on the first mismatch, 2 on usage/I/O errors.
 *   An archive with no object members, a fat/universal or 32-bit file is a mismatch.
 */
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static const char *want_kind, *want_arch;
static unsigned want_minos;   /* xxxx.yy.zz as in Mach-O */
static int objects;

static uint32_t le32(const unsigned char *p) { return p[0] | p[1] << 8 | p[2] << 16 | (uint32_t)p[3] << 24; }
static uint16_t le16(const unsigned char *p) { return (uint16_t)(p[0] | p[1] << 8); }

static void fmt_ver(unsigned v, char *dst, size_t cap)
{
    snprintf(dst, cap, "%u.%u.%u", v >> 16, (v >> 8) & 0xff, v & 0xff);
}

static int mismatch(const char *name, const char *what)
{
    fprintf(stderr, "sdk_inspect: %s: %s (want %s-%s)\n", name, what, want_kind, want_arch);
    return 1;
}

/* One object (ELF or Mach-O image) in buf[0..len). */
static int check_object(const char *name, const unsigned char *b, size_t len)
{
    char what[128];
    if (len >= 20 && memcmp(b, "\177ELF", 4) == 0) {
        if (b[4] != 2 || b[5] != 1) return mismatch(name, "ELF but not 64-bit little-endian");
        uint16_t m = le16(b + 18);
        const char *arch = m == 62 ? "x86_64" : m == 183 ? "aarch64" : "other";
        snprintf(what, sizeof what, "elf-%s (e_machine %u)", arch, m);
        if (strcmp(want_kind, "elf") || strcmp(want_arch, arch)) return mismatch(name, what);
        printf("%s: %s\n", name, what);
        objects++;
        return 0;
    }
    if (len >= 32 && le32(b) == 0xfeedfacfu) {
        uint32_t cpu = le32(b + 4), ncmds = le32(b + 16), sizeofcmds = le32(b + 20);
        const char *arch = cpu == 0x01000007u ? "x86_64" : cpu == 0x0100000cu ? "arm64" : "other";
        if (strcmp(want_kind, "macho") || strcmp(want_arch, arch)) {
            snprintf(what, sizeof what, "macho-%s (cputype 0x%x)", arch, (unsigned)cpu);
            return mismatch(name, what);
        }
        if (32 + (size_t)sizeofcmds > len) return mismatch(name, "truncated Mach-O load commands");
        unsigned minos = 0;
        int found = 0;
        size_t off = 32;
        for (uint32_t i = 0; i < ncmds; i++) {
            if (off + 8 > 32 + (size_t)sizeofcmds) return mismatch(name, "bad Mach-O load command");
            uint32_t cmd = le32(b + off), sz = le32(b + off + 4);
            if (sz < 8 || off + sz > 32 + (size_t)sizeofcmds) return mismatch(name, "bad Mach-O load command size");
            if (cmd == 0x32 && sz >= 16) {          /* LC_BUILD_VERSION: platform, minos */
                if (le32(b + off + 8) != 1) return mismatch(name, "LC_BUILD_VERSION platform is not macOS");
                minos = le32(b + off + 12); found = 1;
            } else if (cmd == 0x24 && sz >= 16) {   /* LC_VERSION_MIN_MACOSX: version */
                minos = le32(b + off + 8); found = 1;
            }
            off += sz;
        }
        char v[32], w[32];
        fmt_ver(minos, v, sizeof v);
        fmt_ver(want_minos, w, sizeof w);
        if (!found) return mismatch(name, "no LC_BUILD_VERSION / LC_VERSION_MIN_MACOSX");
        if (minos != want_minos) {
            snprintf(what, sizeof what, "macOS minimum %s, not %s", v, w);
            return mismatch(name, what);
        }
        printf("%s: macho-%s minos %s\n", name, arch, v);
        objects++;
        return 0;
    }
    if (len >= 4 && (le32(b) == 0xbebafecau || le32(b) == 0xcafebabeu)) return mismatch(name, "fat/universal Mach-O");
    if (len >= 4 && le32(b) == 0xfeedfaceu) return mismatch(name, "32-bit Mach-O");
    return mismatch(name, "neither ELF nor 64-bit Mach-O");
}

/* A System V / BSD / GNU ar archive: every member that is not a symbol or name table is an object. */
static int check_archive(const char *path, const unsigned char *b, size_t len)
{
    size_t off = 8;
    int before = objects;
    while (off < len) {
        if (off + 60 > len || b[off + 58] != '`' || b[off + 59] != '\n') return mismatch(path, "corrupt ar header");
        char name[17], size_s[11];
        memcpy(name, b + off, 16); name[16] = '\0';
        memcpy(size_s, b + off + 48, 10); size_s[10] = '\0';
        char *end;
        unsigned long size = strtoul(size_s, &end, 10);
        if (end == size_s || off + 60 + size > len) return mismatch(path, "bad ar member size");
        const unsigned char *data = b + off + 60;
        size_t dlen = size;
        char label[512];
        for (int i = 15; i >= 0 && name[i] == ' '; i--) name[i] = '\0';
        if (strncmp(name, "#1/", 3) == 0) {          /* BSD: name stored before the data */
            size_t nl = strtoul(name + 3, NULL, 10);
            if (nl > dlen) return mismatch(path, "bad BSD ar name");
            snprintf(label, sizeof label, "%s(%.*s)", path, (int)strnlen((const char *)data, nl), (const char *)data);
            data += nl; dlen -= nl;
        } else {
            size_t nl = strlen(name);
            if (nl > 1 && name[0] != '/' && name[nl - 1] == '/') name[nl - 1] = '\0';   /* GNU "x.o/" */
            snprintf(label, sizeof label, "%s(%s)", path, name);
        }
        int table = strcmp(name, "/") == 0 || strcmp(name, "//") == 0 || strcmp(name, "/SYM64/") == 0 ||
                    strstr(label, "__.SYMDEF") != NULL;
        if (!table && check_object(label, data, dlen)) return 1;
        off += 60 + size + (size & 1);
    }
    if (objects == before) return mismatch(path, "archive has no object members");
    return 0;
}

int main(int argc, char **argv)
{
    if (argc < 3) { fprintf(stderr, "usage: sdk_inspect EXPECT FILE...\n"); return 2; }
    static char kind[16], arch[16];
    unsigned maj = 0, min = 0;
    if (sscanf(argv[1], "%15[a-z]-%15[a-z0-9_]", kind, arch) != 2) { fprintf(stderr, "sdk_inspect: bad EXPECT %s\n", argv[1]); return 2; }
    want_kind = kind; want_arch = arch;
    if (strcmp(kind, "macho") == 0) {
        const char *colon = strchr(argv[1], ':');
        if (!colon || sscanf(colon + 1, "%u.%u", &maj, &min) != 2) { fprintf(stderr, "sdk_inspect: macho needs :MINOS\n"); return 2; }
        want_minos = maj << 16 | min << 8;
    }
    for (int i = 2; i < argc; i++) {
        FILE *f = fopen(argv[i], "rb");
        if (!f) { perror(argv[i]); return 2; }
        if (fseek(f, 0, SEEK_END) != 0) { perror(argv[i]); fclose(f); return 2; }
        long n = ftell(f);
        rewind(f);
        unsigned char *b = n > 0 ? malloc((size_t)n) : NULL;
        if (!b || fread(b, 1, (size_t)n, f) != (size_t)n) { fprintf(stderr, "sdk_inspect: cannot read %s\n", argv[i]); fclose(f); free(b); return 2; }
        fclose(f);
        int rc = (n >= 8 && memcmp(b, "!<arch>\n", 8) == 0) ? check_archive(argv[i], b, (size_t)n)
                                                             : check_object(argv[i], b, (size_t)n);
        free(b);
        if (rc) return 1;
    }
    printf("sdk_inspect: %d object(s) match %s\n", objects, argv[1]);
    return 0;
}
