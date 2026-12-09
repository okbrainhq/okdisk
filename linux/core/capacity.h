#ifndef OKDISK_CAPACITY_H
#define OKDISK_CAPACITY_H

#include <stdint.h>
#include <sys/types.h>

typedef struct {
    int64_t total_bytes, free_bytes, avail_bytes, total_files, free_files, avail_files;
} okd_capacity;

typedef struct {
    dev_t dev;
    int writable;
    okd_capacity cap;
} okd_space_sample;

typedef struct {
    uint64_t unit, blocks, bfree, bavail, files, ffree, favail;
} okd_space_counts;

okd_capacity capacity_from_counts(okd_space_counts v);
okd_capacity capacity_estimate(const okd_space_sample *members, int count,
                               const okd_space_sample *state, const okd_space_sample *stage,
                               int64_t reserve, int64_t budget, int64_t scratch);
int okd_sample_fd(int fd, okd_space_sample *s);
#endif
