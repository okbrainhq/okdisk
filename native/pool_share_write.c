/* pool_share_write.c - the write decisions of a shared directory for the network share and the
 * direct API (pool_api.h "share writes"): Go's linux/dav/pool_write.go poolBegin / poolPlanner
 * over linux/pool/write.go (Planner.Upload, UploadInGroup, NewFolder, File, Folder, Locate, Move,
 * Parent, UploadParent) and the journalled folder and file operations of pool.Engine
 * (DeleteFolder, RemoveEmptyFolder, MoveFolder, MoveFileOver).
 *
 * Resolve, then delegate (write.go): these functions only decide which member directory takes a
 * single-path change, from one fresh probe of every member (view_open), and the caller then runs
 * the plain-directory engine call with that member's id. What spans members (a folder delete or
 * rename, a file moved over a file on another member or over a folder) goes through the journal
 * here (pool_engine.c), entry first.
 *
 * Every function is called with a->data_mu HELD, from the share's checks to its commit (Go:
 * writeMu, then the pool's own mutex), so a decision stays true until the commit it justifies. */
#include "pool_int.h"

#include "pool_api.h"

#include <stdlib.h>
#include <string.h>

struct pool_sw {
    pool_def p;
};

/* The error of the pool layer as the share needs it: Go's error kind, the clash and the status
 * (pool.ErrorStatus; a core code through HTTPStatusForCode). */
static int sw_fail(pool_sw_err *er, perr *e)
{
    memset(er, 0, sizeof *er);
    switch (e->kind) {
    case PK_EXISTS: er->kind = PSW_EXISTS; break;
    case PK_IS_FOLDER: er->kind = PSW_IS_FOLDER; break;
    case PK_CONFLICT: er->kind = PSW_CONFLICT; break;
    case PK_NOT_FOUND: er->kind = PSW_NOT_FOUND; break;
    case PK_CORE: er->kind = !strcmp(e->code, "not_found") ? PSW_NOT_FOUND : PSW_OTHER; break;
    default: er->kind = PSW_OTHER; break;
    }
    pool_cpy(er->clash, sizeof er->clash, e->clash);
    er->status = e->status ? e->status : 500;
    perr_clear(e);
    return er->status;
}

static int sw_status(pool_sw_err *er, int kind, int status, const char *clash)
{
    memset(er, 0, sizeof *er);
    er->kind = kind;
    er->status = status;
    if (clash) pool_cpy(er->clash, sizeof er->clash, clash);
    return status;
}

int pool_sw_begin(const char *pool_id, const char *top, pool_sw **out, pool_sw_err *er)
{
    *out = NULL;
    memset(er, 0, sizeof *er);
    if (!S.inited) return sw_status(er, PSW_OTHER, 404, NULL);
    pool_sw *w = calloc(1, sizeof *w);
    if (!w) return sw_status(er, PSW_OTHER, 500, NULL);
    perr e = { 0 };
    /* poolCurrent: still live, and still served under the name the request used (a pool's name
     * can be reused at once: a write must not land in the pool that used to have it) */
    if (sys_pool(pool_id, &w->p) != 0 || w->p.state != PS_LIVE) {
        pool_def_free(&w->p);
        free(w);
        return sw_status(er, PSW_NOT_FOUND, 404, NULL);
    }
    if (top && *top) {
        char id[33];
        int f = pool_share_find(top, id);
        if (f < 0) {
            pool_def_free(&w->p);
            free(w);
            return sw_status(er, PSW_OTHER, 500, NULL);
        }
        if (!f || strcmp(id, pool_id)) {
            pool_def_free(&w->p);
            free(w);
            return sw_status(er, PSW_NOT_FOUND, 404, NULL);
        }
    }
    /* poolBegin: WriteGate (replay what can run, refuse while an operation is half-applied) */
    if (engine_write_gate(&w->p, &e) != 0) {
        pool_def_free(&w->p);
        free(w);
        return sw_fail(er, &e);
    }
    *out = w;
    return 0;
}

void pool_sw_end(pool_sw *w)
{
    if (!w) return;
    pool_def_free(&w->p);
    free(w);
}

const char *pool_sw_id(const pool_sw *w) { return w->p.id; }

