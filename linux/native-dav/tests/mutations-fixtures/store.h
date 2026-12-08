#ifndef MUTATION_TEST_STORE_H
#define MUTATION_TEST_STORE_H
#include <stdio.h>
#include <stdint.h>
typedef struct { char *name, *path, *dir_id, *sha; uint64_t size; int64_t mtime; int collection; } nd_item;
typedef struct { nd_item self, *children; size_t count; } nd_listing;
int nd_lookup(const char *, int, nd_listing *);
void nd_free(nd_listing *);
int nd_open(const nd_item *, int, uint64_t, uint64_t, FILE **);
void nd_close(FILE *);
#endif
