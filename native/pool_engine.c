/* pool_engine.c - operations of a pool that take a commit on more than one member, run through the
 * journal: the steps and their replay (linux/pool/engine.go), the folder operations
 * (folderops.go) and the whole-pool operations (lifecycle.go).
 *
 * Roll forward only: once an entry is written the operation is going to be completed. A step
 * that cannot run now stays pending and is replayed at start, by the reconciler and before a
 * request touches the pool. Replays are idempotent: a `not_found` from the core counts as done
 * when the member no longer holds the source path (path steps) or, for a step on a whole member
 * directory, when the catalog says the member is already where the step wants it.
 *
 * Every function here that writes expects the caller to hold a->data_mu (the pool write mutex), except
 * engine_reconcile_all and engine_before_request, which take it themselves. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "pool_int.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* ---------------- catalog (`status`) ---------------- */

int catalog_load(pcatalog *c, perr *e)
{
    pcli_res r;
    const char *args[] = { "status", NULL };
    memset(c, 0, sizeof *c);
    if (core_do(&r, e, args) != 0) {
        pcli_free(&r);
        return -1;
    }
    c->doc = r.doc;
    c->usable = pj_getb(c->doc, "initialized") && !strcmp(pj_gets(c->doc, "kind", ""), "authoritative");
    return 0;
}

void catalog_free(pcatalog *c)
{
    pj_free(c->doc);
    c->doc = NULL;
}

static const pj_val *find_in(const pj_val *doc, const char *list, const char *id)
{
    const pj_val *a = pj_get(doc, list);
    for (size_t i = 0; a && a->t == PJ_ARR && i < a->n; i++)
        if (!strcmp(pj_gets(a->items[i], "id", ""), id)) return a->items[i];
    return NULL;
}

int catalog_where(const pcatalog *c, const char *dir_id, const char **trash_id)
{
    const pj_val *d;
    if (trash_id) *trash_id = "";
    if (find_in(c->doc, "dirs", dir_id)) return WHERE_LIVE;
    if ((d = find_in(c->doc, "trashed_dirs", dir_id))) {
        if (trash_id) *trash_id = pj_gets(d, "trash_id", "");
        return WHERE_BIN;
    }
    if (find_in(c->doc, "purged_dirs", dir_id)) return WHERE_PURGED;
    return WHERE_ABSENT;
}

const pj_val *catalog_dir(const pcatalog *c, const char *dir_id) { return find_in(c->doc, "dirs", dir_id); }

int catalog_plain_names(const pcatalog *c, char ***names, size_t *n)
{
    const pj_val *a = pj_get(c->doc, "dirs");
    size_t cnt = a && a->t == PJ_ARR ? a->n : 0, k = 0;
    char **out = calloc(cnt ? cnt : 1, sizeof *out);
    if (!out) return -1;
    for (size_t i = 0; i < cnt; i++) {
        const char *nm = pj_gets(a->items[i], "name", "");
        if (!*nm || pool_reserved_name(nm)) continue;
        if (!(out[k] = strdup(nm))) {
            free_names(out, k);
            return -1;
        }
        k++;
    }
    *names = out;
    *n = k;
    return 0;
}

void free_names(char **names, size_t n)
{
    for (size_t i = 0; i < n; i++) free(names[i]);
    free(names);
}

/* ---------------- entries ---------------- */

int op_new(pool_op *o, const char *kind, const char *pool_id, int ordered, const char *const *kv)
{
    memset(o, 0, sizeof *o);
    if (pool_new_id(o->id) != 0 || !(o->kind = strdup(kind))) {
        op_free(o);
        return -1;
    }
    pool_cpy(o->pool, sizeof o->pool, pool_id);
    o->created = pool_now();
    o->ordered = ordered;
    for (int i = 0; kv && kv[i]; i += 2)
        if (kv[i + 1] && args_set(&o->args, kv[i], kv[i + 1]) != 0) {
            op_free(o);
            return -1;
        }
    return 0;
}

/* 1 when the journal holds the entry (it was written). */
static int op_recorded(const char *id)
{
    pool_op o;
    if (sys_jr_get(id, &o) != 0) return 0;
    op_free(&o);
    return 1;
}

static void replace_op(pool_op *dst, pool_op *src)
{
    op_free(dst);
    *dst = *src;
    memset(src, 0, sizeof *src);
}

typedef struct {
    size_t i;
    int done, attempt, set_error;
    const char *trash, *result, *code, *msg;
} step_upd;

static int step_upd_fn(pool_op *o, void *arg, perr *e)
{
    step_upd *u = arg;
    if (u->i >= o->ns) return perr_set(e, PK_INTERNAL, "journal entry %s has no step %zu", o->id, u->i);
    pool_step *s = &o->s[u->i];
    if (u->attempt) s->attempts++;
    if (u->done) {
        s->done = 1;
        pool_cpy(s->trash_id, sizeof s->trash_id, u->trash && pool_valid_id(u->trash) ? u->trash : "");
        free(s->result);
        s->result = u->result ? strdup(u->result) : NULL;
    }
    if (u->set_error || u->done) {
        free(s->error_code);
        free(s->error);
        s->error_code = u->code && *u->code ? strdup(u->code) : NULL;
        s->error = NULL;
        if (u->msg && *u->msg) {
            size_t n = strlen(u->msg);
            if (n > POOL_MAX_STEP_ERROR) n = POOL_MAX_STEP_ERROR;
            s->error = strndup(u->msg, n);
        }
    }
    s->updated = pool_now();
    return 0;
}

/* Records why a pending step did not run; writes only when that changed. */
static int note(pool_op *o, size_t i, const char *code, const char *msg, perr *e)
{
    char clipped[POOL_MAX_STEP_ERROR + 1];
    snprintf(clipped, sizeof clipped, "%s", msg);
    const pool_step *s = &o->s[i];
    if (s->error_code && !strcmp(s->error_code, code) && s->error && !strcmp(s->error, clipped)) return 0;
    step_upd u = { .i = i, .set_error = 1, .code = code, .msg = clipped };
    pool_op stored;
    if (sys_jr_update(o->id, step_upd_fn, &u, &stored, e) != 0) return -1;
    replace_op(o, &stored);
    return 0;
}

/* ---------------- member commands ---------------- */

/* Runs one command on a member; key (optional) names the id the answer must carry. */
static int member_cmd(perr *e, char trash[POOL_ID_LEN + 1], const char *key, int key_required, const char *const args[])
{
    pcli_res r;
    if (trash) trash[0] = '\0';
    if (core_do(&r, e, args) != 0) {
        pcli_free(&r);
        return -1;
    }
    if (key) {
        const char *id = pj_gets(r.doc, key, "");
        if (pool_valid_id(id)) {
            if (trash) pool_cpy(trash, POOL_ID_LEN + 1, id);
        } else if (key_required) {
            pcli_free(&r);
            perr_set(e, PK_CORE, "core %s did not return %s", args[0], key);
            snprintf(e->code, sizeof e->code, "cli_bad_output");
            e->status = 500;
            e->retry = 0;
            return -1;
        }
    }
    pcli_free(&r);
    return 0;
}

static int view_open_dir(pview *v, const char *dir, int mode, int stores, perr *e)
{
    const char *dirs[1] = { dir };
    return view_open_dirs(v, dirs, 1, mode, stores, 1, e);
}

/* The member is proven and holds nothing at path (raw look, no hide filters). */
static int source_absent(const char *dir, const char *path, char *why, size_t cap)
{
    pview v;
    perr e = { 0 };
    pfacts f;
    int absent = 0;
    if (view_open_dir(&v, dir, VIEW_LIST, STORES_NONE, &e) != 0) {
        snprintf(why, cap, "%.290s", e.msg);
        perr_clear(&e);
        return 0;
    }
    pmem *m = &v.m[0];
    if (m->proof != PF_PROVEN) {
        snprintf(why, cap, "the member could not be proven%s%s", m->err[0] ? ": " : "", m->err);
    } else if (view_facts(&v, m, path, 0, NULL, &f, &e) != 0) {
        snprintf(why, cap, "%.290s", e.msg);
    } else if (f.kind != K_NONE) {
        snprintf(why, cap, "the path is still there");
    } else {
        absent = 1;
    }
    view_close(&v);
    perr_clear(&e);
    return absent;
}

/* Creates the parent folder of path on a member that does not hold it. */
static int ensure_parent(const char *dir, const char *path, perr *e)
{
    char parent[POOL_MAX_PATH + 1];
    pool_split(path, parent, sizeof parent);
    if (!parent[0]) return 0;
    pview v;
    pfacts f;
    if (view_open_dir(&v, dir, VIEW_LIST, STORES_NONE, e) != 0) return -1;
    int rc = 0;
    if (v.m[0].proof != PF_PROVEN) {
        rc = perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the member could not be proven");
    } else if (view_facts(&v, &v.m[0], parent, 0, NULL, &f, e) != 0) {
        rc = -1;
    } else if (f.kind == K_FILE) {
        rc = perr_set(e, PK_CONFLICT, "path conflict: a parent of the destination is a file");
        pool_cpy(e->clash, sizeof e->clash, "file_at_ancestor");
    } else if (f.kind != K_FOLDER) {
        const char *args[] = { "folder-create", dir, parent, NULL };
        rc = member_cmd(e, NULL, NULL, 0, args);
    }
    view_close(&v);
    return rc;
}

/* ---------------- member states ---------------- */

