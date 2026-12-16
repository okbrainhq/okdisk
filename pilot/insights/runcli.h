/* runcli.h - run one CLI process with bounded time and output, no shell. */
#ifndef PILOT_RUNCLI_H
#define PILOT_RUNCLI_H

#include <stddef.h>

#define RUNCLI_ERR_TAIL 4096 /* last stderr bytes kept */

typedef enum runcli_status {
    RUNCLI_EXITED,       /* the process exited (or was killed by a signal it got elsewhere) */
    RUNCLI_SPAWN_FAILED, /* could not start: err holds errno */
    RUNCLI_TIMEOUT,      /* deadline passed: the process group was killed */
    RUNCLI_TOO_LARGE,    /* stdout exceeded out_max: the process group was killed */
    RUNCLI_IO_ERROR      /* pipe or poll failure: err holds errno; the process group was killed */
} runcli_status;

typedef struct runcli_result {
    runcli_status status;
    int exit_code;   /* RUNCLI_EXITED: exit status, or -signal (as linux/server/cli.go reports it) */
    int err;         /* errno for RUNCLI_SPAWN_FAILED / RUNCLI_IO_ERROR */
    char *out;       /* stdout, NUL-terminated (malloc'd, may be NULL): free with runcli_free */
    size_t out_len;
    char err_tail[RUNCLI_ERR_TAIL + 1]; /* last stderr bytes, NUL-terminated */
    size_t err_len;
} runcli_result;

/* Run argv[0] (an absolute path) with argv and a fixed minimal environment, stdin from /dev/null,
 * in its own process group. Waits at most timeout_ms in total; on timeout, oversized stdout or an
 * I/O error the whole process group is killed with SIGKILL. The child is always reaped before
 * returning, and anything else left in its process group is killed. Thread-safe. Returns 0 when
 * r->status is RUNCLI_EXITED, else -1. */
int runcli(char *const argv[], unsigned timeout_ms, size_t out_max, runcli_result *r);
void runcli_free(runcli_result *r);

#endif
