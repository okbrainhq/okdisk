#ifndef OKDISK_FILESYSTEM_H
#define OKDISK_FILESYSTEM_H
#include <stdbool.h>
#include <sys/mount.h>

/* The filesystem type comes from the verified bundled extension, not a request. */
const char *filesystem_preflight(const char *client, char type[MFSTYPENAMELEN]);
bool filesystem_source_equals(const char *source, const char *resource);
#endif
