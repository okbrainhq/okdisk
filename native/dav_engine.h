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
    int pool;        /* set by dav.c for a shared directory listed at the root (id = pool id) */
} de_dir;

typedef struct {
    char *name;      /* last segment */
    int folder;
    uint64_t size;
    char sha[65];    /* files only */
    int has_mtime;   /* attrs.mtime of the catalog row (files, explicit folders) */
    int64_t mtime;   /* seconds, -1 when absent */
    long long gen;   /* row generation (0 when the engine reports none) */
} de_entry;

typedef struct {
    int exists;
    int folder;
    int parent_ok;   /* the parent folder exists (always 1 for a top-level item) */
    uint64_t size;
    char sha[65];
    int has_mtime;
    int64_t mtime;   /* -1 when absent (always for a directory root) */
    long long gen;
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
/* Verified whole-file read into an unlinked private staging file while holding expected_size bytes
 * of the shared transfer reservation. On success *fd is a readable fd positioned anywhere (callers
 * use pread / ok_res_file), *reserved_out holds the acquired byte count (release with de_get_close),
 * and size/sha are the engine's facts, checked against the staged length. Files over max are refused
 * with "too_large". */
int de_get(app *a, const char *dir, const char *rel, uint64_t expected_size, uint64_t max, int *fd, uint64_t *size,
           char sha[65], long long *reserved_out, de_err *e);
void de_get_close(app *a, int fd, long long reserved);
/* Stage n bytes of src_fd (pread from 0) and publish them at rel with cmd "put" (create or replace)
 * or "put-if-absent" (create only; an existing file is "precondition_failed"). */
int de_put_fd(app *a, const char *dir, const char *rel, int src_fd, uint64_t n, const char *cmd, de_err *e);
/* The same with a modification time: create (create_only) through "create-with-attrs" with
 * "-1:-1:NS", replace through "put" then "setattrs ... GEN" (linux/dav Core.Put). mtime_ns < 0:
 * none. On success *out (optional) holds the engine's sha256/size/generation of the new row. */
typedef struct {
    char sha[65];
    uint64_t size;
    long long gen;
} de_put_result;
int de_put_mtime(app *a, const char *dir, const char *rel, int src_fd, uint64_t n, int create_only, int64_t mtime_ns,
                 de_put_result *out, de_err *e);
/* folder-create DIR PATH [-1:-1:NS] */
int de_folder_create(app *a, const char *dir, const char *rel, int64_t mtime_ns, de_err *e);
/* setattrs DIR PATH file|folder -1:-1:NS GUARD ("" when guard <= 0) */
int de_setattrs(app *a, const char *dir, const char *rel, int folder, int64_t mtime_ns, long long guard, de_err *e);
/* delete / folder-delete; trash_id (optional, 65 bytes) gets the bin item id. */
int de_delete(app *a, const char *dir, const char *rel, int folder, char *trash_id, de_err *e);
/* trash-restore ID [TARGET] */
int de_trash_restore(app *a, const char *id, const char *target, de_err *e);

/* Any other engine command with literal arguments ("folder-create", "delete", "move", ...). */
int de_cmd(app *a, de_err *e, int argc, const char *const *argv);

/* Engine/local error code -> HTTP status, as linux/dav/core_bridge.c: de_http_status is
 * err_to_http_write (mutations), de_http_read is err_to_http_read (lookups, listings, reads). */
int de_http_status(const char *code);
int de_http_read(const char *code);
/* Engine/local error code -> direct API code (invalid, readonly, missing, exists, corrupt, io, offline). */
const char *de_direct_code(const char *code);
/* The same for a failed lookup, listing or read (err_to_http_read). */
const char *de_direct_read_code(const char *code);

#endif
