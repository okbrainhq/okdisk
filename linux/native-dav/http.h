#ifndef ND_HTTP_H
#define ND_HTTP_H
#include <stddef.h>
#include <stdint.h>

typedef struct nd_conn nd_conn;
struct nd_field;
/* All pointers are borrowed for this request only. Method and raw target are
 * NUL-terminated. XML is counted bytes, not a C string. For PUT, body is NULL
 * and upload_path is the absolute pathname of a complete, closed 0600 staging
 * file, owned by transport. The handler must not retain, move or unlink it. */
typedef struct {
    const char *method, *target;
    const unsigned char *body;
    size_t body_len;
    const struct nd_field *fields;
    size_t field_count;
    const char *upload_path;
} nd_request;

const char *nd_header(const nd_request *, const char *name);
/* Exactly one final response. extra is NULL or trusted complete CRLF-ended
 * fields, never framing fields. type may be NULL. Return 0 or -1 on failure. */
int nd_begin(nd_conn *, int status, const char *type, uint64_t length, const char *extra);
int nd_write(nd_conn *, const void *, size_t);
/* DAV header/target checks only, no side effects. Called before reading the
 * body (body and upload_path NULL; body_len is the declared length, or 0 for
 * chunked), and again before dispatching writes. Return 0 or final status.
 * Mutation code must still recheck under its commit lock, including writable. */
int nd_preflight(const nd_request *);
int nd_handle(nd_conn *, const nd_request *); /* 0: completed response; -1: close */
int nd_is_writable(void);

/* Transport-private lifecycle. Initialize before starting any workers. */
int nd_http_init(int loopback, uint64_t max_bytes, int writable);
void nd_http_cleanup(void);
void nd_http_set_writable(int writable);
void nd_http_begin_drain(void);
void nd_serve(int fd); /* nonblocking, owned by the caller */
#endif