enum { MS_USABLE, MS_AWAY, MS_MISSING, MS_FAILED, MS_UNKNOWN };

typedef struct mstate {
    char dir[POOL_ID_LEN + 1];
    int st, binned;
    char detail[300];
} mstate;

typedef struct mstates {
    mstate *m;
    size_t n;
    int pool_not_live;
} mstates;

static void ms_free(mstates *ms)
{
    free(ms->m);
    memset(ms, 0, sizeof *ms);
}

static const mstate *ms_of(const mstates *ms, const char *dir)
{
    for (size_t i = 0; i < ms->n; i++)
        if (!strcmp(ms->m[i].dir, dir)) return &ms->m[i];
    return NULL;
}

static int member_states(const pool_def *p, mstates *ms, perr *e)
{
    memset(ms, 0, sizeof *ms);
    ms->pool_not_live = p->state != PS_LIVE;
    if (!p->nm) return 0;
    const char **dirs = calloc(p->nm, sizeof *dirs);
    ms->m = calloc(p->nm, sizeof *ms->m);
    if (!dirs || !ms->m) {
        free(dirs);
        ms_free(ms);
        return perr_set(e, PK_INTERNAL, "out of memory");
    }
    for (size_t i = 0; i < p->nm; i++) dirs[i] = p->m[i].dir_id;
    pview v;
    if (view_open(&v, p, dirs, p->nm, VIEW_ROOT, STORES_INSIGHTS, 1, e) != 0) {
        free(dirs);
        ms_free(ms);
        return -1;
    }
    free(dirs);
    for (size_t i = 0; i < v.n; i++) {
        pmem *m = &v.m[i];
        mstate *s = &ms->m[ms->n++];
        pool_cpy(s->dir, sizeof s->dir, m->dir);
        s->binned = p->m[i].trash_id[0] != '\0';
        if (m->proof == PF_ERROR && !strcmp(m->err, "not_found")) {
            s->st = MS_MISSING;
            snprintf(s->detail, sizeof s->detail, "the member directory is not a live directory of the catalog");
        } else if (m->proof == PF_ERROR) {
            s->st = MS_FAILED;
            snprintf(s->detail, sizeof s->detail, "the member failed its proof: %s", m->err);
        } else if (m->proof == PF_PROVEN && m->online && m->writable) {
            s->st = MS_USABLE;
        } else {
            s->st = MS_AWAY;
            snprintf(s->detail, sizeof s->detail, "the member's store is not available");
        }
    }
    view_close(&v);
    return 0;
}

/* ---------------- directory-level steps (lifecycle.go applyDir) ---------------- */

int drain_apply_remove(const pool_op *o, const pool_step *s, const char **result, perr *e);

static int member_name(const pool_def *p, const pool_member *m, char *out, size_t cap, perr *e)
{
    if (pool_member_dir_name(p->id, m->seq, p->name, out, cap) != 0)
        return perr_set(e, PK_INVALID, "invalid name: the member directory name would be invalid");
    return 0;
}

static int where_after_not_found(const char *dir, const char **trash, char trash_buf[POOL_ID_LEN + 1], perr *cause, perr *e)
{
    pcatalog c;
    perr ce = { 0 };
    if (catalog_load(&c, &ce) != 0) {
        perr_set(e, cause->kind, "%s (the catalog could not be read: %s)", cause->msg, ce.msg);
        perr_clear(&ce);
        return -1;
    }
    if (!c.usable) {
        catalog_free(&c);
        return perr_set(e, PK_STEP_WAITS, "the step waits: the catalog is not usable now");
    }
    const char *t;
    int w = catalog_where(&c, dir, &t);
    pool_cpy(trash_buf, POOL_ID_LEN + 1, t);
    *trash = trash_buf;
    catalog_free(&c);
    return w;
}

static int apply_dir(const pool_op *o, const pool_step *s, char trash[POOL_ID_LEN + 1], const char **result, perr *e)
{
    const char *a = s->action;
    char name[300], tb[POOL_ID_LEN + 1];
    const char *ct;
    if (action_disk(a)) {
        if (!strcmp(a, ACT_DRAIN_REMOVE)) return drain_apply_remove(o, s, result, e);
        return forget_apply(o, s, result, e);
    }
    pool_def p;
    if (sys_pool(o->pool, &p) != 0) return perr_set(e, PK_MEMBER_MISSING, "the shared directory is not in the registry");
    int rc = -1;
    const pool_member *m = pool_member_by_dir(&p, s->dir_id);
    if (!m) {
        perr_set(e, PK_INTERNAL, "the directory is not a member of the shared directory");
        goto out;
    }
    if (!strcmp(a, ACT_DIR_RENAME)) {
        if (member_name(&p, m, name, sizeof name, e) != 0) goto out;
        const char *args[] = { "dir-rename", s->dir_id, name, NULL };
        if (member_cmd(e, NULL, NULL, 0, args) == 0) {
            *result = RES_APPLIED;
            rc = 0;
            goto out;
        }
        if (!perr_is_core(e, "not_found")) goto out;
        perr cause = *e;
        cause.extra = NULL;
        int w = where_after_not_found(s->dir_id, &ct, tb, &cause, e);
        if (w < 0) goto out;
        if (w == WHERE_BIN) perr_set(e, PK_STEP_WAITS, "the step waits: the member is in the bin; it is renamed once it is restored");
        else if (w == WHERE_LIVE) perr_set(e, PK_CORE, "%s", cause.msg), snprintf(e->code, sizeof e->code, "not_found");
        else perr_set(e, PK_MEMBER_MISSING, "the member directory is not in the catalog (%s)", w == WHERE_PURGED ? "purged" : "absent");
        goto out;
    }
    if (!strcmp(a, ACT_DIR_DELETE)) {
        if (p.state != PS_DELETED && p.state != PS_PURGING) {
            perr_set(e, PK_STEP_WAITS, "the step waits: the shared directory is not deleted");
            goto out;
        }
        const char *args[] = { "dir-delete", s->dir_id, NULL };
        if (member_cmd(e, trash, "trash_id", 1, args) == 0) {
            *result = RES_APPLIED;
            rc = 0;
            goto out;
        }
        if (!perr_is_core(e, "not_found")) goto out;
        perr cause = *e;
        cause.extra = NULL;
        int w = where_after_not_found(s->dir_id, &ct, tb, &cause, e);
        if (w < 0) goto out;
        if (w == WHERE_BIN) {
            pool_cpy(trash, POOL_ID_LEN + 1, ct);
            *result = RES_ALREADY;
            perr_clear(e);
            rc = 0;
        } else if (w == WHERE_LIVE) {
            perr_set(e, PK_CORE, "%s", cause.msg);
            snprintf(e->code, sizeof e->code, "not_found");
        } else {
            *result = RES_MEMBER_GONE;
            perr_clear(e);
            rc = 0;
        }
        goto out;
    }
    if (!strcmp(a, ACT_TRASH_RESTORE) || !strcmp(a, ACT_TRASH_PURGE)) {
        int restore = !strcmp(a, ACT_TRASH_RESTORE);
        const char *tid = args_get(&s->args, "trash_id");
        if (restore ? p.state != PS_LIVE : p.state != PS_PURGING) {
            perr_set(e, PK_STEP_WAITS, restore ? "the step waits: the shared directory is not live"
                                               : "the step waits: the shared directory is not being deleted permanently");
            goto out;
        }
        const char *args[] = { restore ? "trash-restore" : "trash-purge", tid, NULL };
        if (member_cmd(e, NULL, NULL, 0, args) == 0) {
            *result = RES_APPLIED;
            rc = 0;
            goto out;
        }
        if (!perr_is_core(e, "not_found")) goto out;
        perr cause = *e;
        cause.extra = NULL;
        int w = where_after_not_found(s->dir_id, &ct, tb, &cause, e);
        if (w < 0) goto out;
        if (restore && w == WHERE_LIVE) {
            *result = RES_ALREADY;
            perr_clear(e);
            rc = 0;
        } else if (!restore && (w == WHERE_PURGED || w == WHERE_ABSENT)) {
            *result = RES_ALREADY;
            perr_clear(e);
            rc = 0;
        } else if (w == WHERE_BIN && strcmp(ct, tid) != 0 && pool_valid_id(ct)) {
            /* restored and deleted again under another bin item */
            const char *args2[] = { restore ? "trash-restore" : "trash-purge", ct, NULL };
            perr_clear(e);
            if (member_cmd(e, NULL, NULL, 0, args2) == 0) {
                *result = RES_APPLIED;
                rc = 0;
            }
        } else if (!restore && w == WHERE_LIVE) {
            perr_set(e, PK_STEP_WAITS, "the step waits: the member is not in the bin yet");
        } else if (w == WHERE_BIN) {
            perr_move(e, &cause);
        } else {
            perr_set(e, PK_MEMBER_MISSING, "the member directory is not in the catalog: it cannot be restored");
        }
        goto out;
    }
    perr_set(e, PK_INTERNAL, "this build cannot replay the action %s", a);
out:
    pool_def_free(&p);
    return rc;
}

