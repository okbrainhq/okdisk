/* pool_reg.h - the pool registry <service-dir>/pools.json (linux/pool/registry.go, names.go).
 *
 * Same file format, version 1, same validation. A file that exists but cannot be used is never
 * overwritten: decoding is strict (unknown keys refused, as Go's DisallowUnknownFields), and the
 * caller only writes after a successful load. */
#ifndef OKDISK_POOL_REG_H
#define OKDISK_POOL_REG_H

#include <stddef.h>

#include "pool_util.h"

#define POOL_DEFAULT_RESERVE (1LL << 30)
#define POOL_MAX_GROUP_DEPTH 512

typedef enum { PS_LIVE, PS_DELETED, PS_PURGING, PS_NEEDS_REVIEW } pool_state_t;

typedef struct pool_member {
    int seq;
    char dir_id[POOL_ID_LEN + 1];
    char trash_id[POOL_ID_LEN + 1]; /* bin item once a pool delete binned the member, else "" */
} pool_member;                      /* state is always "active" (the only state the format knows) */

typedef struct pool_def {
    char id[POOL_ID_LEN + 1];
    char *name;
    long long created;
    pool_state_t state;
    int has_deleted_at;
    long long deleted_at;
    long long group_depth;
    long long reserve_bytes;
    long long next_seq;
    size_t nm;
    pool_member *m;
} pool_def;

typedef struct pool_reg {
    size_t n;
    pool_def *p;
} pool_reg;

const char *pool_state_name(pool_state_t s);

/* Parses and validates the bytes of a pools.json file. 0 on success; -1 with a reason. */
int reg_decode(const char *data, size_t len, pool_reg *out, char *why, size_t cap);
/* Validates and encodes (Go json.MarshalIndent layout, trailing newline). NULL on failure. */
char *reg_encode(const pool_reg *r, size_t *len, char *why, size_t cap);
int reg_validate(const pool_reg *r, char *why, size_t cap);

void reg_free(pool_reg *r);
int reg_clone(const pool_reg *src, pool_reg *dst);
void pool_def_free(pool_def *p);
int pool_def_clone(const pool_def *src, pool_def *dst);

pool_def *reg_find(const pool_reg *r, const char *id);
/* The pool and member a core directory belongs to; NULL when none. */
pool_def *reg_by_member(const pool_reg *r, const char *dir_id, const pool_member **m);
pool_def *reg_live_by_name(const pool_reg *r, const char *name);
int reg_remove(pool_reg *r, const char *id);
/* Appends a copy (takes ownership of p's allocations). */
int reg_add(pool_reg *r, pool_def *p);

const pool_member *pool_member_by_dir(const pool_def *p, const char *dir_id);
const pool_member *pool_member_by_seq(const pool_def *p, int seq);
/* Active members (not in the bin) in seq order; returns the count, fills idx with indices into p->m. */
size_t pool_active(const pool_def *p, size_t *idx, size_t cap);
size_t pool_binned_count(const pool_def *p);

/* ".okdisk-pool/<pool id>/<seq>/<name>" (0, or -1 when it would be invalid). */
int pool_member_dir_name(const char *pool_id, long long seq, const char *name, char *out, size_t cap);
/* Inverse; 0 on success. */
int pool_parse_member_dir_name(const char *dir_name, char pool_id[POOL_ID_LEN + 1], long long *seq, const char **pool_name);
void pool_fallback_name(const char *name, const char *id, char *out, size_t cap);

/* Name of a live pool as served next to the plain directory names (ServedNames). 1 and out set
 * when served (own or fallback name), 0 when hidden by a clash. *fallback is set for a fallback. */
int reg_served_name(const pool_reg *r, const pool_def *p, char *const *plain, size_t nplain, char *out, size_t cap,
                    int *fallback);

#endif
