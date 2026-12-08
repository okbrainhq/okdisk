/* Test-only executable. It exposes the capability on a private stdout pipe so
 * the protocol tests can drive the same bridge without a kernel mount. */
#include "bridge.h"
#include <stdio.h>
#include <unistd.h>

int main(int argc, char **argv)
{
    struct upstream u;
    if (argc != 4 || !upstream_init(&u, "127.0.0.1", argv[1], argv[2], argv[3]) ||
        upstream_init_http()) return 2;
    struct server *s = server_start(&u, geteuid(), getegid());
    if (!s) { perror("RPC probe"); upstream_cleanup_http(); return 1; }
    printf("%u %s\n", server_port(s), server_export(s));
    fflush(stdout);
    int command;
    while ((command = getchar()) != EOF) {
        if (command == 'd') printf("drain %d\n", server_drain(s));
        else if (command == 'r') { server_resume_writes(s); puts("resumed"); }
        else if (command == 's') {
            int err = server_stop(s);
            printf("stop %d\n", err);
            if (!err) return 0;
        }
        fflush(stdout);
    }
    int err = server_error(s);
    if (server_stop(s)) return 1;
    upstream_cleanup_http();
    return !!err;
}
