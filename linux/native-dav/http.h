#ifndef ND_HTTP_H
#define ND_HTTP_H
#include <stddef.h>
#include <stdint.h>

typedef struct nd_conn nd_conn;
struct nd_field;
/* All pointers are borrowed for this dispatch only. Method and raw target are
 * NUL-terminated. The (possibly NULL) body is counted bytes, not a C string. */
typedef struct {
    const char *method, *target;
    const unsigned char *body;
    size_t body_len;
    const struct nd_field *fields;
    size_t field_count;
} nd_request;

const char *nd_header(const nd_request *, const char *name);
/* Exactly one final response. extra is NULL or trusted complete CRLF-ended
 * fields, never framing fields. type may be NULL. Return 0 or -1 on failure. */
int nd_begin(nd_conn *, int status, const char *type, uint64_t length, const char *extra);
int nd_write(nd_conn *, const void *, size_t);
int nd_handle(nd_conn *, const nd_request *); /* 0: completed response; -1: close */

/* Transport-private listener entry: fd is nonblocking, owned by the caller. */
void nd_serve(int fd);
#endif
