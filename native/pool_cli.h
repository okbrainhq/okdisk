/* pool_cli.h - run okdiskctl for the shared-directory module, bounded in time and output, without
 * a shell, and read its one-line JSON answer (FORMAT.md §7). */
#ifndef OKDISK_POOL_CLI_H
#define OKDISK_POOL_CLI_H

#include "pool_json.h"

#define PCLI_TIMEOUT_MS 120000             /* metadata commands (linux/server: 60-120 s) */
#define PCLI_DATA_TIMEOUT_MS (6 * 3600000) /* commands that move file bytes (Go: no deadline) */
#define PCLI_OUT_MAX (64u * 1024 * 1024) /* MaxCLIStdout */
#define PCLI_MAX_ARGS 16

typedef struct pcli_res {
    int ok;          /* 1 when the CLI printed {"ok":true,...} */
    pj_val *doc;     /* the printed object (success or core error), NULL when there was none */
    char code[64];   /* error code: the core's, or timeout / cli_unavailable / cli_failed / cli_bad_output */
    char msg[600];   /* error message (bounded) */
    int exit_code;   /* exit status, -signal when killed */
} pcli_res;

/* The deadline of a command: PCLI_DATA_TIMEOUT_MS for get/put and friends, else PCLI_TIMEOUT_MS. */
unsigned pcli_timeout_for(const char *cmd);

/* Runs CLI --state STATE args... (NULL-terminated, at most PCLI_MAX_ARGS). Returns 0 when the
 * command succeeded (r->ok), -1 otherwise with r->code / r->msg set. r->doc may be set either way.
 * Thread-safe. */
int pcli_run(const char *cli, const char *state, pcli_res *r, const char *const args[]);
void pcli_free(pcli_res *r);

/* Exit-free check used by tests of the module: whether the command name is a write. */
int pcli_is_write(const char *cmd);

#endif
