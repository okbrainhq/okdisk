/* cli.c - command dispatcher (okd_execute) shared by okdiskctl and library callers. */
#include "okd.h"
#include <errno.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

enum { L_NONE, L_SHARED, L_EXCL };

typedef struct {
    const char *name;
    int min, max;     /* positional args after the command */
    int lock;         /* state lock mode */
    int create;       /* may initialise a new state directory/catalog */
    int readonly;     /* DB_READ_* or zero for a write command */
    const char *usage;
} cmd_spec;

static const cmd_spec CMDS[] = {
    {"status", 0, 0, L_SHARED, 0, 1, "status"},
    {"insights", 0, 0, L_SHARED, 0, 1, "insights"},
    {"register", 1, 1, L_EXCL, 1, 0, "register STOREPATH"},
    {"unregister", 1, 1, L_EXCL, 0, 0, "unregister STORE_ID"},
    {"mkdir", 2, 2 + OKD_MAX_R, L_EXCL, 0, 0, "mkdir NAME R [STORE_ID...]"},
    {"put", 3, 4, L_EXCL, 0, 0, "put DIR PATH INPUTFILE [IDEMPOTENCY_KEY]"},
    {"put-if-absent", 3, 4, L_EXCL, 0, 0, "put-if-absent DIR PATH INPUTFILE [VERIFIER]"},
    {"create-with-attrs", 4, 4, L_EXCL, 0, 0, "create-with-attrs DIR PATH INPUTFILE ATTRS"},
    {"setattrs", 5, 8, L_EXCL, 0, 0, "setattrs DIR PATH KIND ATTRS GUARD [SIZE MAX_BYTES SCRATCH_DIR]"},
    {"write-at", 6, 6, L_EXCL, 0, 0, "write-at DIR PATH OFFSET MAX_BYTES SCRATCH_DIR INPUTFILE"},
    {"write-at-if-generation", 7, 7, L_EXCL, 0, 0,
     "write-at-if-generation DIR PATH OFFSET MAX_BYTES SCRATCH_DIR INPUTFILE GENERATION"},
    {"resize", 5, 5, L_EXCL, 0, 0, "resize DIR PATH SIZE MAX_BYTES SCRATCH_DIR"},
    {"rmdir", 2, 2, L_EXCL, 0, 0, "rmdir DIR PATH"},
    {"move", 3, 3, L_EXCL, 0, 0, "move DIR PATH NEWPATH"},
    {"get", 3, 3, L_SHARED, 0, 1, "get DIR PATH OUTPUTFILE"},
    {"get-range", 7, 7, L_SHARED, 0, 1, "get-range DIR PATH OUTPUTFILE FIRST LAST IF_SHA MAX_BYTES"},
    {"delete", 2, 2, L_EXCL, 0, 0, "delete DIR PATH"},
    {"list", 1, 1, L_SHARED, 0, 1, "list DIR"},
    {"preflight", 1, 1, L_SHARED, 0, 1, "preflight DIR"},
    {"capacity", 5, 5, L_SHARED, 0, DB_READ_STRICT, "capacity DIR STAGING_DIR RESERVE BUDGET WRITE_SCRATCH"},
    {"check", 0, 0, L_SHARED, 0, 1, "check"},
    {"repair", 1, 1, L_EXCL, 0, 0, "repair DIR"},
    {"rebalance", 3, 3, L_EXCL, 0, 0, "rebalance DIR OLD_STORE_ID NEW_STORE_ID"},
    {"cleanup-plan", 0, 0, L_EXCL, 0, 0, "cleanup-plan"},
    {"cleanup-apply", 1, 1, L_EXCL, 0, 0, "cleanup-apply PLAN_ID"},
    {"rebuild", 2, 1000, L_NONE, 0, 1, "rebuild CANDIDATE_DB STOREPATH..."},
    {"promote", 1, 1, L_EXCL, 0, 0, "promote CANDIDATE_DB"},
    {"browse", 1, 2, L_SHARED, 0, 1, "browse DIR [PATH]"},
    {"folder-create", 2, 3, L_EXCL, 0, 0, "folder-create DIR PATH [ATTRS]"},
    {"folder-rename", 3, 3, L_EXCL, 0, 0, "folder-rename DIR PATH NEWPATH"},
    {"folder-delete", 2, 2, L_EXCL, 0, 0, "folder-delete DIR PATH"},
    {"dir-rename", 2, 2, L_EXCL, 0, 0, "dir-rename DIR NAME"},
    {"dir-delete", 1, 1, L_EXCL, 0, 0, "dir-delete DIR"},
    {"dir-forget", 1, 1, L_EXCL, 0, 0, "dir-forget DIR"},
    {"trash-list", 0, 0, L_SHARED, 0, 1, "trash-list"},
    {"trash-browse", 1, 2, L_SHARED, 0, 1, "trash-browse ID [PATH]"},
    {"trash-restore", 1, 2, L_EXCL, 0, 0, "trash-restore ID [TARGET]"},
    {"trash-purge", 1, 1, L_EXCL, 0, 0, "trash-purge ID"},
    {"trash-empty", 0, 0, L_EXCL, 0, 0, "trash-empty"},
};

