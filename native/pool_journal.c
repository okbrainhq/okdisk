/* pool_journal.c - see pool_journal.h. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_journal.h"

#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "pool_json.h"

/* ---------------- args ---------------- */

static size_t args_find(const pool_args *a, const char *k, int *found)
{
    size_t lo = 0, hi = a->n;
    while (lo < hi) {
        size_t mid = (lo + hi) / 2;
        int c = strcmp(a->kv[mid].k, k);
        if (c == 0) {
            *found = 1;
            return mid;
        }
        if (c < 0) lo = mid + 1;
        else hi = mid;
    }
    *found = 0;
    return lo;
}

const char *args_get(const pool_args *a, const char *k)
{
    int found;
    size_t i = args_find(a, k, &found);
    return found ? a->kv[i].v : NULL;
}

long long args_int(const pool_args *a, const char *k)
{
    const char *v = args_get(a, k);
    if (!v || !*v) return 0;
    char *end;
    errno = 0;
    long long n = strtoll(v, &end, 10);
    if (errno || *end || n < 0) return 0;
    return n;
}

int args_set(pool_args *a, const char *k, const char *v)
{
    int found;
    size_t i = args_find(a, k, &found);
    if (!v || !*v) {
        if (found) {
            free(a->kv[i].k);
            free(a->kv[i].v);
            memmove(&a->kv[i], &a->kv[i + 1], (a->n - i - 1) * sizeof *a->kv);
            a->n--;
        }
        return 0;
    }
    char *nv = strdup(v);
    if (!nv) return -1;
    if (found) {
        free(a->kv[i].v);
        a->kv[i].v = nv;
        return 0;
    }
    char *nk = strdup(k);
    pool_kv *nkv = realloc(a->kv, (a->n + 1) * sizeof *nkv);
    if (!nk || !nkv) {
        free(nk);
        free(nv);
        if (nkv) a->kv = nkv;
        return -1;
    }
    a->kv = nkv;
    memmove(&a->kv[i + 1], &a->kv[i], (a->n - i) * sizeof *a->kv);
    a->kv[i].k = nk;
    a->kv[i].v = nv;
    a->n++;
    return 0;
}

/* Like args_set, but keeps an empty value (Go keeps "" values of a decoded map and writes them back). */
static int args_put(pool_args *a, const char *k, const char *v)
{
    if (*v) return args_set(a, k, v);
    if (args_set(a, k, "x") != 0) return -1;
    int found;
    size_t i = args_find(a, k, &found);
    a->kv[i].v[0] = '\0';
    return 0;
}

void args_free(pool_args *a)
{
    for (size_t i = 0; i < a->n; i++) {
        free(a->kv[i].k);
        free(a->kv[i].v);
    }
    free(a->kv);
    a->kv = NULL;
    a->n = 0;
}

int args_clone(const pool_args *src, pool_args *dst)
{
    dst->n = 0;
    dst->kv = src->n ? calloc(src->n, sizeof *dst->kv) : NULL;
    if (src->n && !dst->kv) return -1;
    for (size_t i = 0; i < src->n; i++) {
        dst->kv[i].k = strdup(src->kv[i].k);
        dst->kv[i].v = strdup(src->kv[i].v);
        dst->n = i + 1;
        if (!dst->kv[i].k || !dst->kv[i].v) {
            args_free(dst);
            return -1;
        }
    }
    return 0;
}

/* ---------------- steps and entries ---------------- */

void step_free(pool_step *s)
{
    free(s->action);
    args_free(&s->args);
    free(s->hide);
    free(s->result);
    free(s->error_code);
    free(s->error);
    memset(s, 0, sizeof *s);
}

void op_free(pool_op *o)
{
    free(o->kind);
    args_free(&o->args);
    for (size_t i = 0; i < o->ns; i++) step_free(&o->s[i]);
    free(o->s);
    memset(o, 0, sizeof *o);
}

static char *dup_opt(const char *s) { return s ? strdup(s) : NULL; }