static int apply_step(const pool_op *o, const pool_step *s, char trash[POOL_ID_LEN + 1], const char **result, perr *e)
{
    const char *a = s->action, *path = args_get(&s->args, "path"), *np = args_get(&s->args, "new_path");
    int rc;
    trash[0] = '\0';
    if (action_dir_level(a)) return apply_dir(o, s, trash, result, e);
    if (!strcmp(a, ACT_FOLDER_DELETE)) {
        const char *args[] = { "folder-delete", s->dir_id, path, NULL };
        rc = member_cmd(e, trash, "trash_id", 1, args);
    } else if (!strcmp(a, ACT_RMDIR)) {
        const char *args[] = { "rmdir", s->dir_id, path, NULL };
        rc = member_cmd(e, trash, "trash_id", 0, args);
    } else if (!strcmp(a, ACT_FOLDER_RENAME)) {
        const char *args[] = { "folder-rename", s->dir_id, path, np, NULL };
        rc = member_cmd(e, NULL, NULL, 0, args);
    } else if (!strcmp(a, ACT_FILE_DELETE)) {
        const char *args[] = { "delete", s->dir_id, path, NULL };
        rc = member_cmd(e, trash, "trash_id", 1, args);
    } else if (!strcmp(a, ACT_FILE_MOVE)) {
        rc = ensure_parent(s->dir_id, np, e);
        if (rc == 0) {
            const char *args[] = { "move", s->dir_id, path, np, NULL };
            rc = member_cmd(e, NULL, NULL, 0, args);
        }
    } else {
        return perr_set(e, PK_INTERNAL, "this build cannot replay the action %s", a);
    }
    if (rc == 0) {
        *result = RES_APPLIED;
        return 0;
    }
    if (perr_is_core(e, "not_found")) {
        char why[300];
        if (source_absent(s->dir_id, path, why, sizeof why)) {
            perr_clear(e);
            trash[0] = '\0';
            *result = RES_ALREADY;
            return 0;
        }
        size_t l = strlen(e->msg);
        snprintf(e->msg + l, sizeof e->msg - l, " (%s)", why);
    }
    return -1;
}

static int set_member_trash_fn(pool_reg *r, void *arg, perr *e)
{
    const char **a = arg; /* pool, dir, trash */
    pool_def *p = reg_find(r, a[0]);
    (void)e;
    for (size_t i = 0; p && i < p->nm; i++)
        if (!strcmp(p->m[i].dir_id, a[1])) pool_cpy(p->m[i].trash_id, sizeof p->m[i].trash_id, a[2]);
    return 0;
}

static int set_member_trash(const char *pool_id, const char *dir, const char *trash, perr *e)
{
    pool_def p;
    if (sys_pool(pool_id, &p) == 0) {
        const pool_member *m = pool_member_by_dir(&p, dir);
        int same = !m || !strcmp(m->trash_id, trash);
        pool_def_free(&p);
        if (same) return 0;
    }
    const char *a[3] = { pool_id, dir, trash };
    return sys_reg_update(set_member_trash_fn, a, e);
}

static void after_dir_step(const pool_op *o, const pool_step *s)
{
    perr e = { 0 };
    if (!s->done || !s->result || (strcmp(s->result, RES_APPLIED) && strcmp(s->result, RES_ALREADY))) return;
    int rc = 0;
    if (!strcmp(s->action, ACT_DIR_DELETE) && s->trash_id[0]) rc = set_member_trash(o->pool, s->dir_id, s->trash_id, &e);
    else if (!strcmp(s->action, ACT_TRASH_RESTORE)) rc = set_member_trash(o->pool, s->dir_id, "", &e);
    if (rc) pool_log("WARNING", "journal entry %s: the registry could not be updated after %s: %s (brought in line at the next pass)",
                     o->id, s->action, e.msg);
    perr_clear(&e);
}

/* ---------------- running steps ---------------- */

__thread perr *engine_step_capture;

int engine_exec_step(pool_op *o, size_t i, perr *runerr)
{
    char trash[POOL_ID_LEN + 1] = "";
    const char *result = NULL;
    perr e = { 0 };
    pool_hook("before_commit", o, i);
    pool_step *s = &o->s[i];
    int dir_level = action_dir_level(s->action);
    if (apply_step(o, s, trash, &result, &e) != 0) {
        const char *code = SERR_FAILED;
        if (e.kind == PK_STEP_WAITS) {
            code = SERR_POOL_STATE;
            sys_note_failure(o->id);
        } else if (perr_unavailable(&e)) {
            code = SERR_UNAVAILABLE;
            if (dir_level) sys_note_failure(o->id);
        } else if (e.kind == PK_MEMBER_MISSING) {
            code = SERR_MEMBER_MISSING;
            sys_note_failure(o->id);
        } else {
            sys_note_failure(o->id);
            pool_log("WARNING", "journal entry %s (%s): step %zu (%s) failed and stays pending: %s", o->id, o->kind, i + 1,
                     s->action, e.msg);
        }
        step_upd u = { .i = i, .attempt = 1, .set_error = 1, .code = code, .msg = e.msg };
        pool_op stored;
        int rc = sys_jr_update(o->id, step_upd_fn, &u, &stored, runerr);
        if (rc == 0) replace_op(o, &stored);
        if (engine_step_capture) perr_move(engine_step_capture, &e);
        perr_clear(&e);
        return rc;
    }
    perr_clear(&e);
    pool_hook("after_commit", o, i);
    step_upd u = { .i = i, .attempt = 1, .done = 1, .trash = trash, .result = result };
    pool_op stored;
    if (sys_jr_update(o->id, step_upd_fn, &u, &stored, runerr) != 0) {
        size_t l = strlen(runerr->msg);
        snprintf(runerr->msg + l, sizeof runerr->msg - l, " (a member took its commit, but the journal could not be updated)");
        return -1;
    }
    replace_op(o, &stored);
    if (dir_level) after_dir_step(o, &o->s[i]);
    else if (o->s[i].trash_id[0]) bin_record(o); /* the link the bin needs to show one row (plan §3.7) */
    if (op_done(o)) pool_log("INFO", "journal entry %s (%s) finished on all %zu members", o->id, o->kind, o->ns);
    pool_hook("after_record", o, i);
    return 0;
}

static int run_steps(pool_op *o, const mstates *ms, int force, perr *e)
{
    for (size_t i = 0; i < o->ns; i++) {
        if (o->s[i].done) continue;
        const pool_step *s = &o->s[i];
        const mstate *st = ms ? ms_of(ms, s->dir_id) : NULL;
        int state = st ? st->st : MS_UNKNOWN;
        int rc = 0;
        if (action_background(s->action)) {
            /* the moving of a drain has its own runner */
        } else if (action_dir_level(s->action)) {
            if (force || !sys_throttled(o->id)) rc = engine_exec_step(o, i, e);
        } else if (state == MS_USABLE && !action_known(s->action)) {
            char msg[200];
            snprintf(msg, sizeof msg, "this build cannot replay the action \"%s\"", s->action);
            rc = note(o, i, SERR_UNSUPPORTED, msg, e);
        } else if (state == MS_USABLE && !force && sys_throttled(o->id)) {
            /* left alone for a moment */
        } else if (state == MS_USABLE) {
            rc = engine_exec_step(o, i, e);
        } else if (state == MS_AWAY) {
            rc = note(o, i, SERR_UNAVAILABLE, st->detail, e);
        } else if (state == MS_MISSING && (ms->pool_not_live || st->binned)) {
            rc = note(o, i, SERR_POOL_STATE, "the member is in the bin; the step runs when the shared directory is restored", e);
        } else if (state == MS_MISSING) {
            rc = note(o, i, SERR_MEMBER_MISSING, st->detail, e);
        } else if (state == MS_FAILED) {
            rc = note(o, i, SERR_FAILED, st->detail, e);
        } else {
            rc = note(o, i, "not_a_member", "the directory is not a member of the shared directory", e);
        }
        if (rc) return -1;
        if (o->ordered && !o->s[i].done) break;
    }
    return 0;
}

static int needs_probe(const pool_jr *pending)
{
    for (size_t i = 0; i < pending->n; i++)
        for (size_t k = 0; k < pending->ops[i].ns; k++)
            if (!pending->ops[i].s[k].done && !action_dir_level(pending->ops[i].s[k].action)) return 1;
    return 0;
}

int engine_reconcile_pool(const char *pool_id, int force, int *replayed, perr *e)
{
    pool_jr pending;
    pool_def p;
    mstates ms = { 0 };
    int rc = 0;
    if (replayed) *replayed = 0;
    if (sys_jr_pending(pool_id, &pending) != 0) return perr_set(e, PK_INTERNAL, "out of memory");
    if (!pending.n) {
        jr_free(&pending);
        return 0;
    }
    if (sys_pool(pool_id, &p) != 0) {
        for (size_t i = 0; i < pending.n && rc == 0; i++)
            for (size_t k = 0; k < pending.ops[i].ns; k++)
                if (!pending.ops[i].s[k].done) {
                    rc = note(&pending.ops[i], k, "pool_missing", "the shared directory is not in the registry", e);
                    break;
                }
        jr_free(&pending);
        return rc;
    }
    ms.pool_not_live = p.state != PS_LIVE;
    if (needs_probe(&pending) && member_states(&p, &ms, e) != 0) {
        jr_free(&pending);
        pool_def_free(&p);
        return -1;
    }
    for (size_t i = 0; i < pending.n; i++) {
        size_t before = op_pending(&pending.ops[i]);
        rc = run_steps(&pending.ops[i], &ms, force, e);
        if (replayed) *replayed += (int)(before - op_pending(&pending.ops[i]));
        if (rc) break;
    }
    ms_free(&ms);
    jr_free(&pending);
    pool_def_free(&p);
    return rc;
}

