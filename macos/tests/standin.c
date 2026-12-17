// Temporary server/CLI stand-in binary for launcher-only tests; never built into real apps.
#include <arpa/inet.h>
#include <errno.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <unistd.h>

static volatile sig_atomic_t stop;
static void terminate(int signum) { (void)signum; stop = 1; }

int main(int argc, char **argv) {
    const char *port_str = NULL;
    const char *state_dir = NULL;
    for (int i = 1; i + 1 < argc; i++) {
        if (!strcmp(argv[i], "--port") || !strcmp(argv[i], "--admin-port")) {
            port_str = argv[++i];
        } else if (!strcmp(argv[i], "--state")) {
            state_dir = argv[++i];
        } else if (!strcmp(argv[i], "--cli") || !strcmp(argv[i], "--service-dir")) {
            i++;
        } else {
            return 2;
        }
    }
    if (!port_str || !state_dir) return 2;
    if (mkdir(state_dir, 0700) && errno != EEXIST) return 2;
    struct sigaction act = {0};
    act.sa_handler = terminate;
    sigemptyset(&act.sa_mask);
    sigaction(SIGTERM, &act, NULL);
    signal(SIGPIPE, SIG_IGN);
    int fd = socket(AF_INET, SOCK_STREAM, 0), on = 1;
    struct sockaddr_in addr = { .sin_len = sizeof(addr), .sin_family = AF_INET,
        .sin_port = htons((unsigned short)atoi(port_str)), .sin_addr.s_addr = htonl(INADDR_LOOPBACK) };
    if (fd < 0 || setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &on, sizeof(on)) ||
        bind(fd, (struct sockaddr *)&addr, sizeof(addr)) || listen(fd, 4)) return 1;
    const char *prog = strrchr(argv[0], '/');
    prog = prog ? prog + 1 : argv[0];
    printf("%s: admin site http://127.0.0.1:%u/\n", prog, (unsigned)atoi(port_str));
    fflush(stdout);
    while (!stop) {
        int client = accept(fd, NULL, NULL);
        if (client < 0) continue;
        char request[512];
        const char reply[] = "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
        if (read(client, request, sizeof(request)) > 0) (void)write(client, reply, sizeof(reply) - 1);
        close(client);
    }
    close(fd);
    return 0;
}
