#ifndef ND_STORE_H
#define ND_STORE_H
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>

/* path is the decoded absolute DAV path (no trailing slash except root).
 * dir_id is NULL on the synthetic root. mtime is seconds, or -1. */
typedef struct {char *name,*path,*dir_id,*sha; uint64_t size; int64_t mtime; int collection;} nd_item;
typedef struct {nd_item self,*children; size_t count;} nd_listing;

/* Call once at single-threaded startup, before opening a listener or SQLite.
 * max_bytes bounds outstanding staged response bytes in this daemon. */
int nd_store_init(const char *state,uint64_t max_bytes);
int nd_lookup(const char *decoded_absolute_path,int children,nd_listing*);
void nd_free(nd_listing*);
int nd_open(const nd_item*,int ranged,uint64_t start,uint64_t length,FILE **out);
/* Required (not fclose): releases the staging reservation. */
void nd_close(FILE*);
#endif