static int step_clone(const pool_step *src, pool_step *dst)
{
    *dst = *src;
    dst->action = dup_opt(src->action);
    dst->hide = dup_opt(src->hide);
    dst->result = dup_opt(src->result);
    dst->error_code = dup_opt(src->error_code);
    dst->error = dup_opt(src->error);
    dst->args.n = 0;
    dst->args.kv = NULL;
    if ((src->action && !dst->action) || (src->hide && !dst->hide) || (src->result && !dst->result) ||
        (src->error_code && !dst->error_code) || (src->error && !dst->error) || args_clone(&src->args, &dst->args) != 0) {
        step_free(dst);
        return -1;
    }
    return 0;
}

int op_clone(const pool_op *src, pool_op *dst)
{
    *dst = *src;
    dst->kind = dup_opt(src->kind);
    dst->args.n = 0;
    dst->args.kv = NULL;
    dst->ns = 0;
    dst->s = src->ns ? calloc(src->ns, sizeof *dst->s) : NULL;
    if ((src->kind && !dst->kind) || (src->ns && !dst->s) || args_clone(&src->args, &dst->args) != 0) goto fail;
    for (size_t i = 0; i < src->ns; i++) {
        if (step_clone(&src->s[i], &dst->s[i]) != 0) goto fail;
        dst->ns = i + 1;
    }
    return 0;
fail:
    op_free(dst);
    return -1;
}

void jr_free(pool_jr *j)
{
    for (size_t i = 0; i < j->n; i++) op_free(&j->ops[i]);
    free(j->ops);
    j->ops = NULL;
    j->n = 0;
}

int jr_clone(const pool_jr *src, pool_jr *dst)
{
    dst->n = 0;
    dst->ops = src->n ? calloc(src->n, sizeof *dst->ops) : NULL;
    if (src->n && !dst->ops) return -1;
    for (size_t i = 0; i < src->n; i++) {
        if (op_clone(&src->ops[i], &dst->ops[i]) != 0) {
            jr_free(dst);
            return -1;
        }
        dst->n = i + 1;
    }
    return 0;
}

int step_init(pool_step *s, const char *dir_id, const char *action, const char *hide, const char *const *kv)
{
    memset(s, 0, sizeof *s);
    pool_cpy(s->dir_id, sizeof s->dir_id, dir_id);
    if (!(s->action = strdup(action))) return -1;
    if (hide) {
        s->has_hide = 1;
        if (!(s->hide = strdup(hide))) goto fail;
    }
    for (int i = 0; kv && kv[i]; i += 2)
        if (kv[i + 1] && args_set(&s->args, kv[i], kv[i + 1]) != 0) goto fail;
    return 0;
fail:
    step_free(s);
    return -1;
}

int op_add_step(pool_op *o, pool_step *s)
{
    pool_step *ns = realloc(o->s, (o->ns + 1) * sizeof *ns);
    if (!ns) return -1;
    o->s = ns;
    o->s[o->ns++] = *s;
    memset(s, 0, sizeof *s);
    return 0;
}

int op_done(const pool_op *o)
{
    for (size_t i = 0; i < o->ns; i++)
        if (!o->s[i].done) return 0;
    return 1;
}

size_t op_pending(const pool_op *o)
{
    size_t n = 0;
    for (size_t i = 0; i < o->ns; i++)
        if (!o->s[i].done) n++;
    return n;
}

static const char *const dir_actions[] = { ACT_DIR_RENAME, ACT_DIR_DELETE, ACT_TRASH_RESTORE, ACT_TRASH_PURGE,
                                           ACT_LOST_EXPORT, ACT_DIR_FORGET, ACT_STORE_UNREGISTER, ACT_DRAIN_MOVE,
                                           ACT_DRAIN_REMOVE, NULL };
static const char *const path_actions[] = { ACT_FOLDER_DELETE, ACT_RMDIR, ACT_FOLDER_RENAME, ACT_FILE_DELETE, ACT_FILE_MOVE, NULL };

static int in_list(const char *const *l, const char *a)
{
    for (int i = 0; l[i]; i++)
        if (!strcmp(l[i], a)) return 1;
    return 0;
}

int action_dir_level(const char *a) { return a && in_list(dir_actions, a); }
int action_known(const char *a) { return a && (in_list(path_actions, a) || in_list(dir_actions, a)); }

int action_disk(const char *a)
{
    return a && (!strcmp(a, ACT_LOST_EXPORT) || !strcmp(a, ACT_DIR_FORGET) || !strcmp(a, ACT_STORE_UNREGISTER) ||
                 !strcmp(a, ACT_DRAIN_MOVE) || !strcmp(a, ACT_DRAIN_REMOVE));
}

