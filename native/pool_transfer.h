/* pool_transfer.h - verified move and copy between top-level directories when at least one of them
 * is a shared directory (pool): pool -> plain, plain -> pool and pool -> pool. A port of
 * pool.Transfer (linux/pool/promote.go) as handleTransfer (linux/server/pool_promote.go) runs it;
 * see pool_transfer.c and native/POOL.md "Transfers".
 *
 * files.c owns the route (POST /v1/dirs/<dir>/transfer and its admin mirror): it validates the
 * body exactly as Go's readTransferRequest, resolves both ends (a member directory or a shared
 * directory that is not served is 404) and, when an end is a live shared directory, calls
 * pool_transfer_run instead of its own plain-to-plain run. pool.c leaves the route to files.c.
 *
 * Locks: ptx_order_mu orders every transfer (files.c's plain-to-plain runs take it too, Go's
 * LockPools on plain directories); a run with a shared directory then holds a->data_mu, the one
 * write mutex of every pool and every core write of this process, for the whole run (Go: the
 * mutex of each pool involved). Order: ptx_order_mu, a->data_mu, a->mu. Call without any held. */
#ifndef OKDISK_POOL_TRANSFER_H
#define OKDISK_POOL_TRANSFER_H

#include <pthread.h>

#include "app.h"

extern pthread_mutex_t ptx_order_mu;

typedef struct ptx_out {
    int status;     /* 200, or the HTTP status of the error */
    char code[64];  /* the error code (status != 200) */
    char msg[800];  /* the error message (status != 200) */
    char *body;     /* 200: the transfer view, a JSON object (malloc'd) */
    char *extra;    /* error: ,"key":value members of the error body, the transfer view among them
                     * once the run looked at the source (malloc'd, may be NULL) */
} ptx_out;

/* Runs one transfer. src_pool / dst_pool say which ends files.c found to be live shared
 * directories (at least one). from / to are clean paths (files.go cleanPath). 0 with *out set
 * (success or a refusal), -1 when not even an answer could be made (out of memory). Member
 * directory ids never appear in the answer: they are replaced by their pool's id. */
int pool_transfer_run(app *a, const char *src, int src_pool, const char *dst, int dst_pool, const char *from, const char *to,
                      int move, int overwrite, ptx_out *out);
void ptx_out_free(ptx_out *o);

/* From files.c: the transfer budget of the user API (TransferBudget: concurrent transfers and
 * temporary bytes) and the largest file one transfer copies (Go's transferLimit). */
int files_transfer_acquire(app *a, long long n, int *status, char *code, size_t ccap, char *msg, size_t mcap);
void files_transfer_release(app *a, long long n);
long long files_transfer_limit(const app *a);

#endif