static int unsettled(const pool_def *p)
{
    switch (p->state) {
    case PS_PURGING: return 1;
    case PS_DELETED:
        for (size_t i = 0; i < p->nm; i++)
            if (!p->m[i].trash_id[0]) return 1;
        return 0;
    case PS_LIVE: return pool_binned_count(p) > 0;
    default: return 0;
    }
}

void engine_reconcile_all(const char *why)
{
    pool_reg reg;
    pool_jr pending;
    int pools = 0, replayed = 0, errors = 0, any = 0;
    if (sys_ok(NULL) != 0) return;
    pthread_mutex_lock(&S.a->data_mu);
    if (sys_reg_snapshot(&reg) == 0) {
        for (size_t i = 0; i < reg.n; i++) {
            if (!unsettled(&reg.p[i])) continue;
            perr e = { 0 };
            int pend = 0, removed = 0;
            pools++;
            if (engine_converge(reg.p[i].id, NULL, &pend, &removed, &e) != 0) {
                errors++;
                pool_log("WARNING", "shared directory %s: %s", reg.p[i].id, e.msg);
            }
            perr_clear(&e);
        }
    }
    any = pools > 0;
    if (sys_jr_pending(NULL, &pending) == 0) {
        any |= pending.n > 0;
        for (size_t i = 0; i < pending.n; i++) {
            const char *pid = pending.ops[i].pool;
            int seen = 0;
            for (size_t k = 0; k < i; k++)
                if (!strcmp(pending.ops[k].pool, pid)) seen = 1;
            pool_def *rp = reg_find(&reg, pid);
            if (seen || (rp && unsettled(rp))) continue;
            perr e = { 0 };
            int n = 0;
            pools++;
            if (engine_reconcile_pool(pid, 1, &n, &e) != 0) {
                errors++;
                pool_log("WARNING", "shared directory %s: %s", pid, e.msg);
            }
            replayed += n;
            perr_clear(&e);
        }
        jr_free(&pending);
    }
    reg_free(&reg);
    /* pool_ops.go reconcile: a pass with nothing pending and nothing unsettled returns before
     * it is recorded (last_reconcile stays absent until one ran) */
    if (any) S.last_reconcile = pool_now();
    pthread_mutex_unlock(&S.a->data_mu);
    if (pools) pool_log("INFO", "reconcile (%s): %d shared directories with pending steps, %d steps replayed, %d errors", why,
                        pools, replayed, errors);
}

void engine_before_request(const char *pool_id)
{
    pool_jr pending;
    pool_def p;
    mstates ms = { 0 };
    perr e = { 0 };
    if (!sys_jr_has_pending(pool_id)) return;
    if (sys_pool(pool_id, &p) != 0) return;
    if (sys_jr_pending(pool_id, &pending) != 0) {
        pool_def_free(&p);
        return;
    }
    int runnable = 0;
    if (needs_probe(&pending) && member_states(&p, &ms, &e) != 0) goto out;
    for (size_t i = 0; i < pending.n && !runnable; i++) {
        const pool_op *o = &pending.ops[i];
        if (sys_throttled(o->id)) continue;
        for (size_t k = 0; k < o->ns; k++) {
            const pool_step *s = &o->s[k];
            if (s->done) continue;
            if (action_disk(s->action)) {
                /* carried on by its own runner, the start and the timer */
            } else if (action_dir_level(s->action)) {
                runnable = 1;
            } else {
                const mstate *st = ms_of(&ms, s->dir_id);
                if (st && st->st == MS_USABLE && action_known(s->action)) runnable = 1;
            }
            if (o->ordered) break;
        }
    }
    if (runnable) {
        pthread_mutex_lock(&S.a->data_mu);
        if (engine_reconcile_pool(pool_id, 0, NULL, &e) != 0)
            pool_log("WARNING", "replaying the journal of shared directory %s: %s", pool_id, e.msg);
        pthread_mutex_unlock(&S.a->data_mu);
    }
out:
    ms_free(&ms);
    jr_free(&pending);
    pool_def_free(&p);
    perr_clear(&e);
}

#define RESTORING_DETAIL                                                                                           \
    "a disk of this shared directory has not been restored from the bin yet; until then the shared directory is " \
    "read-only and incomplete"

static int write_gate_inner(pool_def *p, perr *e)
{
    if (sys_writable(e) != 0) return -1;
    if (sys_jr_has_pending(p->id)) {
        if (engine_reconcile_pool(p->id, 0, NULL, e) != 0) return -1;
        pool_def cur;
        if (sys_pool(p->id, &cur) == 0) {
            pool_def_free(p);
            *p = cur;
        }
    }
    if (pool_binned_count(p) > 0) return perr_set(e, PK_UNAVAILABLE, "pool member unavailable: %s", RESTORING_DETAIL);
    if (sys_jr_has_pending(p->id) && sys_jr_blocking(p->id))
        return perr_set(e, PK_UNAVAILABLE,
                        "pool member unavailable: an earlier operation on this shared directory has not finished on every disk yet; it is retried automatically");
    return 0;
}

int engine_write_gate_nosettle(pool_def *p, perr *e) { return write_gate_inner(p, e); }

int engine_write_gate(pool_def *p, perr *e)
{
    if (write_gate_inner(p, e) != 0) return -1;
    return drain_settle_interrupted(p->id, e);
}

/* ---------------- starting an operation ---------------- */

int engine_start(pool_op *o, const pool_def *p, perr *e)
{
    mstates ms;
    if (member_states(p, &ms, e) != 0) return -1;
    if (sys_jr_add(o, e) != 0) {
        ms_free(&ms);
        size_t l = strlen(e->msg);
        snprintf(e->msg + l, sizeof e->msg - l, "%s", e->in_doubt ? " (it is recorded and runs after a restart)" : " (the operation was not started)");
        return -1;
    }
    int rc = run_steps(o, &ms, 1, e);
    ms_free(&ms);
    return rc;
}

int unfinished_error(const pool_def *p, const pool_op *op, const char *path, perr *e)
{
    for (size_t i = 0; i < op->ns; i++) {
        const pool_step *s = &op->s[i];
        if (s->done) continue;
        int unav = s->error_code && !strcmp(s->error_code, SERR_UNAVAILABLE);
        const pool_member *m = pool_member_by_dir(p, s->dir_id);
        perr_set(e, unav ? PK_UNAVAILABLE : PK_MEMBER_FAILED,
                 "%s: the operation is recorded and will be completed, but a disk has not taken its part yet%s",
                 unav ? "pool member unavailable" : "pool member failed its proof", "");
        if (m) {
            e->seq = m->seq;
            size_t l = strlen(e->msg);
            snprintf(e->msg + l, sizeof e->msg - l, " (member %d)", m->seq);
        }
        pool_cpy(e->dir, sizeof e->dir, s->dir_id);
        (void)path;
        return -1;
    }
    return 0;
}

/* ---------------- folder operations (folderops.go) ---------------- */

static int folder_at(pview *v, const char *path, plocated *loc, perr *e)
{
    if (!pool_valid_path(path)) return perr_set(e, PK_INVALID, "invalid argument: invalid path");
    if (view_locate(v, path, loc, e) != 0) return -1;
    if (loc->kind == K_NONE) return perr_set(e, PK_NOT_FOUND, "not found: folder not found");
    if (loc->kind == K_FILE) {
        perr_set(e, PK_INVALID, "invalid argument: path is a file, not a folder (member %d)", loc->member->seq);
        pool_cpy(e->clash, sizeof e->clash, "file_at_path");
        return -1;
    }
    return 0;
}

static int add_path_step(pool_op *o, const char *dir, const char *action, const char *hide, const char *path, const char *np)
{
    pool_step s;
    const char *kv[] = { "path", path, "new_path", np, NULL };
    if (step_init(&s, dir, action, hide, kv) != 0) return -1;
    if (op_add_step(o, &s) != 0) {
        step_free(&s);
        return -1;
    }
    return 0;
}

int engine_delete_folder(pool_def *p, const char *path, pool_op *op, int *wrote, perr *e)
{
    pview v;
    plocated loc;
    *wrote = 0;
    memset(op, 0, sizeof *op);
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_NONE, 0, e) != 0) return -1;
    if (folder_at(&v, path, &loc, e) != 0) {
        view_close(&v);
        return -1;
    }
    const char *kv[] = { "path", path, NULL };
    if (op_new(op, "folder_delete", p->id, 0, kv) != 0) {
        view_close(&v);
        return perr_set(e, PK_INTERNAL, "out of memory");
    }
    for (size_t i = 0; i < loc.nholders; i++)
        if (add_path_step(op, loc.holders[i]->dir, ACT_FOLDER_DELETE, path, path, NULL) != 0) {
            view_close(&v);
            return perr_set(e, PK_INTERNAL, "out of memory");
        }
    view_close(&v);
    int rc = engine_start(op, p, e);
    *wrote = op_recorded(op->id);
    return rc;
}

/* Merged listing of one folder: whether it exists, and its entries with availability. */
typedef struct mentry {
    char *name;
    int folder, available;
} mentry;

static void free_mentries(mentry *m, size_t n)
{
    for (size_t i = 0; i < n; i++) free(m[i].name);
    free(m);
}

