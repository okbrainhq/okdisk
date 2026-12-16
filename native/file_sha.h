/* file_sha.h - SHA-256 (FIPS 180-4) for native/files.c: hashes upload bodies as they are staged
 * and re-hashes staged downloads, independently of the core's own implementation. */
#ifndef OKDISK_FILE_SHA_H
#define OKDISK_FILE_SHA_H

#include <stddef.h>
#include <stdint.h>

typedef struct {
    uint32_t h[8];
    uint64_t len;
    unsigned char buf[64];
    size_t used;
} file_sha;

void file_sha_init(file_sha *s);
void file_sha_update(file_sha *s, const void *data, size_t n);
void file_sha_hex(file_sha *s, char out[65]); /* finishes s; lowercase hex, NUL-terminated */

#endif