static int sw_view(pool_sw *w, pview *v, perr *e)
{
    return view_open(v, &w->p, NULL, 0, VIEW_LIST, STORES_INSIGHTS, 0, e);
}

static int invalid(pool_sw_err *er) { return sw_status(er, PSW_OTHER, 400, NULL); }

int pool_sw_place(pool_sw *w, const char *rel, long long size, const char *group, pool_sw_place_t *out, pool_sw_err *er)
{
    memset(out, 0, sizeof *out);
    if (!pool_valid_path(rel) || (group && *group && !pool_valid_path(group))) return invalid(er);
    perr e = { 0 };
    pview v;
    pplace pl;
    if (sw_view(w, &v, &e) != 0) return sw_fail(er, &e);
    if (view_place(&v, rel, size, group && *group ? group : NULL, &pl, &e) != 0) {
        view_close(&v);
        return sw_fail(er, &e);
    }
    pool_cpy(out->member, sizeof out->member, pl.member->dir);
    out->existing = pl.existing;
    out->parent_on_member = pl.parent_on_member;
    view_close(&v);
    return 0;
}

/* ParentOf over a fresh probe: *in_pool (some member holds the parent folder), *on_member. */
static int parent_state(pool_sw *w, const char *rel, const char *member, int *in_pool, int *on_member, pool_sw_err *er)
{
    char parent[POOL_MAX_PATH + 1];
    pool_split(rel, parent, sizeof parent);
    *in_pool = *on_member = 1;
    if (!parent[0]) return 0;
    *in_pool = *on_member = 0;
    perr e = { 0 };
    pview v;
    if (sw_view(w, &v, &e) != 0) return sw_fail(er, &e);
    for (size_t i = 0; i < v.n; i++) {
        pfacts f;
        if (v.m[i].proof == PF_ERROR) {
            perr_set(&e, PK_MEMBER_FAILED, "pool member failed its proof (member %d)", v.m[i].seq);
            view_close(&v);
            return sw_fail(er, &e);
        }
        if (view_facts(&v, &v.m[i], parent, 0, NULL, &f, &e) != 0) {
            view_close(&v);
            return sw_fail(er, &e);
        }
        if (f.kind != K_FOLDER) continue;
        *in_pool = 1;
        if (member && !strcmp(v.m[i].dir, member)) *on_member = 1;
    }
    view_close(&v);
    return 0;
}

int pool_sw_parent(pool_sw *w, const char *rel, const char *member, int known_on_member, pool_sw_err *er)
{
    if (!pool_valid_path(rel)) return invalid(er);
    if (known_on_member) return 0; /* UploadParent: the placement probe saw it there */
    int in_pool, on_member;
    int st = parent_state(w, rel, member, &in_pool, &on_member, er);
    if (st) return st;
    if (!in_pool) return sw_status(er, PSW_NOT_FOUND, 409, "parent_missing");
    if (!member || on_member) return 0;
    /* poolCreateParent: an explicit folder on the member (folders merge across members) */
    char parent[POOL_MAX_PATH + 1];
    pool_split(rel, parent, sizeof parent);
    pcli_res r;
    const char *args[] = { "folder-create", member, parent, NULL };
    if (core_run(&r, args) != 0 && strcmp(r.code, "exists") != 0) {
        perr e = { 0 };
        perr_cli(&e, &r, "folder-create");
        pcli_free(&r);
        return sw_fail(er, &e);
    }
    pcli_free(&r);
    return 0;
}

int pool_sw_new_folder(pool_sw *w, const char *rel, char member[33], pool_sw_err *er)
{
    if (!pool_valid_path(rel)) return invalid(er);
    perr e = { 0 };
    pview v;
    pplace pl;
    if (sw_view(w, &v, &e) != 0) return sw_fail(er, &e);
    if (view_place_folder(&v, rel, &pl, &e) != 0) {
        view_close(&v);
        return sw_fail(er, &e);
    }
    pool_cpy(member, 33, pl.member->dir);
    view_close(&v);
    return 0;
}