/* The folder's children across the members of v (hide filters applied). *self: K_NONE/K_FILE/K_FOLDER. */
int view_merge_children(pview *v, const char *folder, int *self, mentry **out, size_t *nout, perr *e)
{
    mentry *ents = NULL;
    size_t n = 0, cap = 0;
    *self = folder[0] ? K_NONE : K_FOLDER;
    int is_file = 0;
    for (size_t i = 0; i < v->n; i++) {
        pmem *m = &v->m[i];
        if (m->proof == PF_ERROR) {
            free_mentries(ents, n);
            perr_set(e, PK_MEMBER_FAILED, "pool member failed its proof: %s%s%s (member %d)", m->err, m->errmsg[0] ? ": " : "",
                     m->errmsg, m->seq);
            return -1;
        }
        pbrowse *b = view_browse(v, m, folder, e);
        if (!b) {
            free_mentries(ents, n);
            return -1;
        }
        if (b->status == 3) is_file = 1;
        if (b->status != 0) continue;
        *self = K_FOLDER;
        for (size_t k = 0; k < b->n; k++) {
            size_t j;
            for (j = 0; j < n; j++)
                if (!strcmp(ents[j].name, b->c[k].name)) break;
            if (j < n) {
                if (ents[j].folder && b->c[k].folder) ents[j].available |= m->proof == PF_PROVEN;
                continue;
            }
            if (n == cap) {
                cap = cap ? cap * 2 : 16;
                mentry *ne = realloc(ents, cap * sizeof *ne);
                if (!ne) {
                    free_mentries(ents, n);
                    return perr_set(e, PK_INTERNAL, "out of memory");
                }
                ents = ne;
            }
            ents[n].name = strdup(b->c[k].name);
            ents[n].folder = b->c[k].folder;
            ents[n].available = m->proof == PF_PROVEN;
            n++;
        }
    }
    if (*self == K_NONE && is_file) *self = K_FILE;
    *out = ents;
    *nout = n;
    return 0;
}

int engine_rmdir(pool_def *p, const char *path, pool_op *op, int *wrote, perr *e)
{
    pview v;
    plocated loc;
    mentry *ents = NULL;
    size_t n = 0;
    int self;
    *wrote = 0;
    memset(op, 0, sizeof *op);
    if (!pool_valid_path(path)) return perr_set(e, PK_INVALID, "invalid argument: invalid path");
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_NONE, 0, e) != 0) return -1;
    /* What the path is: the lowest-seq member that holds something there decides (Locate). */
    if (view_locate(&v, path, &loc, e) != 0) {
        view_close(&v);
        return -1;
    }
    if (loc.kind == K_FILE) {
        view_close(&v);
        return perr_set(e, PK_NOT_DIRECTORY, "path is a file, not a folder: rmdir path is a file");
    }
    if (view_merge_children(&v, path, &self, &ents, &n, e) != 0) {
        view_close(&v);
        return -1;
    }
    int rc = -1;
    if (loc.kind == K_NONE || self == K_NONE) {
        perr_set(e, PK_NOT_FOUND, "not found: folder not found");
        goto out;
    }
    if (self == K_FILE) {
        perr_set(e, PK_NOT_DIRECTORY, "path is a file, not a folder: rmdir path is a file");
        goto out;
    }
    if (n > 0) {
        for (size_t i = 0; i < n; i++)
            if (ents[i].available) {
                perr_set(e, PK_NOT_EMPTY, "folder is not empty");
                goto out;
            }
        perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the folder holds files on a member that is not available now");
        goto out;
    }
    const char *kv[] = { "path", path, NULL };
    if (op_new(op, "folder_rmdir", p->id, 0, kv) != 0) {
        perr_set(e, PK_INTERNAL, "out of memory");
        goto out;
    }
    for (size_t i = 0; i < loc.nholders; i++)
        if (add_path_step(op, loc.holders[i]->dir, ACT_RMDIR, path, path, NULL) != 0) {
            perr_set(e, PK_INTERNAL, "out of memory");
            goto out;
        }
    if (!op->ns) {
        perr_set(e, PK_NOT_FOUND, "not found: folder not found");
        goto out;
    }
    free_mentries(ents, n);
    ents = NULL;
    view_close(&v);
    rc = engine_start(op, p, e);
    *wrote = op_recorded(op->id);
    return rc;
out:
    free_mentries(ents, n);
    view_close(&v);
    return rc;
}

int engine_move_folder(pool_def *p, const char *from, const char *to, int dest_mode, int require_parent, pool_op *op,
                       int *wrote, int *dest_existed, perr *e)
{
    pview v;
    plocated src, dst;
    memset(op, 0, sizeof *op);
    *wrote = 0;
    *dest_existed = 0;
    if (!pool_valid_path(to)) return perr_set(e, PK_INVALID, "invalid argument: invalid path");
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, e) != 0) return -1;
    int rc = -1;
    pool_step *clear = NULL;
    size_t nclear = 0;
    const char *involved[128];
    size_t ninv = 0;
    if (folder_at(&v, from, &src, e) != 0) goto out;
    if (!strcmp(from, to)) {
        perr_set(e, PK_INVALID, "invalid argument: path and new_path are the same");
        goto out;
    }
    if (pool_path_within(to, from) || pool_path_within(from, to)) {
        perr_set(e, PK_INVALID, "invalid argument: a folder cannot be moved into itself or onto its own parent chain");
        goto out;
    }
    for (size_t i = 0; i < src.nholders; i++) {
        pfacts f;
        if (view_facts(&v, src.holders[i], from, 0, NULL, &f, e) != 0) goto out;
        if (!mem_usable(src.holders[i], &f)) {
            perr_set(e, PK_UNAVAILABLE,
                     "pool member unavailable: part of the folder is on a member that is not available; a folder is renamed only when every disk holding part of it is there (member %d)",
                     src.holders[i]->seq);
            goto out;
        }
        if (ninv < 128) involved[ninv++] = src.holders[i]->dir;
    }
    /* the destination, on every member including unavailable ones */
    for (size_t i = 0; i < v.n; i++)
        if (v.m[i].proof == PF_ERROR) {
            perr_set(e, PK_MEMBER_FAILED, "pool member failed its proof: %s (member %d)", v.m[i].err, v.m[i].seq);
            goto out;
        }
    for (size_t i = 0; i < v.n; i++) {
        pfacts f;
        if (view_facts(&v, &v.m[i], to, 0, NULL, &f, e) != 0) goto out;
        if (f.file_at_ancestor) {
            perr_set(e, PK_CONFLICT, "path conflict: a parent of the destination is a file (member %d)", v.m[i].seq);
            pool_cpy(e->clash, sizeof e->clash, "file_at_ancestor");
            goto out;
        }
    }
    clear = calloc(v.n ? v.n : 1, sizeof *clear);
    if (!clear) {
        perr_set(e, PK_INTERNAL, "out of memory");
        goto out;
    }
    for (size_t i = 0; i < v.n; i++) {
        pfacts f;
        pmem *m = &v.m[i];
        if (view_facts(&v, m, to, 0, NULL, &f, e) != 0) goto out;
        if (f.kind != K_FILE && f.kind != K_FOLDER) continue;
        *dest_existed = 1;
        const char *cl = f.kind == K_FILE ? "file_at_path" : "folder_at_path";
        if (dest_mode == DEST_FREE) {
            perr_set(e, PK_CONFLICT, "path conflict: the destination already exists (never overwritten) (member %d)", m->seq);
            pool_cpy(e->clash, sizeof e->clash, cl);
            goto out;
        }
        if (f.kind == K_FILE && dest_mode != DEST_REPLACE) {
            perr_set(e, PK_NOT_DIRECTORY, "path is a file, not a folder: a folder cannot replace a file (member %d)", m->seq);
            pool_cpy(e->clash, sizeof e->clash, cl);
            goto out;
        }
        if (!mem_usable(m, &f)) {
            perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the destination exists on a member that is not available for writing (member %d)",
                     m->seq);
            pool_cpy(e->clash, sizeof e->clash, cl);
            goto out;
        }
        if (ninv < 128) involved[ninv++] = m->dir;
        const char *kv[] = { "path", to, NULL };
        /* DEST_REPLACE (WebDAV MOVE, Overwrite: T): whatever is there goes into the bin first */
        const char *act = dest_mode != DEST_REPLACE ? ACT_RMDIR : f.kind == K_FILE ? ACT_FILE_DELETE : ACT_FOLDER_DELETE;
        if (step_init(&clear[nclear], m->dir, act, NULL, kv) != 0) {
            perr_set(e, PK_INTERNAL, "out of memory");
            goto out;
        }
        nclear++;
    }
    if (*dest_existed && dest_mode == DEST_REPLACE_EMPTY) {
        int self;
        mentry *ents = NULL;
        size_t n = 0;
        if (view_merge_children(&v, to, &self, &ents, &n, e) != 0) goto out;
        free_mentries(ents, n);
        if (n > 0) {
            perr_set(e, PK_NOT_EMPTY, "folder is not empty: move destination folder is not empty");
            pool_cpy(e->clash, sizeof e->clash, "folder_at_path");
            goto out;
        }
    }
    char parent[POOL_MAX_PATH + 1];
    pool_split(to, parent, sizeof parent);
    if (require_parent && parent[0]) {
        if (view_locate(&v, parent, &dst, e) != 0) goto out;
        if (dst.kind != K_FOLDER) {
            perr_set(e, PK_NOT_FOUND, "not found: parent folder does not exist");
            pool_cpy(e->clash, sizeof e->clash, "parent_missing");
            goto out;
        }
    }
    for (size_t i = 0; i < ninv; i++)
        if (sys_jr_member_owes(p->id, involved[i])) {
            const pool_member *m = pool_member_by_dir(p, involved[i]);
            perr_set(e, PK_UNAVAILABLE,
                     "pool member unavailable: an earlier operation is still pending on a disk that holds part of the folder (member %d)",
                     m ? m->seq : 0);
            goto out;
        }
    const char *kv[] = { "path", from, "new_path", to, NULL };
    if (op_new(op, "folder_rename", p->id, 1, kv) != 0) {
        perr_set(e, PK_INTERNAL, "out of memory");
        goto out;
    }
    for (size_t i = 0; i < nclear; i++)
        if (op_add_step(op, &clear[i]) != 0) {
            perr_set(e, PK_INTERNAL, "out of memory");
            goto out;
        }
    nclear = 0;
    for (size_t i = 0; i < src.nholders; i++)
        if (add_path_step(op, src.holders[i]->dir, ACT_FOLDER_RENAME, NULL, from, to) != 0) {
            perr_set(e, PK_INTERNAL, "out of memory");
            goto out;
        }
    view_close(&v);
    free(clear);
    rc = engine_start(op, p, e);
    *wrote = op_recorded(op->id);
    if (rc == 0) rc = unfinished_error(p, op, from, e);
    return rc;
