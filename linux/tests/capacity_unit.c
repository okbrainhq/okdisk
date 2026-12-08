#include "capacity.h"
#include <assert.h>
#include <stdio.h>

static void check(okd_capacity c, int64_t total, int64_t free, int64_t avail,
                  int64_t files, int64_t ffree, int64_t favail) {
    assert(c.total_bytes == total && c.free_bytes == free && c.avail_bytes == avail);
    assert(c.total_files == files && c.free_files == ffree && c.avail_files == favail);
}

int main(void) {
    okd_space_counts v = {1024, 24, 15, 10, 100, 85, 80};
    check(capacity_from_counts(v), 24576, 15360, 10240, 100, 85, 80);
    v.unit = 2048;
    v.bavail = UINT64_MAX;
    v.favail = UINT64_MAX;
    check(capacity_from_counts(v), 49152, 30720, 0, 100, 85, 0);
    v.bavail = 0;
    v.favail = 0;
    check(capacity_from_counts(v), 49152, 30720, 0, 100, 85, 0);
    v.blocks = v.bfree = v.bavail = UINT64_MAX - 1;
    check(capacity_from_counts(v), INT64_MAX, INT64_MAX, INT64_MAX, 100, 85, 0);
    v.blocks = 1;
    check(capacity_from_counts(v), 2048, 2048, 2048, 100, 85, 0);

    okd_space_sample a = {1, 1, {20000, 15000, 12000, 400, 360, 320}};
    okd_space_sample b = {2, 1, {18000, 13000, 9000, 360, 320, 280}};
    okd_space_sample staging = {3, 1, {20000, 13000, 11000, 100, 90, 80}};
    okd_space_sample m[] = {a, b};
    check(capacity_estimate(m, 2, &a, &staging, 1000, 20000, 2000), 18000, 13000, 8000, 90, 80, 70);
    m[1].dev = 1;
    check(capacity_estimate(m, 2, &a, &staging, 1000, 20000, 2000), 9000, 6500, 4500, 45, 40, 34);
    staging = a;
    check(capacity_estimate(m, 2, &a, &staging, 1000, 20000, 2000), 9000, 6500, 2000, 45, 40, 34);
    check(capacity_estimate(m, 2, &a, &staging, 1000, 2100, 2000), 9000, 6500, 100, 45, 40, 34);
    check(capacity_estimate(m, 2, &a, &staging, 1000, 2000, 2000), 9000, 6500, 0, 45, 40, 0);
    check(capacity_estimate(m, 2, &a, &staging, INT64_MAX, 20000, 0), 9000, 6500, 0, 45, 40, 0);
    a.cap.avail_bytes = 0; /* catalog cannot allocate */
    check(capacity_estimate(m, 2, &a, &staging, 0, 20000, 0), 9000, 6500, 0, 45, 40, 0);
    a.cap.avail_bytes = 10000;
    m[1].cap.avail_bytes = 0; /* a real zero on one required replica */
    check(capacity_estimate(m, 2, &a, &staging, 1000, 20000, 0), 9000, 6500, 0, 45, 40, 0);
    m[1].cap.avail_bytes = 9000;
    m[1].writable = 0; /* read-only/failed permissions */
    check(capacity_estimate(m, 2, &a, &staging, 1000, 20000, 0), 9000, 6500, 0, 45, 40, 0);
    m[1].writable = 1;
    m[1].cap.avail_files = 0;
    check(capacity_estimate(m, 2, &a, &staging, 1000, 20000, 0), 9000, 6500, 0, 45, 40, 0);
    check(capacity_estimate(m, 0, &a, &staging, 0, 0, 0), 0, 0, 0, 0, 0, 0);
    puts("PASS capacity arithmetic: overflow, shared/distinct filesystems, reservation, and blocked writes");
    return 0;
}
