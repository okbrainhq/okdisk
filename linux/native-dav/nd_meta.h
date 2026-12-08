#ifndef ND_META_H
#define ND_META_H

#include "http.h"

/* Dispatcher holds its write mutex across check, mutation and after. For
 * LOCK/UNLOCK/PROPPATCH call nd_meta_method (it checks its own preconditions).
 * The method writes a response, with the same transport return as nd_begin. */
int nd_meta_method(nd_conn *, const nd_request *, const char *canonical_decoded_path);
int nd_meta_check(const nd_request *, const char *path, const char *destination);
void nd_meta_after(const char *method, const char *src, const char *dst, int depth_zero);

/* Call only for mapped resources. Values are full, independently namespaced XML
 * elements; on success the caller frees *xml. all() returns only dead properties
 * (0 success, -1 error), including an allocated empty string if there are none.
 * Use property() for DAV:supportedlock and DAV:lockdiscovery even in allprop. */
int nd_meta_property(const char *path, const char *ns, const char *local,
                     int names_only, char **xml);
int nd_meta_all(const char *path, int names_only, char **xml);

#endif
