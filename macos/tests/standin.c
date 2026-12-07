// Temporary client/CLI/mount binaries for launcher-only tests; never built into real apps.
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
    if (argc != 5 || strcmp(argv[1], "--port") || strcmp(argv[3], "--state")) return 2;
    if (mkdir(argv[4], 0700) && errno != EEXIST) return 2;
    struct sigaction act = {0};
    act.sa_handler = terminate;
    sigemptyset(&act.sa_mask);
    sigaction(SIGTERM, &act, NULL);
    signal(SIGPIPE, SIG_IGN);
    int fd = socket(AF_INET, SOCK_STREAM, 0), on = 1;
    struct sockaddr_in addr = { .sin_len = sizeof(addr), .sin_family = AF_INET,
        .sin_port = htons((unsigned short)atoi(argv[2])), .sin_addr.s_addr = htonl(INADDR_LOOPBACK) };
    if (fd < 0 || setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &on, sizeof(on)) ||
        bind(fd, (struct sockaddr *)&addr, sizeof(addr)) || listen(fd, 4)) return 1;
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