out:
    for (size_t i = 0; i < nclear; i++) step_free(&clear[i]);
    free(clear);
    view_close(&v);
    return rc;
}

int engine_move_file_over(pool_def *p, const char *from, const char *to, pool_op *op, int *wrote, perr *e)
{
    int existed;
    return engine_move_file_over_ex(p, from, to, 0, op, wrote, &existed, e);
}

int engine_move_file_over_ex(pool_def *p, const char *from, const char *to, int replace_folder, pool_op *op, int *wrote,
                             int *dest_existed, perr *e)
{
    pview v;
    plocated src;
    memset(op, 0, sizeof *op);
    *wrote = 0;
    *dest_existed = 0;
    if (!pool_valid_path(from) || !pool_valid_path(to)) return perr_set(e, PK_INVALID, "invalid argument: invalid path");
    if (view_open(&v, p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, e) != 0) return -1;
    int rc = -1;
    pfacts sf;
    if (view_locate(&v, from, &src, e) != 0) goto out;
    if (src.kind == K_NONE) {
        perr_set(e, PK_NOT_FOUND, "not found: file not found");
        goto out;
    }
    if (src.kind == K_FOLDER) {
        perr_set(e, PK_IS_FOLDER, "path is a folder: the path is a folder");
        goto out;
    }
    if (view_facts(&v, src.member, from, 0, NULL, &sf, e) != 0) goto out;
    if (!mem_usable(src.member, &sf)) {
        perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the file lives on a member that is not available for writing (member %d)",
                 src.member->seq);
        goto out;
    }
    if (!strcmp(from, to) || pool_path_within(to, from) || pool_path_within(from, to)) {
        perr_set(e, PK_INVALID, "invalid argument: the destination lies on the source's own path");
        goto out;
    }
    const char *kv[] = { "path", from, "new_path", to, NULL };
    if (op_new(op, "move_overwrite", p->id, 1, kv) != 0) {
        perr_set(e, PK_INTERNAL, "out of memory");
        goto out;
    }
    for (size_t i = 0; i < v.n; i++) {
        pfacts f;
        if (view_facts(&v, &v.m[i], to, 0, NULL, &f, e) != 0) goto out;
        if (f.file_at_ancestor) {
            perr_set(e, PK_CONFLICT, "path conflict: a parent of the destination is a file (member %d)", v.m[i].seq);
            pool_cpy(e->clash, sizeof e->clash, "file_at_ancestor");
            goto out;
        }
    }
    for (size_t i = 0; i < v.n; i++) {
        pfacts f;
        pmem *m = &v.m[i];
        if (view_facts(&v, m, to, 0, NULL, &f, e) != 0) goto out;
        if (f.kind == K_FILE || f.kind == K_FOLDER) *dest_existed = 1;
        if (f.kind == K_FOLDER) {
            if (!replace_folder) {
                perr_set(e, PK_IS_FOLDER, "path is a folder: a file cannot replace a folder (member %d)", m->seq);
                pool_cpy(e->clash, sizeof e->clash, "folder_at_path");
                goto out;
            }
            if (!mem_usable(m, &f)) {
                perr_set(e, PK_UNAVAILABLE,
                         "pool member unavailable: the destination exists on a member that is not available for writing (member %d)", m->seq);
                pool_cpy(e->clash, sizeof e->clash, "folder_at_path");
                goto out;
            }
            if (sys_jr_member_owes(p->id, m->dir)) {
                perr_set(e, PK_UNAVAILABLE, "pool member unavailable: an earlier operation is still pending on a disk this move needs (member %d)", m->seq);
                goto out;
            }
            if (add_path_step(op, m->dir, ACT_FOLDER_DELETE, NULL, to, NULL) != 0) {
                perr_set(e, PK_INTERNAL, "out of memory");
                goto out;
            }
            continue;
        }
        if (f.kind != K_FILE || m == src.member) continue;
        if (!mem_usable(m, &f)) {
            perr_set(e, PK_UNAVAILABLE, "pool member unavailable: the destination exists on a member that is not available for writing (member %d)",
                     m->seq);
            pool_cpy(e->clash, sizeof e->clash, "file_at_path");
            goto out;
        }
        if (sys_jr_member_owes(p->id, m->dir)) {
            perr_set(e, PK_UNAVAILABLE, "pool member unavailable: an earlier operation is still pending on a disk this move needs (member %d)", m->seq);
            goto out;
        }
        if (add_path_step(op, m->dir, ACT_FILE_DELETE, NULL, to, NULL) != 0) {
            perr_set(e, PK_INTERNAL, "out of memory");
            goto out;
        }
    }
    if (sys_jr_member_owes(p->id, src.member->dir)) {
        perr_set(e, PK_UNAVAILABLE, "pool member unavailable: an earlier operation is still pending on a disk this move needs (member %d)",
                 src.member->seq);
        goto out;
    }
    if (add_path_step(op, src.member->dir, ACT_FILE_MOVE, NULL, from, to) != 0) {
        perr_set(e, PK_INTERNAL, "out of memory");
        goto out;
    }
    view_close(&v);
    rc = engine_start(op, p, e);
    *wrote = op_recorded(op->id);
    if (rc == 0) rc = unfinished_error(p, op, from, e);
    return rc;
out:
    view_close(&v);
    return rc;
}

/* ---------------- convergence (lifecycle.go) ---------------- */

static int contrary(pool_state_t st, const char *a)
{
    switch (st) {
    case PS_LIVE: return !strcmp(a, ACT_DIR_DELETE) || !strcmp(a, ACT_TRASH_PURGE);
    case PS_DELETED: return !strcmp(a, ACT_TRASH_RESTORE) || !strcmp(a, ACT_TRASH_PURGE);
    case PS_PURGING: return !strcmp(a, ACT_TRASH_RESTORE);
    default: return 0;
    }
}

static int match_contrary(const pool_step *s, void *arg) { return contrary(*(pool_state_t *)arg, s->action); }

static int remove_pool_fn(pool_reg *r, void *arg, perr *e)
{
    (void)e;
    reg_remove(r, arg);
    return 0;
}

typedef struct {
    const char *pool;
    size_t n;
    const char *const *dirs;
    const char *const *trash;
} sync_arg;

static int sync_fn(pool_reg *r, void *arg, perr *e)
{
    sync_arg *a = arg;
    pool_def *q = reg_find(r, a->pool);
    (void)e;
    for (size_t i = 0; q && i < q->nm; i++)
        for (size_t k = 0; k < a->n; k++)
            if (!strcmp(q->m[i].dir_id, a->dirs[k])) pool_cpy(q->m[i].trash_id, sizeof q->m[i].trash_id, a->trash[k]);
    return 0;
}

/* The registry learns where the catalog has each member; a purged pool leaves the registry. */
static int sync_members(const pool_def *p, const pcatalog *cat, int *removed, perr *e)
{
    *removed = 0;
    if (p->state == PS_PURGING) {
        int left = 0;
        for (size_t i = 0; i < p->nm; i++) {
            int w = catalog_where(cat, p->m[i].dir_id, NULL);
            if (w == WHERE_LIVE || w == WHERE_BIN) left++;
        }
        if (!left) {
            pool_jr pending;
            if (sys_jr_pending(p->id, &pending) != 0) return perr_set(e, PK_INTERNAL, "out of memory");
            for (size_t i = 0; i < pending.n; i++)
                if (sys_jr_cancel(pending.ops[i].id, RES_MEMBER_GONE, NULL, NULL, NULL, e) != 0) {
                    jr_free(&pending);
                    return -1;
                }
            jr_free(&pending);
            if (sys_reg_update(remove_pool_fn, (void *)p->id, e) != 0) return -1;
            bin_remove_pool(p->id);
            pool_log("INFO", "shared directory \"%s\" (%s) is permanently deleted; its registry entry is removed", p->name, p->id);
            *removed = 1;
            return 0;
        }
    }
    const char *dirs[256], *trash[256];
    size_t n = 0;
    for (size_t i = 0; i < p->nm && n < 256; i++) {
        const char *t;
        int w = catalog_where(cat, p->m[i].dir_id, &t);
        if (w == WHERE_BIN && pool_valid_id(t) && strcmp(p->m[i].trash_id, t) != 0) {
            dirs[n] = p->m[i].dir_id;
            trash[n++] = t;
        } else if (w == WHERE_LIVE && p->m[i].trash_id[0]) {
            dirs[n] = p->m[i].dir_id;
            trash[n++] = "";
        }
    }
    if (!n) return 0;
    sync_arg a = { p->id, n, dirs, trash };
    return sys_reg_update(sync_fn, &a, e);
}

