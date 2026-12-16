/* jsonv.h - strict JSON checks for the Insights pilot (no allocation, no recursion limits beyond
 * JSONV_MAX_DEPTH). Used to decide whether CLI stdout may be embedded verbatim in a response. */
#ifndef PILOT_JSONV_H
#define PILOT_JSONV_H

#include <stddef.h>

#define JSONV_MAX_DEPTH 64

/* 0 if s[0..len) is exactly one RFC 8259 JSON object (surrounding whitespace allowed, strict
 * UTF-8, nesting <= JSONV_MAX_DEPTH), else -1. *has_error (optional) is set to 1 when the object
 * has a top-level "error" member whose value is a non-empty string (the last such member wins,
 * like encoding/json), which is how okdiskctl reports a failure. */
int jsonv_object(const char *s, size_t len, int *has_error);

/* Replace every byte that is not part of a valid UTF-8 sequence with '?', in place. */
void utf8_sanitize(char *s, size_t len);

#endif
