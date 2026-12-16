/* dav_engine.h - the native DAV / direct API's only door to the storage engine: okd_execute()
 * from libokdisk.a (linux/include/okdisk.h), in process, against a->state. No subprocess, no
 * shell, nothing from HTTP reaches an argv except validated dir ids and relative paths.
 *
 * Every de_* call must be made with a->data_mu held (dav.c takes it once per request around the
 * engine part; files.c takes the same lock around each of its mutating engine commands, so
 * check-then-act sequences such as "absent, then create" or a conditional DELETE are atomic
 * within this process; other processes are fenced by the engine's own state lock). */
#ifndef NATIVE_DAV_ENGINE_H
#define NATIVE_DAV_ENGINE_H

#include "app.h"
#include "dav_json.h"
#include <stdint.h>

typedef struct {
    char code[48];   /* engine error code ("not_found", "exists", ...) or a local one ("io_error") */
    char msg[200];
} de_err;

/* Live (not binned) directory visible as a DAV collection: its name is one valid segment. */
typedef struct {
    char id[33];
    char name[256];
} de_dir;

typedef struct {
    char *name;      /* last segment */
    int folder;
    uint64_t size;
    char sha[65];    /* files only */
} de_entry;

typedef struct {
    int exists;
    int folder;
    int parent_ok;   /* the parent folder exists (always 1 for a top-level item) */
    uint64_t size;
    char sha[65];
} de_item;

/* Live directories in catalog order. 0, or -1 with e set. Free with free(). */
int de_dirs(app *a, de_dir **out, size_t *n, de_err *e);
/* Resolve a top-level name to its id. 0; -1 with e->code "not_found" when there is no such live
 * directory (or the name is ambiguous), other codes on engine failure. */
int de_find_dir(app *a, const char *name, char id[33], de_err *e);
/* Children of folder rel ("" = root) of dir. Free with de_entries_free. */
int de_list(app *a, const char *dir, const char *rel, de_entry **out, size_t *n, de_err *e);
void de_entries_free(de_entry *v, size_t n);
/* What rel ("" = root) is. A missing item is not an error (exists = 0). */
int de_stat(app *a, const char *dir, const char *rel, de_item *it, de_err *e);
/* Verified whole-file read into an unlinked private staging file. On success *fd is a readable fd
 * positioned anywhere (callers use pread / ok_res_file) and size/sha are the engine's facts, checked
 * against the staged length. Files over max are refused with "too_large". */
int de_get(app *a, const char *dir, const char *rel, uint64_t max, int *fd, uint64_t *size, char sha[65], de_err *e);
/* Stage n bytes of src_fd (pread from 0) and publish them at rel with cmd "put" (create or replace)
 * or "put-if-absent" (create only; an existing file is "precondition_failed"). */
int de_put_fd(app *a, const char *dir, const char *rel, int src_fd, uint64_t n, const char *cmd, de_err *e);
/* Any other engine command with literal arguments ("folder-create", "delete", "move", ...). */
int de_cmd(app *a, de_err *e, int argc, const char *const *argv);

/* Engine/local error code -> HTTP status for WebDAV replies. */
int de_http_status(const char *code);
/* Engine/local error code -> direct API code (invalid, readonly, missing, exists, corrupt, io, offline). */
const char *de_direct_code(const char *code);

#endif