/* The directory-level steps the pool's state asks for and the journal does not hold yet. */
static int owed_steps(const pool_def *p, const pcatalog *cat, pool_op *op, int *have_op, perr *e)
{
    pool_jr pending;
    *have_op = 0;
    if (sys_jr_pending(p->id, &pending) != 0) return perr_set(e, PK_INTERNAL, "out of memory");
    const char *kind = p->state == PS_DELETED ? "pool_delete" : p->state == PS_LIVE ? "pool_restore" : "pool_purge";
    const char *kv[] = { "name", p->name, NULL };
    if (op_new(op, kind, p->id, 0, kv) != 0) {
        jr_free(&pending);
        return perr_set(e, PK_INTERNAL, "out of memory");
    }
    size_t idx[256];
    size_t order_n = 0;
    for (size_t i = 0; i < p->nm && i < 256; i++) idx[order_n++] = i;
    for (size_t i = 1; i < order_n; i++)
        for (size_t k = i; k > 0 && p->m[idx[k - 1]].seq > p->m[idx[k]].seq; k--) {
            size_t t = idx[k];
            idx[k] = idx[k - 1];
            idx[k - 1] = t;
        }
    for (size_t j = 0; j < order_n; j++) {
        const pool_member *m = &p->m[idx[j]];
        const char *t;
        int w = catalog_where(cat, m->dir_id, &t);
        const char *action = NULL;
        if (p->state == PS_DELETED && w == WHERE_LIVE) action = ACT_DIR_DELETE;
        else if (p->state == PS_LIVE && w == WHERE_BIN && pool_valid_id(t)) action = ACT_TRASH_RESTORE;
        else if (p->state == PS_PURGING && w == WHERE_LIVE) action = ACT_DIR_DELETE;
        else if (p->state == PS_PURGING && w == WHERE_BIN && pool_valid_id(t)) action = ACT_TRASH_PURGE;
        if (!action) continue;
        int have = 0;
        for (size_t i = 0; i < pending.n && !have; i++)
            for (size_t k = 0; k < pending.ops[i].ns; k++)
                if (!pending.ops[i].s[k].done && !strcmp(pending.ops[i].s[k].dir_id, m->dir_id) &&
                    !strcmp(pending.ops[i].s[k].action, action))
                    have = 1;
        if (have) continue;
        pool_step s;
        const char *skv[] = { "trash_id", strcmp(action, ACT_DIR_DELETE) ? t : NULL, NULL };
        if (step_init(&s, m->dir_id, action, !strcmp(action, ACT_DIR_DELETE) ? "" : NULL, skv) != 0 || op_add_step(op, &s) != 0) {
            jr_free(&pending);
            op_free(op);
            return perr_set(e, PK_INTERNAL, "out of memory");
        }
    }
    jr_free(&pending);
    if (!op->ns) {
        op_free(op);
        return 0;
    }
    *have_op = 1;
    return 0;
}

static int jr_append(pool_jr *j, const pool_op *o)
{
    pool_op *n = realloc(j->ops, (j->n + 1) * sizeof *n);
    if (!n) return -1;
    j->ops = n;
    if (op_clone(o, &j->ops[j->n]) != 0) return -1;
    j->n++;
    return 0;
}

int engine_converge(const char *pool_id, pool_jr *created, int *pending, int *removed, perr *e)
{
    char ids[8][POOL_ID_LEN + 1];
    size_t nids = 0;
    int rc = 0;
    pcatalog cat = { 0 };
    *removed = 0;
    *pending = 0;
    for (int round = 0; round < 4; round++) {
        pool_def p;
        if (sys_pool(pool_id, &p) != 0) break;
        if (p.state == PS_NEEDS_REVIEW) {
            pool_def_free(&p);
            rc = engine_reconcile_pool(pool_id, 1, NULL, e);
            goto finish;
        }
        if (!cat.doc && catalog_load(&cat, e) != 0) {
            pool_def_free(&p);
            size_t l = strlen(e->msg);
            snprintf(e->msg + l, sizeof e->msg - l, " (the catalog could not be read)");
            rc = -1;
            goto finish;
        }
        if (!cat.usable) {
            pool_def_free(&p);
            break;
        }
        /* 1. steps the state no longer asks for are closed without running */
        pool_jr pend;
        if (sys_jr_pending(pool_id, &pend) != 0) {
            pool_def_free(&p);
            rc = perr_set(e, PK_INTERNAL, "out of memory");
            goto finish;
        }
        for (size_t i = 0; i < pend.n && rc == 0; i++)
            rc = sys_jr_cancel(pend.ops[i].id, RES_CANCELLED, match_contrary, &p.state, NULL, e);
        jr_free(&pend);
        if (rc) {
            pool_def_free(&p);
            goto finish;
        }
        /* 2. the registry learns what the catalog says */
        int rem = 0;
        if (sync_members(&p, &cat, &rem, e) != 0) {
            pool_def_free(&p);
            rc = -1;
            goto finish;
        }
        pool_def_free(&p);
        if (rem) {
            *removed = 1;
            break;
        }
        if (sys_pool(pool_id, &p) != 0) break;
        /* 3. steps that are owed */
        pool_op op;
        int have = 0;
        if (owed_steps(&p, &cat, &op, &have, e) != 0) {
            pool_def_free(&p);
            rc = -1;
            goto finish;
        }
        pool_def_free(&p);
        if (have) {
            if (sys_jr_add(&op, e) != 0) {
                op_free(&op);
                size_t l = strlen(e->msg);
                snprintf(e->msg + l, sizeof e->msg - l, "%s", e->in_doubt ? " (it is recorded and runs after a restart)" : " (the operation was not recorded)");
                rc = -1;
                goto finish;
            }
            if (nids < 8) pool_cpy(ids[nids++], sizeof ids[0], op.id);
            op_free(&op);
        }
        /* 4. run what can run now */
        int n = 0;
        if (engine_reconcile_pool(pool_id, 1, &n, e) != 0) {
            rc = -1;
            goto finish;
        }
        if (!have && n == 0) break;
        catalog_free(&cat);
    }
finish:
    catalog_free(&cat);
    if (created) {
        memset(created, 0, sizeof *created);
        for (size_t i = 0; i < nids; i++) {
            pool_op o;
            if (sys_jr_get(ids[i], &o) == 0) {
                jr_append(created, &o);
                op_free(&o);
            }
        }
    }
    pool_jr pend;
    if (sys_jr_pending(pool_id, &pend) == 0) {
        for (size_t i = 0; i < pend.n; i++)
            for (size_t k = 0; k < pend.ops[i].ns; k++) {
                const pool_step *s = &pend.ops[i].s[k];
                if (!s->done && action_dir_level(s->action) && strcmp(s->action, ACT_DIR_RENAME) && !action_disk(s->action))
                    (*pending)++;
            }
        jr_free(&pend);
    }
    return rc;
}

/* ---------------- whole-pool operations ---------------- */

typedef struct {
    const char *id, *name;
    char *const *plain;
    size_t nplain;
    pool_state_t want; /* state required */
    int restore;
} name_arg;

static int name_free_in(const pool_reg *r, const char *name, char *const *plain, size_t nplain, const char *except, perr *e)
{
    pool_def *o = reg_live_by_name(r, name);
    if (o && strcmp(o->id, except) != 0)
        return perr_set(e, PK_EXISTS, "name \"%s\" is already used by shared directory %s", name, o->id);
    for (size_t i = 0; i < nplain; i++)
        if (!strcmp(plain[i], name) && !pool_reserved_name(plain[i]))
            return perr_set(e, PK_EXISTS, "name \"%s\" is already used by a directory", name);
    return 0;
}

static int rename_fn(pool_reg *r, void *arg, perr *e)
{
    name_arg *a = arg;
    pool_def *q = reg_find(r, a->id);
    if (!q || q->state != PS_LIVE) return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    if (name_free_in(r, a->name, a->plain, a->nplain, a->id, e) != 0) return -1;
    char *nn = strdup(a->name);
    if (!nn) return perr_set(e, PK_INTERNAL, "out of memory");
    free(q->name);
    q->name = nn;
    return 0;
}

static int match_rename(const pool_step *s, void *arg)
{
    (void)arg;
    return !strcmp(s->action, ACT_DIR_RENAME);
}

