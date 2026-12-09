/* okdiskctl - machine CLI for the OKDisk C core.
 *   okdiskctl --state STATE COMMAND [ARGS...]
 * Exactly one JSON object is written to stdout. Everything after COMMAND is positional and taken
 * literally (no option parsing). See linux/FORMAT.md. */
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>

#include "okdisk.h"

int main(int argc, char **argv) {
    umask(077);
    const char *state = NULL;
    int i = 1;
    while (i < argc && argv[i][0] == '-' && argv[i][1] == '-') {
        if (!strcmp(argv[i], "--state") && i + 1 < argc) {
            state = argv[i + 1];
            i += 2;
        } else if (!strcmp(argv[i], "--version")) {
            printf("{\"ok\":true,\"version\":\"%s\",\"warnings\":[]}\n", OKDISK_VERSION);
            return 0;
        } else {
            printf("{\"ok\":false,\"error\":\"usage\",\"message\":\"unknown option\",\"warnings\":[]}\n");
            return OKD_EXIT_USAGE;
        }
    }
    if (!state && (i >= argc || strcmp(argv[i], "rebuild") != 0)) {
        printf("{\"ok\":false,\"error\":\"usage\",\"message\":\"usage: okdiskctl --state STATE COMMAND ...\","
               "\"warnings\":[]}\n");
        return OKD_EXIT_USAGE;
    }
    int code = OKD_EXIT_ERROR;
    char *json = okd_execute(state, argc - i, argv + i, &code);
    if (!json) {
        printf("{\"ok\":false,\"error\":\"internal\",\"message\":\"out of memory\",\"warnings\":[]}\n");
        return OKD_EXIT_ERROR;
    }
    fputs(json, stdout);
    fputc('\n', stdout);
    free(json);
    if (fflush(stdout) != 0) return OKD_EXIT_ERROR;
    return code;
}