static char *render(okd_ctx *c, int ok) {
    okd_buf b;
    buf_init(&b);
    buf_puts(&b, ok ? "{\"ok\":true" : "{\"ok\":false");
    if (!ok) {
        buf_puts(&b, ",\"error\":");
        json_escape(&b, c->err.code[0] ? c->err.code : "internal");
        buf_puts(&b, ",\"message\":");
        json_escape(&b, c->err.msg);
    }
    if (c->out.b.len) {
        /* close any containers an op left open on an error path */
        while (c->out.depth > 0) {
            buf_puts(&c->out.b, "]");
            c->out.depth--;
        }
        buf_puts(&b, ",");
        buf_put(&b, c->out.b.p, c->out.b.len);
    }
    buf_puts(&b, ",\"warnings\":[");
    if (c->warnings.len) buf_put(&b, c->warnings.p, c->warnings.len);
    buf_puts(&b, "]}");
    return buf_take(&b);
}

/* jw containers left open on error paths may be objects or arrays; rebuild output safely */
static void reset_out_if_unbalanced(okd_ctx *c) {
    if (c->out.depth == 0) return;
    jw_free(&c->out);
    jw_init(&c->out);
}

static int promote_state(okd_ctx *c, const char *state_dir) {
    struct stat st;
    if (lstat(state_dir, &st) != 0) {
        if (mkdir(state_dir, 0700) != 0) return okd_fail(&c->err, "io_error", "create state directory: %s", strerror(errno));
    } else if (!S_ISDIR(st.st_mode)) return okd_fail(&c->err, "unsafe_path", "state path is not a directory");
    c->state_dir = okd_realpath(state_dir);
    if (!c->state_dir) return okd_fail(&c->err, "io_error", "resolve state dir");
    size_t n = strlen(c->state_dir) + 32;
    c->db_path = malloc(n);
    c->lock_path = malloc(n);
    snprintf(c->db_path, n, "%s/okdisk.db", c->state_dir);
    snprintf(c->lock_path, n, "%s/okdisk.lock", c->state_dir);
    return ctx_lock_state(c, 1);
}