int pool_sw_locate(pool_sw *w, const char *rel, pool_sw_loc *out, pool_sw_err *er)
{
    memset(out, 0, sizeof *out);
    if (*rel && !pool_valid_path(rel)) return invalid(er);
    perr e = { 0 };
    pview v;
    plocated loc;
    if (sw_view(w, &v, &e) != 0) return sw_fail(er, &e);
    if (view_locate(&v, rel, &loc, &e) != 0) {
        view_close(&v);
        return sw_fail(er, &e);
    }
    out->kind = loc.kind == K_FILE ? PSW_KIND_FILE : loc.kind == K_FOLDER ? PSW_KIND_FOLDER : PSW_KIND_NONE;
    if (loc.kind != K_NONE) {
        out->available = loc.available;
        pool_cpy(out->member, sizeof out->member, loc.member->dir);
    }
    if (loc.kind == K_FILE && loc.file) {
        out->size = loc.file->size;
        pool_cpy(out->sha, sizeof out->sha, loc.file->sha);
    }
    view_close(&v);
    return 0;
}

int pool_sw_file(pool_sw *w, const char *rel, char member[33], pool_sw_err *er)
{
    if (!pool_valid_path(rel)) return invalid(er);
    perr e = { 0 };
    pview v;
    plocated loc;
    pfacts f;
    if (sw_view(w, &v, &e) != 0) return sw_fail(er, &e);
    int st = 0;
    if (view_locate(&v, rel, &loc, &e) != 0) {
        st = sw_fail(er, &e);
    } else if (loc.kind == K_NONE) {
        st = sw_status(er, PSW_NOT_FOUND, 404, NULL);
    } else if (loc.kind == K_FOLDER) {
        st = sw_status(er, PSW_IS_FOLDER, 409, "folder_at_path");
    } else if (view_facts(&v, loc.member, rel, 0, NULL, &f, &e) != 0) {
        st = sw_fail(er, &e);
    } else if (!mem_usable(loc.member, &f)) {
        st = sw_status(er, PSW_OTHER, 503, NULL);
    } else {
        pool_cpy(member, 33, loc.member->dir);
    }
    view_close(&v);
    return st;
}

int pool_sw_folder(pool_sw *w, const char *rel, char member[33], pool_sw_err *er)
{
    if (!pool_valid_path(rel)) return invalid(er);
    perr e = { 0 };
    pview v;
    plocated loc;
    pfacts f;
    if (sw_view(w, &v, &e) != 0) return sw_fail(er, &e);
    int st = 0;
    if (view_locate(&v, rel, &loc, &e) != 0) {
        view_close(&v);
        return sw_fail(er, &e);
    }
    if (loc.kind != K_FOLDER) {
        view_close(&v);
        return sw_status(er, PSW_NOT_FOUND, 404, NULL);
    }
    /* ResolveFolder: the lowest-seq member holding it explicitly (the row a listing shows) */
    pmem *target = loc.member;
    for (size_t i = 0; i < loc.nholders; i++) {
        if (view_facts(&v, loc.holders[i], rel, 0, NULL, &f, &e) != 0) {
            view_close(&v);
            return sw_fail(er, &e);
        }
        if (f.kind == K_FOLDER && f.explicit_) {
            target = loc.holders[i];
            break;
        }
    }
    if (view_facts(&v, target, rel, 0, NULL, &f, &e) != 0) st = sw_fail(er, &e);
    else if (!mem_usable(target, &f)) st = sw_status(er, PSW_OTHER, 503, NULL);
    else pool_cpy(member, 33, target->dir);
    view_close(&v);
    return st;
}

