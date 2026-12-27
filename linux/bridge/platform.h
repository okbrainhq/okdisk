#ifndef OKD_BRIDGE_PLATFORM_H
#define OKD_BRIDGE_PLATFORM_H

#include <stddef.h>

/* Two filesystem steps the Go syscall package does not offer on both systems. Each returns 0 or an
 * errno value. */

/* Rename from to to, failing with EEXIST instead of replacing anything. */
int okd_rename_noreplace(const char *from, const char *to);

/* Create dir/name (0600, fsynced) with exactly these bytes in one step: dir never shows a partial
 * or temporary name, so a crash leaves it either untouched or complete. EEXIST when the name is
 * taken. dir is an absolute path. */
int okd_publish_new_file(const char *dir, const char *name, const void *data, size_t len);

#endif