char *okd_execute(const char *state_dir, int argc, char **argv, int *exit_code) {
    okd_ctx c;
    memset(&c, 0, sizeof c);
    c.lock_fd = -1;
    jw_init(&c.out);
    buf_init(&c.warnings);
    int rc = -1;
    const cmd_spec *cmd = NULL;
    if (argc < 1) {
        okd_fail(&c.err, "usage", "missing command");
        goto done;
    }
    for (size_t i = 0; i < sizeof CMDS / sizeof CMDS[0]; i++)
        if (!strcmp(CMDS[i].name, argv[0])) cmd = &CMDS[i];
    if (!cmd) {
        okd_fail(&c.err, "unknown_command", "unknown command '%s'", argv[0]);
        goto done;
    }
    int nargs = argc - 1;
    char **a = argv + 1;
    if (nargs < cmd->min || nargs > cmd->max) {
        okd_fail(&c.err, "usage", "usage: okdiskctl --state STATE %s", cmd->usage);
        goto done;
    }
    if (geteuid() == 0 && !getenv("OKDISK_ALLOW_ROOT")) {
        okd_fail(&c.err, "refused", "refusing to run as root (root-owned store files break later writes)");
        goto done;
    }
    if (!strcmp(cmd->name, "rebuild")) {
        /* DB-less: never opens or locks the live catalog; stores are opened read-only */
        if (state_dir && *state_dir) c.state_dir = okd_realpath(state_dir);
        rc = op_rebuild(&c, a[0], nargs - 1, a + 1);
        goto done;
    }
    if (!strcmp(cmd->name, "promote")) {
        if (!state_dir || !*state_dir) { okd_fail(&c.err, "usage", "--state is required"); goto done; }
        if (promote_state(&c, state_dir) == 0) rc = op_promote(&c, a[0]);
        goto done;
    }
    if (ctx_open(&c, state_dir, cmd->create, cmd->lock == L_EXCL, cmd->readonly) != 0) {
        if ((!strcmp(cmd->name, "status") || !strcmp(cmd->name, "insights")) && !strcmp(c.err.code, "not_initialized")) {
            c.err.code[0] = 0;
            jw_bool(&c.out, "initialized", 0);
            jw_raw(&c.out, "stores", "[]");
            jw_raw(&c.out, "dirs", "[]");
            if (!strcmp(cmd->name, "insights")) jw_raw(&c.out, "largest_files", "[]");
            rc = 0;
        }
        goto done;
    }
    const char *n = cmd->name;
    if (!strcmp(n, "status")) rc = op_status(&c);
    else if (!strcmp(n, "insights")) rc = op_insights(&c);
    else if (!strcmp(n, "register")) rc = op_register(&c, a[0]);
    else if (!strcmp(n, "unregister")) rc = op_unregister(&c, a[0]);
    else if (!strcmp(n, "mkdir")) rc = op_mkdir(&c, a[0], a[1], nargs - 2, a + 2);
    else if (!strcmp(n, "put")) rc = op_put(&c, a[0], a[1], a[2], nargs > 3 ? a[3] : NULL, 0, NULL);
    else if (!strcmp(n, "put-if-absent")) rc = op_put(&c, a[0], a[1], a[2], nargs > 3 ? a[3] : NULL, 1, NULL);
    else if (!strcmp(n, "create-with-attrs")) rc = op_put(&c, a[0], a[1], a[2], NULL, 1, a[3]);
    else if (!strcmp(n, "setattrs")) {
        if (nargs != 5 && nargs != 8) rc = okd_fail(&c.err, "usage", "SETATTR resize needs size, cap and scratch directory");
        else rc = op_setattrs(&c, a[0], a[1], a[2], a[3], a[4],
                              nargs == 8 ? a[5] : NULL, nargs == 8 ? a[6] : NULL, nargs == 8 ? a[7] : NULL);
    }
    else if (!strcmp(n, "write-at") || !strcmp(n, "resize") || !strcmp(n, "write-at-if-generation"))
        rc = op_patch(&c, a[0], a[1], a[2], a[3], a[4], nargs >= 6 ? a[5] : NULL, nargs == 7 ? a[6] : NULL, NULL, -1);
    else if (!strcmp(n, "rmdir")) rc = op_rmdir(&c, a[0], a[1]);
    else if (!strcmp(n, "move")) rc = op_move(&c, a[0], a[1], a[2]);
    else if (!strcmp(n, "get")) rc = op_get(&c, a[0], a[1], a[2]);
    else if (!strcmp(n, "get-range")) rc = op_get_range(&c, a[0], a[1], a[2], a[3], a[4], a[5], a[6]);
    else if (!strcmp(n, "delete")) rc = op_delete(&c, a[0], a[1]);
    else if (!strcmp(n, "list")) rc = op_list(&c, a[0]);
    else if (!strcmp(n, "preflight")) rc = op_preflight(&c, a[0]);
    else if (!strcmp(n, "capacity")) rc = op_capacity(&c, a[0], a[1], a[2], a[3], a[4]);
    else if (!strcmp(n, "check")) rc = op_check(&c);
    else if (!strcmp(n, "repair")) rc = op_repair(&c, a[0]);
    else if (!strcmp(n, "rebalance")) rc = op_rebalance(&c, a[0], a[1], a[2]);
    else if (!strcmp(n, "cleanup-plan")) rc = op_cleanup_plan(&c);
    else if (!strcmp(n, "cleanup-apply")) rc = op_cleanup_apply(&c, a[0]);
    else if (!strcmp(n, "browse")) rc = op_browse(&c, a[0], nargs > 1 ? a[1] : NULL);
    else if (!strcmp(n, "folder-create")) rc = op_folder_create(&c, a[0], a[1], nargs > 2 ? a[2] : NULL);
    else if (!strcmp(n, "folder-rename")) rc = op_folder_rename(&c, a[0], a[1], a[2]);
    else if (!strcmp(n, "folder-delete")) rc = op_folder_delete(&c, a[0], a[1]);
    else if (!strcmp(n, "dir-rename")) rc = op_dir_rename(&c, a[0], a[1]);
    else if (!strcmp(n, "dir-delete")) rc = op_dir_delete(&c, a[0]);
    else if (!strcmp(n, "dir-forget")) rc = op_dir_forget(&c, a[0]);
    else if (!strcmp(n, "trash-list")) rc = op_trash_list(&c);
    else if (!strcmp(n, "trash-browse")) rc = op_trash_browse(&c, a[0], nargs > 1 ? a[1] : NULL);
    else if (!strcmp(n, "trash-restore")) rc = op_trash_restore(&c, a[0], nargs > 1 ? a[1] : NULL);
    else if (!strcmp(n, "trash-purge")) rc = op_trash_purge(&c, a[0]);
    else if (!strcmp(n, "trash-empty")) rc = op_trash_empty(&c);
done:
    if (rc != 0 && !c.err.code[0]) okd_fail(&c.err, "internal", "operation failed");
    reset_out_if_unbalanced(&c);
    char *json = render(&c, rc == 0);
    if (exit_code) *exit_code = rc == 0 ? OKD_EXIT_OK : okd_exit_for(c.err.code);
    ctx_close(&c);
    jw_free(&c.out);
    buf_free(&c.warnings);
    return json;
}