int pool_sw_plan_move(pool_sw *w, const char *from, const char *to, int overwrite, pool_sw_move *plan, pool_sw_err *er)
{
    memset(plan, 0, sizeof *plan);
    if (!pool_valid_path(from) || !pool_valid_path(to)) return invalid(er);
    perr e = { 0 };
    pview v;
    plocated src;
    pfacts sf;
    int st = 0;
    if (sw_view(w, &v, &e) != 0) return sw_fail(er, &e);
    if (view_locate(&v, from, &src, &e) != 0) {
        st = sw_fail(er, &e);
        goto out;
    }
    if (src.kind == K_NONE) {
        st = sw_status(er, PSW_NOT_FOUND, 404, NULL);
        goto out;
    }
    pool_cpy(plan->member, sizeof plan->member, src.member->dir);
    if (src.kind == K_FOLDER) {
        plan->folder = 1;
        goto out;
    }
    if (view_facts(&v, src.member, from, 0, NULL, &sf, &e) != 0) {
        st = sw_fail(er, &e);
        goto out;
    }
    if (!mem_usable(src.member, &sf)) {
        st = sw_status(er, PSW_OTHER, 503, NULL);
        goto out;
    }
    /* the destination on every member, available or not (participants: a failed proof is an error) */
    for (size_t i = 0; i < v.n; i++)
        if (v.m[i].proof == PF_ERROR) {
            perr_set(&e, PK_MEMBER_FAILED, "pool member failed its proof (member %d)", v.m[i].seq);
            st = sw_fail(er, &e);
            goto out;
        }
    for (size_t i = 0; i < v.n; i++) {
        pfacts f;
        if (view_facts(&v, &v.m[i], to, 0, NULL, &f, &e) != 0) {
            st = sw_fail(er, &e);
            goto out;
        }
        if (f.file_at_ancestor) {
            st = sw_status(er, PSW_CONFLICT, 409, "file_at_ancestor");
            goto out;
        }
    }
    for (size_t i = 0; i < v.n; i++) {
        pfacts f;
        if (view_facts(&v, &v.m[i], to, 0, NULL, &f, &e) != 0) {
            st = sw_fail(er, &e);
            goto out;
        }
        if (f.kind != K_FOLDER) continue;
        st = overwrite ? sw_status(er, PSW_IS_FOLDER, 409, "folder_at_path") : sw_status(er, PSW_EXISTS, 409, "folder_at_path");
        goto out;
    }
    for (size_t i = 0; i < v.n; i++) {
        pfacts f;
        pmem *m = &v.m[i];
        if (view_facts(&v, m, to, 0, NULL, &f, &e) != 0) {
            st = sw_fail(er, &e);
            goto out;
        }
        if (f.kind != K_FILE) continue;
        if (!overwrite) {
            st = sw_status(er, PSW_EXISTS, 409, "file_at_path");
            goto out;
        }
        if (m == src.member) {
            plan->dest_exists = 1;
            continue;
        }
        if (!mem_usable(m, &f)) {
            st = sw_status(er, PSW_OTHER, 503, "file_at_path");
            goto out;
        }
        plan->replace = 1;
    }
out:
    view_close(&v);
    return st;
}

/* The answer of a journalled operation: 0, or its error (an entry that was recorded but not
 * completed on every member is 503 or 500, as Go's unfinished(), and runs on later). */
static int journal_done(int rc, pool_op *op, perr *e, pool_sw_err *er)
{
    op_free(op);
    if (rc == 0) {
        memset(er, 0, sizeof *er);
        return 0;
    }
    return sw_fail(er, e);
}

int pool_sw_delete_folder(pool_sw *w, const char *rel, pool_sw_err *er)
{
    pool_op op;
    int wrote;
    perr e = { 0 };
    if (!pool_valid_path(rel)) return invalid(er);
    return journal_done(engine_delete_folder(&w->p, rel, &op, &wrote, &e), &op, &e, er);
}

int pool_sw_rmdir(pool_sw *w, const char *rel, pool_sw_err *er)
{
    pool_op op;
    int wrote;
    perr e = { 0 };
    if (!pool_valid_path(rel)) return invalid(er);
    return journal_done(engine_rmdir(&w->p, rel, &op, &wrote, &e), &op, &e, er);
}

int pool_sw_move_folder(pool_sw *w, const char *from, const char *to, int replace, int *dest_existed, pool_sw_err *er)
{
    pool_op op;
    int wrote;
    perr e = { 0 };
    *dest_existed = 0;
    if (!pool_valid_path(from) || !pool_valid_path(to)) return invalid(er);
    int rc = engine_move_folder(&w->p, from, to, replace ? DEST_REPLACE : DEST_FREE, 1, &op, &wrote, dest_existed, &e);
    return journal_done(rc, &op, &e, er);
}

int pool_sw_move_file_over(pool_sw *w, const char *from, const char *to, int replace_folder, int *dest_existed,
                           pool_sw_err *er)
{
    pool_op op;
    int wrote;
    perr e = { 0 };
    *dest_existed = 0;
    if (!pool_valid_path(from) || !pool_valid_path(to)) return invalid(er);
    int rc = engine_move_file_over_ex(&w->p, from, to, replace_folder, &op, &wrote, dest_existed, &e);
    return journal_done(rc, &op, &e, er);
}
