#include "http.h"
#include "store.h"

#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <stdio.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <unistd.h>

#define WORKERS 8

/* Keep the fd registered until the worker closes it under the lock. Thus
 * shutdown can interrupt network I/O without racing descriptor reuse. */
struct slot { pthread_t thread; pthread_cond_t ready; int fd; };
static struct slot slots[WORKERS];
static pthread_mutex_t lock = PTHREAD_MUTEX_INITIALIZER;
static int stopping;
static volatile sig_atomic_t wake_fd;

static void wake_main(int sig)
{
    int saved = errno;
    char byte = (char)sig;
    (void)write((int)wake_fd, &byte, 1); /* full nonblocking pipe means already awake */
    errno = saved;
}

static void *worker(void *arg)
{
    struct slot *s = arg;
    pthread_mutex_lock(&lock);
    for (;;) {
        while (s->fd < 0 && !stopping) pthread_cond_wait(&s->ready, &lock);
        if (stopping) break;
        int fd = s->fd;
        pthread_mutex_unlock(&lock);
        nd_serve(fd);
        pthread_mutex_lock(&lock);
        close(fd);
        s->fd = -1;
    }
    if (s->fd >= 0) close(s->fd);
    s->fd = -1;
    pthread_mutex_unlock(&lock);
    return NULL;
}

static int socket_flags(int fd)
{
    int flags = fcntl(fd, F_GETFL);
    return flags < 0 || fcntl(fd, F_SETFD, FD_CLOEXEC) < 0 ||
           fcntl(fd, F_SETFL, flags | O_NONBLOCK) < 0 ? -1 : 0;
}

static int number(const char *s, uint64_t cap, uint64_t *out)
{
    uint64_t n = 0;
    if (!*s) return -1;
    for (; *s; ++s) {
        if (*s < '0' || *s > '9') return -1;
        unsigned d = (unsigned)(*s - '0');
        if (n > (cap - d) / 10) return -1;
        n = n * 10 + d;
    }
    *out = n;
    return 0;
}

static int serve(int listener, int wake)
{
    int started = 0, result = 1;
    for (; started < WORKERS; ++started) {
        struct slot *s = &slots[started];
        s->fd = -1;
        if (pthread_cond_init(&s->ready, NULL) || pthread_create(&s->thread, NULL, worker, s)) {
            fputs("cannot start DAV workers\n", stderr);
            goto done;
        }
    }
    struct pollfd p[] = {{wake, POLLIN, 0}, {listener, POLLIN, 0}};
    for (;;) {
        if (poll(p, 2, -1) < 0) {
            if (errno == EINTR) continue;
            perror("poll"); break;
        }
        if (p[0].revents) { result = 0; break; }
#ifdef __linux__
        int fd = accept4(listener, NULL, NULL, SOCK_CLOEXEC | SOCK_NONBLOCK);
#else
        int fd = accept(listener, NULL, NULL);
#endif
        if (fd < 0) {
            if (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK || errno == ECONNABORTED) continue;
            perror("accept"); break;
        }
#ifndef __linux__
        if (socket_flags(fd)) { close(fd); continue; }
#endif
        int i;
        pthread_mutex_lock(&lock);
        for (i = 0; i < WORKERS; ++i) if (slots[i].fd < 0) {
            slots[i].fd = fd;
            pthread_cond_signal(&slots[i].ready);
            break;
        }
        pthread_mutex_unlock(&lock);
        if (i == WORKERS) {
            static const char busy[] = "HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\nConnection: close\r\n\r\n";
            (void)send(fd, busy, sizeof busy - 1, 0); /* best effort, never wait */
            close(fd);
        }
    }
done:
    close(listener);
    pthread_mutex_lock(&lock);
    stopping = 1;
    for (int i = 0; i < started; ++i) {
        if (slots[i].fd >= 0) shutdown(slots[i].fd, SHUT_RDWR);
        pthread_cond_signal(&slots[i].ready);
    }
    pthread_mutex_unlock(&lock);
    for (int i = 0; i < started; ++i) {
        pthread_join(slots[i].thread, NULL);
        pthread_cond_destroy(&slots[i].ready);
    }
    return result;
}

int main(int argc, char **argv)
{
    const char *state = NULL, *host = "127.0.0.1";
    uint64_t port = 8773, max_bytes = UINT64_C(1) << 30; /* service config defaults */
    int seen = 0;
    for (int i = 1; i < argc; i += 2) {
        if (i + 1 >= argc) goto usage;
        const char *opt = argv[i], *val = argv[i+1];
        int bit;
        if (!strcmp(opt, "--state")) { bit = 1; state = val; }
        else if (!strcmp(opt, "--host")) { bit = 2; host = val; }
        else if (!strcmp(opt, "--port")) { bit = 4; if (number(val, 65535, &port)) goto usage; }
        else if (!strcmp(opt, "--max-bytes")) {
            bit = 8; if (number(val, INT64_MAX, &max_bytes) || !max_bytes) goto usage;
        } else goto usage;
        if (seen & bit) goto usage;
        seen |= bit;
    }
    if (!state || !*state || strcmp(host, "127.0.0.1")) goto usage;
    umask(0077);
    if (nd_store_init(state, max_bytes)) { fputs("DAV store initialization failed\n", stderr); return 1; }

    int wake[2];
    if (pipe(wake) || socket_flags(wake[0]) || socket_flags(wake[1])) { perror("signal pipe"); return 1; }
    wake_fd = wake[1]; /* keep both ends alive until process exit */
    struct sigaction sa = {0};
    sigemptyset(&sa.sa_mask);
    sa.sa_handler = SIG_IGN;
    if (sigaction(SIGPIPE, &sa, NULL)) { perror("SIGPIPE"); return 1; }
    sa.sa_handler = wake_main;
    if (sigaction(SIGTERM, &sa, NULL) || sigaction(SIGINT, &sa, NULL)) { perror("sigaction"); return 1; }

    int fd = socket(AF_INET, SOCK_STREAM, 0), one = 1;
    struct sockaddr_in addr = {.sin_family = AF_INET, .sin_port = htons((uint16_t)port),
                               .sin_addr = {.s_addr = htonl(INADDR_LOOPBACK)}};
    socklen_t size = sizeof addr;
    if (fd < 0 || socket_flags(fd) || setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof one) ||
        bind(fd, (struct sockaddr *)&addr, size) || listen(fd, WORKERS) ||
        getsockname(fd, (struct sockaddr *)&addr, &size)) { perror("DAV listen"); return 1; }
    fprintf(stderr, "DAV listening on %s:%u\n", host, (unsigned)ntohs(addr.sin_port));
    return serve(fd, wake[0]);
usage:
    fputs("usage: okdisk-dav --state PATH [--host 127.0.0.1] [--port PORT] [--max-bytes N]\n", stderr);
    return 2;
}