/* Writes and runs a pool_rename entry: one dir_rename per member. */
static int refresh_names(const pool_def *p, const char *old_name, pool_jr *ops, int *pending, perr *e)
{
    pool_jr pend;
    if (sys_jr_pending(p->id, &pend) == 0) {
        for (size_t i = 0; i < pend.n; i++)
            if (!strcmp(pend.ops[i].kind, "pool_rename") && sys_jr_cancel(pend.ops[i].id, RES_CANCELLED, match_rename, NULL, NULL, e) != 0) {
                jr_free(&pend);
                return -1;
            }
        jr_free(&pend);
    }
    pool_op op;
    const char *kv[] = { "name", p->name, "old_name", old_name, NULL };
    if (op_new(&op, "pool_rename", p->id, 0, kv) != 0) return perr_set(e, PK_INTERNAL, "out of memory");
    size_t idx[256], n = 0;
    for (size_t i = 0; i < p->nm && i < 256; i++) idx[n++] = i;
    for (size_t i = 1; i < n; i++)
        for (size_t k = i; k > 0 && p->m[idx[k - 1]].seq > p->m[idx[k]].seq; k--) {
            size_t t = idx[k];
            idx[k] = idx[k - 1];
            idx[k - 1] = t;
        }
    for (size_t j = 0; j < n; j++) {
        pool_step s;
        const char *skv[] = { "name", p->name, NULL };
        if (step_init(&s, p->m[idx[j]].dir_id, ACT_DIR_RENAME, NULL, skv) != 0 || op_add_step(&op, &s) != 0) {
            op_free(&op);
            return perr_set(e, PK_INTERNAL, "out of memory");
        }
    }
    if (!op.ns) {
        op_free(&op);
        return 0;
    }
    if (sys_jr_add(&op, e) != 0) {
        op_free(&op);
        return -1;
    }
    int rc = run_steps(&op, NULL, 1, e);
    if (ops) jr_append(ops, &op);
    if (pending) *pending += (int)op_pending(&op);
    op_free(&op);
    return rc;
}

int engine_rename_pool(const char *pool_id, const char *name, char *old_name, size_t cap, pool_jr *ops, int *pending,
                       perr *deferred, perr *e)
{
    pool_def p;
    const char *np;
    memset(ops, 0, sizeof *ops);
    memset(&p, 0, sizeof p);
    *pending = 0;
    if (sys_pool(pool_id, &p) != 0 || p.state != PS_LIVE) {
        pool_def_free(&p);
        return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    }
    pool_cpy(old_name, cap, p.name);
    if ((np = pool_name_problem(name))) {
        pool_def_free(&p);
        return perr_set(e, PK_INVALID, "invalid name: %s", np);
    }
    if (!strcmp(name, p.name)) {
        pool_def_free(&p);
        return 0;
    }
    if (engine_write_gate(&p, e) != 0) {
        pool_def_free(&p);
        return -1;
    }
    pcatalog cat;
    char **plain = NULL;
    size_t nplain = 0;
    if (catalog_load(&cat, e) != 0) {
        pool_def_free(&p);
        return -1;
    }
    if (catalog_plain_names(&cat, &plain, &nplain) != 0) {
        catalog_free(&cat);
        pool_def_free(&p);
        return perr_set(e, PK_INTERNAL, "out of memory");
    }
    catalog_free(&cat);
    name_arg a = { .id = pool_id, .name = name, .plain = plain, .nplain = nplain };
    int rc = sys_reg_update(rename_fn, &a, e);
    free_names(plain, nplain);
    pool_def_free(&p);
    if (rc) return -1;
    pool_log("INFO", "shared directory %s renamed from \"%s\" to \"%s\"", pool_id, old_name, name);
    if (sys_pool(pool_id, &p) == 0) {
        if (refresh_names(&p, old_name, ops, pending, deferred) != 0 && deferred->kind == PK_NONE)
            perr_set(deferred, PK_INTERNAL, "the member names could not be refreshed");
        pool_def_free(&p);
    }
    return 0;
}

static int delete_fn(pool_reg *r, void *arg, perr *e)
{
    pool_def *q = reg_find(r, arg);
    if (!q) return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    if (q->state == PS_PURGING) return perr_set(e, PK_POOL_STATE, "the shared directory is not in the right state: it is being deleted permanently");
    q->state = PS_DELETED;
    q->has_deleted_at = 1;
    q->deleted_at = pool_now();
    return 0;
}

int engine_delete_pool(const char *pool_id, pool_jr *ops, int *pending, perr *deferred, perr *e)
{
    pool_def p;
    int removed = 0;
    memset(ops, 0, sizeof *ops);
    *pending = 0;
    if (sys_pool(pool_id, &p) != 0) return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    if (p.state == PS_PURGING) {
        pool_def_free(&p);
        return perr_set(e, PK_POOL_STATE, "the shared directory is not in the right state: it is being deleted permanently");
    }
    if (p.state != PS_DELETED) {
        if (sys_reg_update(delete_fn, (void *)pool_id, e) != 0) {
            pool_def_free(&p);
            return -1;
        }
        pool_log("INFO", "shared directory \"%s\" (%s) is deleted; its %zu members go into the bin", p.name, pool_id, p.nm);
    }
    pool_def_free(&p);
    if (engine_converge(pool_id, ops, pending, &removed, deferred) != 0 && deferred->kind == PK_NONE)
        perr_set(deferred, PK_INTERNAL, "the members could not be worked on now");
    return 0;
}

static int restore_fn(pool_reg *r, void *arg, perr *e)
{
    name_arg *a = arg;
    pool_def *q = reg_find(r, a->id);
    if (!q) return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    if (q->state != PS_DELETED && q->state != PS_NEEDS_REVIEW)
        return perr_set(e, PK_POOL_STATE, "the shared directory is not in the right state: only a deleted shared directory can be restored");
    if (name_free_in(r, a->name, a->plain, a->nplain, a->id, e) != 0) return -1;
    char *nn = strdup(a->name);
    if (!nn) return perr_set(e, PK_INTERNAL, "out of memory");
    free(q->name);
    q->name = nn;
    q->state = PS_LIVE;
    q->has_deleted_at = 0;
    q->deleted_at = 0;
    return 0;
}

int engine_restore_pool(const char *pool_id, const char *new_name, char *old_name, size_t cap, pool_jr *ops, int *pending,
                        perr *deferred, perr *e)
{
    pool_def p;
    const char *np;
    int removed = 0;
    memset(ops, 0, sizeof *ops);
    *pending = 0;
    if (sys_pool(pool_id, &p) != 0) return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    pool_cpy(old_name, cap, p.name);
    if (p.state != PS_DELETED && p.state != PS_NEEDS_REVIEW) {
        perr_set(e, PK_POOL_STATE, "the shared directory is not in the right state: only a deleted shared directory can be restored (this one is %s)",
                 pool_state_name(p.state));
        pool_def_free(&p);
        return -1;
    }
    const char *name = new_name && *new_name ? new_name : p.name;
    char namebuf[POOL_MAX_NAME + 1];
    pool_cpy(namebuf, sizeof namebuf, name);
    pool_def_free(&p);
    if ((np = pool_name_problem(namebuf))) return perr_set(e, PK_INVALID, "invalid name: %s", np);
    pcatalog cat;
    char **plain = NULL;
    size_t nplain = 0;
    if (catalog_load(&cat, e) != 0) return -1;
    if (catalog_plain_names(&cat, &plain, &nplain) != 0) {
        catalog_free(&cat);
        return perr_set(e, PK_INTERNAL, "out of memory");
    }
    catalog_free(&cat);
    name_arg a = { .id = pool_id, .name = namebuf, .plain = plain, .nplain = nplain };
    int rc = sys_reg_update(restore_fn, &a, e);
    free_names(plain, nplain);
    if (rc) return -1;
    pool_log("INFO", "shared directory \"%s\" (%s) is restored", namebuf, pool_id);
    if (engine_converge(pool_id, ops, pending, &removed, deferred) != 0 && deferred->kind == PK_NONE)
        perr_set(deferred, PK_INTERNAL, "the members could not be worked on now");
    if (strcmp(namebuf, old_name) != 0 && sys_pool(pool_id, &p) == 0) {
        perr d2 = { 0 };
        if (refresh_names(&p, old_name, ops, NULL, &d2) != 0 && deferred->kind == PK_NONE) *deferred = d2;
        else perr_clear(&d2);
        pool_def_free(&p);
    }
    return 0;
}

static int purge_fn(pool_reg *r, void *arg, perr *e)
{
    pool_def *q = reg_find(r, arg);
    if (!q) return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    if (q->state != PS_DELETED && q->state != PS_PURGING)
        return perr_set(e, PK_POOL_STATE, "the shared directory is not in the right state: only a deleted shared directory can be deleted permanently");
    q->state = PS_PURGING;
    return 0;
}

int engine_purge_pool(const char *pool_id, pool_jr *ops, int *pending, int *removed, perr *deferred, perr *e)
{
    pool_def p;
    memset(ops, 0, sizeof *ops);
    *pending = 0;
    *removed = 0;
    if (sys_pool(pool_id, &p) != 0) return perr_set(e, PK_NOT_FOUND, "not found: directory not found");
    if (p.state != PS_DELETED && p.state != PS_PURGING) {
        perr_set(e, PK_POOL_STATE,
                 "the shared directory is not in the right state: only a deleted shared directory can be deleted permanently (this one is %s)",
                 pool_state_name(p.state));
        pool_def_free(&p);
        return -1;
    }
    if (p.state != PS_PURGING) {
        if (sys_reg_update(purge_fn, (void *)pool_id, e) != 0) {
            pool_def_free(&p);
            return -1;
        }
        pool_log("INFO", "shared directory \"%s\" (%s) is being deleted permanently", p.name, pool_id);
    }
    pool_def_free(&p);
    if (engine_converge(pool_id, ops, pending, removed, deferred) != 0 && deferred->kind == PK_NONE)
        perr_set(deferred, PK_INTERNAL, "the members could not be worked on now");
    return 0;
}