int action_background(const char *a) { return a && !strcmp(a, ACT_DRAIN_MOVE); }

int op_blocking(const pool_op *o)
{
    for (size_t i = 0; i < o->ns; i++)
        if (!o->s[i].done && !o->s[i].has_hide && !action_dir_level(o->s[i].action)) return 1;
    return 0;
}

pool_opstatus pool_op_status(const pool_op *o)
{
    int pending = 0, waiting = 0;
    for (size_t i = 0; i < o->ns; i++) {
        const pool_step *s = &o->s[i];
        if (s->done) continue;
        pending = 1;
        const char *c = s->error_code ? s->error_code : "";
        if (!*c) continue;
        if (!strcmp(c, SERR_UNAVAILABLE) || !strcmp(c, SERR_POOL_STATE)) waiting = 1;
        else return OPST_STUCK;
    }
    if (!pending) return OPST_DONE;
    return waiting ? OPST_WAITING : OPST_PENDING;
}

const char *op_status_name(pool_opstatus s)
{
    switch (s) {
    case OPST_DONE: return "done";
    case OPST_PENDING: return "pending";
    case OPST_WAITING: return "waiting";
    case OPST_STUCK: return "stuck";
    }
    return "stuck";
}

pool_op *jr_find(const pool_jr *j, const char *id)
{
    for (size_t i = 0; i < j->n; i++)
        if (!strcmp(j->ops[i].id, id)) return &j->ops[i];
    return NULL;
}

/* ---------------- validation ---------------- */

static int valid_token(const char *s)
{
    size_t n = s ? strlen(s) : 0;
    if (n == 0 || n > 64) return 0;
    for (size_t i = 0; i < n; i++)
        if (!((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= '0' && s[i] <= '9') || s[i] == '_')) return 0;
    return 1;
}

