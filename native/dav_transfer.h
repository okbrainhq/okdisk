/* dav_transfer.h - MOVE and COPY of a file or folder from one top-level directory to another
 * (Go: linux/pool/promote.go Transfer between two plain directories, as linux/dav/pool_promote.go
 * runs it for WebDAV): copy through the verified read and the core's put, read the copy back,
 * then delete the source (move only); same bytes at the destination count as transferred; a
 * folder merges into a folder; nothing at the destination is removed. Plain directories only:
 * shared directories are not served by the native share yet. Callers hold a->data_mu. */
#ifndef NATIVE_DAV_TRANSFER_H
#define NATIVE_DAV_TRANSFER_H

#include "app.h"
#include "dav_util.h"

#define DT_MAX_NODES 65536
#define DT_MAX_DEPTH 256
#define DT_HREF_LIMIT 500

typedef struct {
    app *a;
    const char *src_dir, *dst_dir;  /* directory ids */
    const char *src_top, *dst_top;  /* their names (for hrefs and dead properties) */
    const char *from, *to;          /* relative paths */
    int move, overwrite, shallow;   /* shallow: COPY Depth: 0 of a collection */
} dt_request;

typedef struct {
    char *path; /* source path relative to the directory */
    int status;
} dt_failure;

typedef struct {
    int folder;          /* the source is a folder and its transfer started */
    int dest_existed;
    int source_removed;
    int source_left;     /* a complete folder move could not remove the emptied source */
    int source_left_status;
    dt_failure *failed;
    int nfailed;
    char **remaining;    /* not tried: the run stopped */
    int nremaining;
    int nlisted;         /* nfailed + nremaining */
} dt_result;

/* 0 (complete), or the HTTP status of the first failure (transferStatus). */
int dt_run(const dt_request *rq, dt_result *res);
/* 207 body of an incomplete folder transfer; returns 1 when a 503 is among the entries. */
int dt_multistatus(dbuf *b, const dt_request *rq, const dt_result *res, int overwrite_false);
void dt_result_free(dt_result *res);

#endif
