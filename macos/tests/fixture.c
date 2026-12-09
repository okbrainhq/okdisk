// Foreground service fixture for launcher failure/transition tests only.
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

static int write_all(int fd, const char *buf, size_t len) {
    size_t sent = 0;
    while (sent < len) {
        ssize_t n = write(fd, buf + sent, len - sent);
        if (n < 0) {
            if (errno == EINTR) continue;
            return -1;
        }
        if (n == 0) return -1;
        sent += (size_t)n;
    }
    return 0;
}

int main(int argc, char **argv) {
    if (argc != 3) return 2;
    const char *mode = argv[1];
    if (strcmp(mode, "slow") != 0 && strcmp(mode, "stall") != 0 &&
        strcmp(mode, "ignore") != 0 && strcmp(mode, "crash") != 0) {
        return 2;
    }

    char *end = NULL;
    errno = 0;
    long port = strtol(argv[2], &end, 10);
    if (errno != 0 || end == argv[2] || *end != '\0' || port < 1 || port > 65535) {
        return 2;
    }

    if (strcmp(mode, "crash") == 0) {
        return 23;
    }
    if (strcmp(mode, "ignore") == 0) {
        signal(SIGTERM, SIG_IGN);
    }
    signal(SIGPIPE, SIG_IGN);

    int fd = socket(AF_INET, SOCK_STREAM, 0);
    if (fd < 0) return 1;
    int on = 1;
    struct sockaddr_in addr = {
        .sin_len = sizeof(addr),
        .sin_family = AF_INET,
        .sin_port = htons((unsigned short)port),
        .sin_addr.s_addr = htonl(INADDR_LOOPBACK),
    };
    if (setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &on, sizeof(on)) != 0 ||
        bind(fd, (struct sockaddr *)&addr, sizeof(addr)) != 0 ||
        listen(fd, 16) != 0) {
        close(fd);
        return 1;
    }

    int marker = open("listening", O_WRONLY | O_CREAT | O_TRUNC, 0600);
    if (marker < 0) {
        close(fd);
        return 1;
    }
    close(marker);

    if (strcmp(mode, "slow") == 0) {
        usleep(1750000);
    }
    if (strcmp(mode, "stall") == 0) {
        for (;;) {
            pause();
        }
    }

    const char reply[] = "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
    for (;;) {
        int client = accept(fd, NULL, NULL);
        if (client < 0) {
            if (errno == EINTR) continue;
            break;
        }
        char buf[8192];
        size_t total = 0;
        while (total + 1 < sizeof(buf)) {
            ssize_t n = read(client, buf + total, sizeof(buf) - 1 - total);
            if (n < 0) {
                if (errno == EINTR) continue;
                break;
            }
            if (n == 0) break;
            total += (size_t)n;
            buf[total] = '\0';
            if (strstr(buf, "\r\n\r\n") != NULL) break;
        }
        (void)write_all(client, reply, sizeof(reply) - 1);
        close(client);
    }

    close(fd);
    return 0;
}
