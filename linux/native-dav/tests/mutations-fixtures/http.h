#ifndef MUTATION_TEST_HTTP_H
#define MUTATION_TEST_HTTP_H
#include <stddef.h>
#include <stdint.h>
typedef struct { int status; } nd_conn;
typedef struct {
    const char *method, *target;
    const void *body;
    size_t body_len;
    const char *upload_path, *depth, *overwrite, *content_range;
} nd_request;
const char *nd_header(const nd_request *, const char *);
int nd_begin(nd_conn *, int, const char *, uint64_t, const char *);
#endif