static int valid_lost_file_name(const char *name)
{
    size_t n = name ? strlen(name) : 0;
    if (n > 160 || n <= 11 || strncmp(name, "lost-", 5) != 0 || strcmp(name + n - 6, ".jsonl") != 0) return 0;
    for (size_t i = 5; i < n - 6; i++) {
        char c = name[i];
        if (!((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-')) return 0;
    }
    return 1;
}

static int step_validate(const pool_step *s, char *why, size_t cap)
{
    const char *a = s->action;
    if (!pool_valid_id(s->dir_id)) return snprintf(why, cap, "dir_id is malformed"), -1;
    if (!valid_token(a)) return snprintf(why, cap, "invalid action"), -1;
    if (s->trash_id[0] && !pool_valid_id(s->trash_id)) return snprintf(why, cap, "trash_id is malformed"), -1;
    if (s->result && *s->result && !valid_token(s->result)) return snprintf(why, cap, "invalid result"), -1;
    if (s->error_code && *s->error_code && !valid_token(s->error_code)) return snprintf(why, cap, "invalid error_code"), -1;
    if (s->attempts < 0 || s->updated < 0) return snprintf(why, cap, "negative attempts or updated"), -1;
    if (s->has_hide && s->hide && *s->hide && !pool_valid_path(s->hide)) return snprintf(why, cap, "hide is not a valid path"), -1;
    if (!strcmp(a, ACT_FOLDER_DELETE) || !strcmp(a, ACT_RMDIR) || !strcmp(a, ACT_FILE_DELETE)) {
        if (!pool_valid_path(args_get(&s->args, "path"))) return snprintf(why, cap, "action %s needs a valid \"path\" argument", a), -1;
    } else if (!strcmp(a, ACT_FOLDER_RENAME) || !strcmp(a, ACT_FILE_MOVE)) {
        if (!pool_valid_path(args_get(&s->args, "path")) || !pool_valid_path(args_get(&s->args, "new_path")))
            return snprintf(why, cap, "action %s needs valid \"path\" and \"new_path\" arguments", a), -1;
    } else if (!strcmp(a, ACT_DIR_RENAME)) {
        const char *nm = args_get(&s->args, "name");
        if (!nm || pool_name_problem(nm)) return snprintf(why, cap, "action dir_rename needs a valid \"name\" argument"), -1;
    } else if (!strcmp(a, ACT_TRASH_RESTORE) || !strcmp(a, ACT_TRASH_PURGE)) {
        if (!pool_valid_id(args_get(&s->args, "trash_id")))
            return snprintf(why, cap, "action %s needs a valid \"trash_id\" argument", a), -1;
    } else if (!strcmp(a, ACT_LOST_EXPORT) || !strcmp(a, ACT_DIR_FORGET)) {
        if (!valid_lost_file_name(args_get(&s->args, "file")))
            return snprintf(why, cap, "action %s needs a valid \"file\" argument", a), -1;
    } else if (!strcmp(a, ACT_STORE_UNREGISTER)) {
        const char *st = args_get(&s->args, "store");
        if (st && *st && !pool_valid_id(st)) return snprintf(why, cap, "action store_unregister needs a valid \"store\" argument"), -1;
    } else if (!strcmp(a, ACT_DRAIN_MOVE)) {
        const char *cur = args_get(&s->args, "current"), *ph = args_get(&s->args, "phase");
        if (cur && *cur &&
            (!pool_valid_path(cur) || !pool_valid_id(args_get(&s->args, "dest")) || !ph ||
             (strcmp(ph, PHASE_COPY) != 0 && strcmp(ph, PHASE_DELETE) != 0)))
            return snprintf(why, cap, "action drain_move names a file in transfer without valid current, dest and phase"), -1;
    }
    return 0;
}

int jr_validate(const pool_jr *j, char *why, size_t cap)
{
    char sub[300];
    for (size_t i = 0; i < j->n; i++) {
        const pool_op *o = &j->ops[i];
        if (!pool_valid_id(o->id)) return snprintf(why, cap, "ops[%zu]: id is malformed", i), -1;
        if (!valid_token(o->kind)) return snprintf(why, cap, "ops[%zu]: entry %s: invalid kind", i, o->id), -1;
        if (!pool_valid_id(o->pool)) return snprintf(why, cap, "ops[%zu]: entry %s: pool is malformed", i, o->id), -1;
        if (o->created < 0 || o->finished < 0) return snprintf(why, cap, "ops[%zu]: entry %s: negative time", i, o->id), -1;
        if (o->ns == 0) return snprintf(why, cap, "ops[%zu]: entry %s: no steps", i, o->id), -1;
        for (size_t k = 0; k < o->ns; k++)
            if (step_validate(&o->s[k], sub, sizeof sub) != 0)
                return snprintf(why, cap, "ops[%zu]: entry %s: steps[%zu]: %s", i, o->id, k, sub), -1;
        for (size_t k = 0; k < i; k++)
            if (!strcmp(j->ops[k].id, o->id)) return snprintf(why, cap, "ops[%zu]: duplicate id %s", i, o->id), -1;
    }
    return 0;
}

/* ---------------- decoding ---------------- */

static const char *const top_keys[] = { "version", "ops", NULL };
static const char *const op_keys[] = { "id", "kind", "pool", "args", "created", "finished", "ordered", "steps", NULL };
static const char *const step_keys[] = { "dir_id", "action", "args", "hide", "state", "trash_id", "result",
                                         "attempts", "error_code", "error", "updated", NULL };

static void set_id(char dst[POOL_ID_LEN + 1], const char *s)
{
    if (strlen(s) > POOL_ID_LEN) {
        strcpy(dst, "x"); /* never valid; validation reports it */
        return;
    }
    strcpy(dst, s);
}

static int decode_args(const pj_val *v, pool_args *a, char *why, size_t cap)
{
    if (!v || v->t == PJ_NULL) return 0;
    if (v->t != PJ_OBJ) return snprintf(why, cap, "args is not an object"), -1;
    for (size_t i = 0; i < v->n; i++) {
        const char *s;
        if (pj_dec_str(v->items[i], &s) != 0) return snprintf(why, cap, "args values must be strings"), -1;
        /* Go keeps a "" value of a decoded map and writes it back; so does this. */
        if (args_put(a, v->keys[i], s) != 0) return snprintf(why, cap, "out of memory"), -1;
    }
    return 0;
}

static char *opt_str(const char *s) { return *s ? strdup(s) : NULL; }

static int decode_step(const pj_val *v, pool_step *s, char *why, size_t cap)
{
    const char *dir, *action, *state, *trash, *result, *code, *err;
    const pj_val *hide;
    memset(s, 0, sizeof *s);
    if (pj_only_keys(v, step_keys, why, cap) != 0) return -1;
    if (pj_dec_str(pj_get(v, "dir_id"), &dir) != 0 || pj_dec_str(pj_get(v, "action"), &action) != 0 ||
        pj_dec_str(pj_get(v, "state"), &state) != 0 || pj_dec_str(pj_get(v, "trash_id"), &trash) != 0 ||
        pj_dec_str(pj_get(v, "result"), &result) != 0 || pj_dec_str(pj_get(v, "error_code"), &code) != 0 ||
        pj_dec_str(pj_get(v, "error"), &err) != 0 || pj_dec_int(pj_get(v, "attempts"), &s->attempts) != 0 ||
        pj_dec_int(pj_get(v, "updated"), &s->updated) != 0)
        return snprintf(why, cap, "a step field has the wrong type"), -1;
    set_id(s->dir_id, dir);
    set_id(s->trash_id, trash);
    if (!strcmp(state, "done")) s->done = 1;
    else if (strcmp(state, "pending") != 0) return snprintf(why, cap, "unknown step state \"%.32s\"", state), -1;
    s->action = strdup(action);
    s->result = opt_str(result);
    s->error_code = opt_str(code);
    s->error = opt_str(err);
    hide = pj_get(v, "hide");
    if (hide && hide->t != PJ_NULL) {
        const char *h;
        if (pj_dec_str(hide, &h) != 0) return snprintf(why, cap, "hide has the wrong type"), -1;
        s->has_hide = 1;
        s->hide = strdup(h);
        if (!s->hide) return snprintf(why, cap, "out of memory"), -1;
    }
    if (!s->action) return snprintf(why, cap, "out of memory"), -1;
    return decode_args(pj_get(v, "args"), &s->args, why, cap);
}

static int decode_op(const pj_val *v, pool_op *o, char *why, size_t cap)
{
    const char *id, *kind, *pool;
    const pj_val *steps;
    memset(o, 0, sizeof *o);
    if (!v || v->t == PJ_NULL) return snprintf(why, cap, "entry is null"), -1;
    if (pj_only_keys(v, op_keys, why, cap) != 0) return -1;
    if (pj_dec_str(pj_get(v, "id"), &id) != 0 || pj_dec_str(pj_get(v, "kind"), &kind) != 0 ||
        pj_dec_str(pj_get(v, "pool"), &pool) != 0 || pj_dec_int(pj_get(v, "created"), &o->created) != 0 ||
        pj_dec_int(pj_get(v, "finished"), &o->finished) != 0 || pj_dec_bool(pj_get(v, "ordered"), &o->ordered) != 0)
        return snprintf(why, cap, "an entry field has the wrong type"), -1;
    set_id(o->id, id);
    set_id(o->pool, pool);
    if (!(o->kind = strdup(kind))) return snprintf(why, cap, "out of memory"), -1;
    if (decode_args(pj_get(v, "args"), &o->args, why, cap) != 0) return -1;
    steps = pj_get(v, "steps");
    if (steps && steps->t != PJ_NULL) {
        if (steps->t != PJ_ARR) return snprintf(why, cap, "steps is not a list"), -1;
        if (steps->n && !(o->s = calloc(steps->n, sizeof *o->s))) return snprintf(why, cap, "out of memory"), -1;
        for (size_t i = 0; i < steps->n; i++) {
            o->ns = i + 1;
            if (decode_step(steps->items[i], &o->s[i], why, cap) != 0) return -1;
        }
    }
    return 0;
}

int jr_decode(const char *data, size_t len, pool_jr *out, char *why, size_t cap)
{
    char perr[128], sub[400];
    long long version;
    const pj_val *ops;
    size_t i = 0;
    memset(out, 0, sizeof *out);
    while (i < len && (data[i] == ' ' || data[i] == '\t' || data[i] == '\n' || data[i] == '\r')) i++;
    if (i == len || data[i] != '{') return snprintf(why, cap, "not a JSON object"), -1;
    pj_val *doc = pj_parse(data, len, perr, sizeof perr);
    if (!doc) return snprintf(why, cap, "%s", perr), -1;
    if (pj_only_keys(doc, top_keys, why, cap) != 0) goto bad;
    if (pj_dec_int(pj_get(doc, "version"), &version) != 0) {
        snprintf(why, cap, "version has the wrong type");
        goto bad;
    }
    if (version != 1) {
        snprintf(why, cap, "unsupported version %lld (this build reads version 1)", version);
        goto bad;
    }
    ops = pj_get(doc, "ops");
    if (ops && ops->t != PJ_NULL) {
        if (ops->t != PJ_ARR) {
            snprintf(why, cap, "ops is not a list");
            goto bad;
        }
        if (ops->n && !(out->ops = calloc(ops->n, sizeof *out->ops))) {
            snprintf(why, cap, "out of memory");
            goto bad;
        }
        for (size_t k = 0; k < ops->n; k++) {
            out->n = k + 1;
            if (decode_op(ops->items[k], &out->ops[k], sub, sizeof sub) != 0) {
                snprintf(why, cap, "ops[%zu]: %s", k, sub);
                goto bad;
            }
        }
    }
    pj_free(doc);
    if (jr_validate(out, why, cap) != 0) {
        jr_free(out);
        return -1;
    }
    return 0;
bad:
    pj_free(doc);
    jr_free(out);
    return -1;
}

static void enc_args(pj_buf *b, const char *key, const pool_args *a)
{
    if (!a->n) return; /* omitempty */
    pb_key(b, key);
    pb_c(b, '{');
    for (size_t i = 0; i < a->n; i++) pb_kstr(b, a->kv[i].k, a->kv[i].v);
    pb_c(b, '}');
}

char *jr_encode(const pool_jr *j, size_t *len, char *why, size_t cap)
{
    pj_buf b;
    if (jr_validate(j, why, cap) != 0) return NULL;
    pb_init(&b);
    pb_s(&b, "{\"version\":1,\"ops\":[");
    for (size_t i = 0; i < j->n; i++) {
        const pool_op *o = &j->ops[i];
        pb_sep(&b);
        pb_c(&b, '{');
        pb_kstr(&b, "id", o->id);
        pb_kstr(&b, "kind", o->kind);
        pb_kstr(&b, "pool", o->pool);
        enc_args(&b, "args", &o->args);
        pb_kint(&b, "created", o->created);
        if (o->finished) pb_kint(&b, "finished", o->finished);
        if (o->ordered) pb_kbool(&b, "ordered", 1);
        pb_key(&b, "steps");
        pb_c(&b, '[');
        for (size_t k = 0; k < o->ns; k++) {
            const pool_step *s = &o->s[k];
            pb_sep(&b);
            pb_c(&b, '{');
            pb_kstr(&b, "dir_id", s->dir_id);
            pb_kstr(&b, "action", s->action);
            enc_args(&b, "args", &s->args);
            if (s->has_hide) pb_kstr(&b, "hide", s->hide ? s->hide : "");
            pb_kstr(&b, "state", s->done ? "done" : "pending");
            if (s->trash_id[0]) pb_kstr(&b, "trash_id", s->trash_id);
            if (s->result && *s->result) pb_kstr(&b, "result", s->result);
            if (s->attempts) pb_kint(&b, "attempts", s->attempts);
            if (s->error_code && *s->error_code) pb_kstr(&b, "error_code", s->error_code);
            if (s->error && *s->error) pb_kstr(&b, "error", s->error);
            if (s->updated) pb_kint(&b, "updated", s->updated);
            pb_c(&b, '}');
        }
        pb_s(&b, "]}");
    }
    pb_s(&b, "]}");
    size_t n;
    char *compact = pb_take(&b, &n);
    if (!compact) return snprintf(why, cap, "out of memory"), NULL;
    char *pretty = pj_indent(compact, n, len);
    free(compact);
    if (!pretty) return snprintf(why, cap, "out of memory"), NULL;
    char *withnl = realloc(pretty, *len + 2);
    if (!withnl) {
        free(pretty);
        return snprintf(why, cap, "out of memory"), NULL;
    }
    withnl[(*len)++] = '\n';
    withnl[*len] = '\0';
    return withnl;
}

void jr_prune(pool_jr *j)
{
    size_t finished = 0;
    for (size_t i = 0; i < j->n; i++)
        if (op_done(&j->ops[i])) finished++;
    while (finished > POOL_MAX_FINISHED_OPS) {
        /* drop the finished entry with the oldest finished time (the first such in file order) */
        size_t oldest = j->n;
        for (size_t i = 0; i < j->n; i++) {
            if (!op_done(&j->ops[i])) continue;
            if (oldest == j->n || j->ops[i].finished < j->ops[oldest].finished) oldest = i;
        }
        if (oldest == j->n) break;
        op_free(&j->ops[oldest]);
        memmove(&j->ops[oldest], &j->ops[oldest + 1], (j->n - oldest - 1) * sizeof *j->ops);
        j->n--;
        finished--;
    }
}

/* ---------------- hide filters ---------------- */

static int hide_add(pool_hides *h, const char *dir, const char *prefix)
{
    for (size_t i = 0; i < h->n; i++)
        if (!strcmp(h->h[i].dir_id, dir) && !strcmp(h->h[i].prefix, prefix)) return 0;
    pool_hide *nh = realloc(h->h, (h->n + 1) * sizeof *nh);
    if (!nh) return -1;
    h->h = nh;
    pool_cpy(h->h[h->n].dir_id, sizeof h->h[h->n].dir_id, dir);
    if (!(h->h[h->n].prefix = strdup(prefix))) return -1;
    h->n++;
    return 0;
}

void hides_free(pool_hides *h)
{
    for (size_t i = 0; i < h->n; i++) free(h->h[i].prefix);
    free(h->h);
    h->h = NULL;
    h->n = 0;
}

int jr_hides(const pool_jr *j, pool_hides *h)
{
    memset(h, 0, sizeof *h);
    for (size_t i = 0; i < j->n; i++) {
        const pool_op *o = &j->ops[i];
        for (size_t k = 0; k < o->ns; k++) {
            const pool_step *s = &o->s[k];
            const char *a = s->action;
            int rc = 0;
            if (!s->done && action_disk(a)) {
                if (!strcmp(a, ACT_DIR_FORGET)) rc |= hide_add(h, s->dir_id, HIDE_LEAVING);
                else if (!strcmp(a, ACT_DRAIN_MOVE)) rc |= hide_add(h, s->dir_id, HIDE_NONEW);
                else if (!strcmp(a, ACT_DRAIN_REMOVE)) {
                    rc |= hide_add(h, s->dir_id, HIDE_NONEW);
                    rc |= hide_add(h, s->dir_id, HIDE_LEAVING);
                }
                const char *cur = args_get(&s->args, "current");
                if (!strcmp(a, ACT_DRAIN_MOVE) && cur && *cur) {
                    const char *ph = args_get(&s->args, "phase"), *dest = args_get(&s->args, "dest");
                    if (ph && !strcmp(ph, PHASE_COPY) && pool_valid_id(dest)) rc |= hide_add(h, dest, cur);
                    else if (ph && !strcmp(ph, PHASE_DELETE)) rc |= hide_add(h, s->dir_id, cur);
                }
            }
            if (s->done && (!strcmp(a, ACT_DIR_FORGET) || !strcmp(a, ACT_DRAIN_REMOVE)) && s->result &&
                (!strcmp(s->result, RES_APPLIED) || !strcmp(s->result, RES_ALREADY)))
                rc |= hide_add(h, s->dir_id, HIDE_LEAVING);
            if (!s->done && s->has_hide) rc |= hide_add(h, s->dir_id, s->hide ? s->hide : "");
            if (rc) {
                hides_free(h);
                return -1;
            }
        }
    }
    return 0;
}

static int is_mark(const char *p) { return p[0] == '\x01'; }

int hides_covers(const pool_hides *h, const char *dir_id, const char *path)
{
    for (size_t i = 0; h && i < h->n; i++)
        if (!strcmp(h->h[i].dir_id, dir_id) && !is_mark(h->h[i].prefix) && pool_path_covers(h->h[i].prefix, path)) return 1;
    return 0;
}

int hides_marked(const pool_hides *h, const char *dir_id, const char *mark)
{
    for (size_t i = 0; h && i < h->n; i++)
        if (!strcmp(h->h[i].dir_id, dir_id) && !strcmp(h->h[i].prefix, mark)) return 1;
    return 0;
}

int hides_any(const pool_hides *h, const char *dir_id)
{
    for (size_t i = 0; h && i < h->n; i++)
        if (!strcmp(h->h[i].dir_id, dir_id)) return 1;
    return 0;
}
