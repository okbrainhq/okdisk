/* dav_meta.h - process-local WebDAV locks and dead properties of the native share, after
 * linux/dav/meta.go (MetaStore): RFC 4918 write locks with opaquelocktoken: tokens, Timeout and
 * refresh, the If header (section 10.4) and the lock checks of every mutation, dead properties
 * and how DELETE, MOVE and COPY carry or drop both.
 *
 * Paths are canonical DAV paths ("/", "/top", "/top/rel", dav_util.h). The state lives in this
 * module (one share per process, like Go's Server.meta) behind its own mutex; it is lost at
 * restart, as in Go. Lookups (If entity tags, lock targets) go through the caller's callback, so
 * a later pool module can answer for shared directories (dav.c dv_lookup). */
#ifndef NATIVE_DAV_META_H
#define NATIVE_DAV_META_H

#include "dav_util.h"
#include "dav_xml.h"

#define DM_MAX_LOCKS 4096
#define DM_LOCK_DEFAULT_SEC 600
#define DM_LOCK_MAX_SEC 3600
#define DM_IF_MAX 16384

/* Lookup for the If header: 0 with *exists (and sha of a file, "" for a collection), or the HTTP
 * status of a failed lookup (not 404). allowed = 0 refuses the path (403; ACL hook, always 1 now). */
typedef int (*dm_lookup_fn)(void *ctx, const char *path, int *exists, char sha[65]);

typedef struct {
    char **tokens; /* submitted state tokens, in order (negated ones too) */
    int n;
} dm_tokens;
void dm_tokens_free(dm_tokens *t);

/* evalIfHeader: has_if 0 = no If header (0, empty set); if_bad: present but unusable (400).
 * 0, 400, 412, or a lookup status. */
int dm_eval_if(int has_if, int if_bad, const char *if_value, const char *host, const char *path, dm_lookup_fn fn,
               void *ctx, dm_tokens *sub);
/* CheckLocks: the If header and, for PUT/MKCOL/DELETE/MOVE/COPY/PROPPATCH, lock ownership of path
 * (and dst). 0, 400, 412, 423 or a lookup status. */
int dm_check_locks(const char *method, int has_if, int if_bad, const char *if_value, const char *host,
                   const char *path, const char *dst, dm_lookup_fn fn, void *ctx);
/* AfterMutation ("DELETE", "MOVE", "COPY") */
void dm_after_mutation(const char *method, const char *src, const char *dst, int copy_depth_zero);
/* transferMeta of a cross-directory transfer (pool_promote.go) */
void dm_transfer_meta(const char *src, const char *dst, int move, int collection);

/* PROPFIND pieces */
void dm_supportedlock_xml(dbuf *b, int names_only);
void dm_lockdiscovery_xml(dbuf *b, const char *path, int names_only);
/* value XML of a dead property into b; 1 found, 0 not */
int dm_dead_prop(dbuf *b, const char *path, const char *ns, const char *local, int names_only);
void dm_all_dead_props(dbuf *b, const char *path, int names_only);

/* LOCK / UNLOCK (HandleLock / HandleUnlock); seconds from the Timeout header */
int dm_timeout_seconds(int has, const char *value);
/* Refresh the first submitted token that covers path: 200 with the lockdiscovery reply in resp,
 * or 412. */
int dm_refresh(const dm_tokens *sub, const char *path, int seconds, dbuf *resp);
/* New lock: 200 (resp, token) or 423 (conflict), 507 (table full), 500. */
int dm_create(const char *path, const char *owner_xml, int shared, int infinite, int collection, int seconds,
              char token[64], dbuf *resp);
/* 204, or 409 when the token is unknown or does not cover path. */
int dm_unlock(const char *token, const char *path);

/* PROPPATCH: apply dead property changes of one path atomically (after validation). Each op:
 * remove (1) or set with value_xml; mtime aliases are not passed here. */
typedef struct {
    int remove;
    const char *ns, *local, *value_xml;
} dm_prop_op;
void dm_props_apply(const char *path, const dm_prop_op *ops, int n);

/* Test/diagnostic: number of live locks (expired ones pruned). */
int dm_lock_count(void);

#endif
