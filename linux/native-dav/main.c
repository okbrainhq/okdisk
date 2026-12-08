#include "http.h"
#include "mutations.h"
#include "store.h"

#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>
#ifdef __APPLE__
#include <libproc.h>
#include <mach-o/dyld.h>
#endif

#define WORKERS 8
#define DRAIN_SECONDS 2

/* Keep the fd registered until the worker closes it under the lock. Thus
 * shutdown can interrupt network I/O without racing descriptor reuse. */
struct slot { pthread_t thread; pthread_cond_t ready; int fd; };
static struct slot slots[WORKERS];
static pthread_mutex_t lock = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t drained = PTHREAD_COND_INITIALIZER;
static int stopping;
static volatile sig_atomic_t wake_fd;
static int fork_listener = -1, fork_control = -1;

/* CLOEXEC handles exec/spawn, but a persistent supervisor can fork without
 * exec. Install this before calling either peer initializer. */
static void close_in_startup_child(void)
{
    if (fork_listener >= 0) close(fork_listener);
    if (fork_control >= 0) close(fork_control);
    fork_listener = fork_control = -1;
}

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
    pthread_cond_signal(&drained);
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
        if (n > cap / 10 || (n == cap / 10 && d > cap % 10)) return -1;
        n = n * 10 + d;
    }
    *out = n;
    return 0;
}

/* No PATH or argv[0] lookup. Resolve the running binary, then its sibling. */
static int ctl_location(const char *configured, char out[PATH_MAX])
{
    char executable[PATH_MAX], sibling[PATH_MAX];
    if (!configured) {
#ifdef __APPLE__
        uint32_t len = sizeof executable;
        if (_NSGetExecutablePath(executable, &len)) { errno = ENAMETOOLONG; return -1; }
#elif defined(__linux__)
        ssize_t len = readlink("/proc/self/exe", executable, sizeof executable);
        if (len < 0) return -1;
        if ((size_t)len >= sizeof executable) { errno = ENAMETOOLONG; return -1; }
        executable[len] = 0;
#else
        errno = ENOTSUP;
        return -1;
#endif
        if (!realpath(executable, sibling)) return -1;
        char *base = strrchr(sibling, '/') + 1;
        if (sizeof sibling - (size_t)(base - sibling) < sizeof "okdiskctl") {
            errno = ENAMETOOLONG;
            return -1;
        }
        memcpy(base, "okdiskctl", sizeof "okdiskctl");
        configured = sibling;
    }
    struct stat st;
    if (!realpath(configured, out) || stat(out, &st)) return -1;
    if (!S_ISREG(st.st_mode)) { errno = EACCES; return -1; }
    return access(out, X_OK);
}

union address {
    struct sockaddr sa;
    struct sockaddr_in v4;
    struct sockaddr_in6 v6;
    struct sockaddr_storage storage;
};

static int literal(const char *host, uint16_t port, union address *a, socklen_t *len)
{
    if (inet_pton(AF_INET, host, &a->v4.sin_addr) == 1) {
        a->v4.sin_family = AF_INET;
        a->v4.sin_port = htons(port);
        *len = sizeof a->v4;
        return a->v4.sin_addr.s_addr == htonl(INADDR_ANY) ? -1 : 0;
    }
    if (inet_pton(AF_INET6, host, &a->v6.sin6_addr) == 1) {
        a->v6.sin6_family = AF_INET6;
        a->v6.sin6_port = htons(port);
        *len = sizeof a->v6;
        return IN6_IS_ADDR_UNSPECIFIED(&a->v6.sin6_addr) || IN6_IS_ADDR_V4MAPPED(&a->v6.sin6_addr) ? -1 : 0;
    }
    return -1;
}

static int describe(const union address *a, char *host, socklen_t len, unsigned *port, int *loopback)
{
    if (a->sa.sa_family == AF_INET && a->v4.sin_addr.s_addr != htonl(INADDR_ANY)) {
        *port = ntohs(a->v4.sin_port);
        *loopback = (ntohl(a->v4.sin_addr.s_addr) >> 24) == 127;
        return inet_ntop(AF_INET, &a->v4.sin_addr, host, len) ? 0 : -1;
    }
    if (a->sa.sa_family == AF_INET6 && !IN6_IS_ADDR_UNSPECIFIED(&a->v6.sin6_addr) &&
        !IN6_IS_ADDR_V4MAPPED(&a->v6.sin6_addr)) {
        *port = ntohs(a->v6.sin6_port);
        *loopback = IN6_IS_ADDR_LOOPBACK(&a->v6.sin6_addr);
        return inet_ntop(AF_INET6, &a->v6.sin6_addr, host, len) ? 0 : -1;
    }
    errno = EINVAL;
    return -1;
}

static int socket_option_is(int fd, int opt, int expected)
{
    int value;
    socklen_t len = sizeof value;
    if (getsockopt(fd, SOL_SOCKET, opt, &value, &len)) return -1;
    if (value == expected) return 0;
    errno = EINVAL;
    return -1;
}

static int listening(int fd)
{
#ifdef __APPLE__
    /* Darwin does not implement getsockopt(SO_ACCEPTCONN). Query the
     * inherited descriptor without changing its backlog or accepting early. */
    struct socket_fdinfo info;
    int n = proc_pidfdinfo(getpid(), fd, PROC_PIDFDSOCKETINFO, &info, sizeof info);
    if (n == sizeof info && (info.psi.soi_options & SO_ACCEPTCONN)) return 0;
    if (n <= 0) return -1;
#else
    int enabled;
    socklen_t len = sizeof enabled;
    if (getsockopt(fd, SOL_SOCKET, SO_ACCEPTCONN, &enabled, &len)) return -1;
    if (enabled) return 0;
#endif
    errno = EINVAL;
    return -1;
}

static int byte_reply(int fd, char ch)
{
    ssize_t n;
    do n = send(fd, &ch, 1, 0); while (n < 0 && errno == EINTR);
    return n == 1 ? 0 : -1;
}

static void drain(int listener, int started, int control, int ack)
{
    nd_http_begin_drain();
    close(listener);
    pthread_mutex_lock(&lock);
    stopping = 1;
    for (int i = 0; i < started; ++i) {
        if (slots[i].fd >= 0) shutdown(slots[i].fd, SHUT_RD);
        pthread_cond_signal(&slots[i].ready);
    }
    if (ack) (void)byte_reply(control, '=');
    if (control >= 0) close(control);
    /* Let active dispatches finish their responses, but don't let an unread
     * response hold workers until the normal write deadline. */
    struct timespec until;
    clock_gettime(CLOCK_REALTIME, &until);
    until.tv_sec += DRAIN_SECONDS;
    for (;;) {
        int active = 0;
        for (int i = 0; i < started; ++i) active += slots[i].fd >= 0;
        if (!active || pthread_cond_timedwait(&drained, &lock, &until)) break;
    }
    for (int i = 0; i < started; ++i)
        if (slots[i].fd >= 0) shutdown(slots[i].fd, SHUT_RDWR);
    pthread_mutex_unlock(&lock);
    for (int i = 0; i < started; ++i) {
        pthread_join(slots[i].thread, NULL);
        pthread_cond_destroy(&slots[i].ready);
    }
}

static int serve(int listener, int wake, int control, const char *host, unsigned port, int ipv6)
{
    int started = 0, result = 1, ack = 0;
    for (; started < WORKERS; ++started) {
        struct slot *s = &slots[started];
        s->fd = -1;
        if (pthread_cond_init(&s->ready, NULL)) goto worker_error;
        if (pthread_create(&s->thread, NULL, worker, s)) {
            pthread_cond_destroy(&s->ready);
            goto worker_error;
        }
    }
    if (control >= 0 && byte_reply(control, '!')) goto done;
    fprintf(stderr, ipv6 ? "DAV listening on [%s]:%u\n" : "DAV listening on %s:%u\n", host, port);
    struct pollfd p[] = {{wake, POLLIN, 0}, {control, POLLIN, 0}, {listener, POLLIN, 0}};
    for (;;) {
        if (poll(p, 3, -1) < 0) {
            if (errno == EINTR) continue;
            perror("poll"); break;
        }
        if (p[0].revents) { result = 0; break; }
        if (p[1].revents) {
            char ch;
            ssize_t n = recv(control, &ch, 1, 0);
            if (!n) { result = 0; break; }
            if (n < 0) {
                if (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK) continue;
                /* Controller disappeared (including a reset). */
                result = 0; break;
            }
            if (ch == 'D') { result = 0; ack = 1; break; }
            if (ch != 'R' && ch != 'W') { fputs("invalid DAV control byte\n", stderr); break; }
            nd_http_set_writable(ch == 'W');
            if (byte_reply(control, '=')) { result = 0; break; }
            continue; /* Prioritize control over accepting a new connection. */
        }
        if (!(p[2].revents & POLLIN)) { fputs("DAV listener closed unexpectedly\n", stderr); break; }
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
    goto done;
worker_error:
    fputs("cannot start DAV workers\n", stderr);
done:
    drain(listener, started, control, ack);
    return result;
}

int main(int argc, char **argv)
{
    const char *state = NULL, *host = "127.0.0.1", *ctl = NULL;
    uint64_t port = 8773, max_bytes = UINT64_C(1) << 30;
    int seen = 0, writable = 0, fd = -1, control = -1;
    for (int i = 1; i < argc; ++i) {
        const char *opt = argv[i];
        int bit;
        if (!strcmp(opt, "--writable")) { bit = 16; writable = 1; }
        else {
            if (++i >= argc) goto usage;
            const char *val = argv[i];
            if (!strcmp(opt, "--state")) { bit = 1; state = val; }
            else if (!strcmp(opt, "--host")) { bit = 2; host = val; }
            else if (!strcmp(opt, "--port")) { bit = 4; if (number(val, 65535, &port)) goto usage; }
            else if (!strcmp(opt, "--max-bytes")) {
                bit = 8;
                if (number(val, INT64_MAX, &max_bytes) || !max_bytes || max_bytes > SIZE_MAX) goto usage;
            } else if (!strcmp(opt, "--ctl")) { bit = 32; ctl = val; if (!*ctl) goto usage; }
            else if (!strcmp(opt, "--listen-fd") || !strcmp(opt, "--control-fd")) {
                uint64_t n;
                if (number(val, INT_MAX, &n) || n < 3) goto usage;
                if (!strcmp(opt, "--listen-fd")) { bit = 64; fd = (int)n; }
                else { bit = 128; control = (int)n; }
            } else goto usage;
        }
        if (seen & bit) goto usage;
        seen |= bit;
    }
    if (!state || !*state || ((fd >= 0) != (control >= 0)) || (fd >= 0 && (fd == control || (seen & 6)))) goto usage;
    union address addr = {0};
    socklen_t size;
    if (fd < 0 && literal(host, (uint16_t)port, &addr, &size)) goto usage;
    umask(0077);

    if (fd >= 0) {
        union address peer;
        socklen_t plen = sizeof peer;
        if (socket_option_is(fd, SO_TYPE, SOCK_STREAM) || listening(fd) ||
            socket_option_is(control, SO_TYPE, SOCK_STREAM) ||
            getpeername(control, &peer.sa, &plen) || socket_flags(fd) || socket_flags(control)) {
            perror("DAV inherited sockets"); return 1;
        }
    } else {
        int one = 1;
        fd = socket(addr.sa.sa_family, SOCK_STREAM, 0);
        if (fd < 0 || socket_flags(fd) || setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof one) ||
            (addr.sa.sa_family == AF_INET6 && setsockopt(fd, IPPROTO_IPV6, IPV6_V6ONLY, &one, sizeof one)) ||
            bind(fd, &addr.sa, size)) { perror("DAV bind"); return 1; }
    }
    fork_listener = fd;
    fork_control = control;
    int err = pthread_atfork(NULL, NULL, close_in_startup_child);
    if (err) { errno = err; perror("DAV fork guard"); return 1; }
    char numeric[INET6_ADDRSTRLEN], ctl_path[PATH_MAX];
    unsigned actual_port;
    int loopback;
    size = sizeof addr;
    if (getsockname(fd, &addr.sa, &size) || describe(&addr, numeric, sizeof numeric, &actual_port, &loopback)) {
        perror("DAV listener address"); return 1;
    }
    if (ctl_location(ctl, ctl_path)) { perror("DAV okdiskctl path"); return 1; }
    if (nd_store_init(state, max_bytes)) { fputs("DAV store initialization failed\n", stderr); return 1; }
    if (nd_mutations_init(state, max_bytes, ctl_path)) { fputs("DAV mutations initialization failed\n", stderr); return 1; }
    /* Only initializers may create fork-only supervisors. Later subprocesses
     * exec; don't leave stale descriptor numbers in the startup callback. */
    fork_listener = fork_control = -1;

    int wake[2];
    if (pipe(wake) || socket_flags(wake[0]) || socket_flags(wake[1])) { perror("signal pipe"); return 1; }
    wake_fd = wake[1]; /* keep both ends alive until process exit */
    struct sigaction sa = {0};
    sigemptyset(&sa.sa_mask);
    sa.sa_handler = SIG_IGN;
    if (sigaction(SIGPIPE, &sa, NULL)) { perror("SIGPIPE"); return 1; }
    sa.sa_handler = wake_main;
    if (sigaction(SIGTERM, &sa, NULL) || sigaction(SIGINT, &sa, NULL)) { perror("sigaction"); return 1; }
    if (control < 0 && listen(fd, WORKERS)) { perror("DAV listen"); return 1; }
    if (nd_http_init(loopback, max_bytes, writable)) { perror("DAV scratch initialization"); return 1; }
    int status = serve(fd, wake[0], control, numeric, actual_port, addr.sa.sa_family == AF_INET6);
    nd_http_cleanup();
    return status;
usage:
    fputs("usage: okdisk-dav --state PATH [--ctl PATH] [--max-bytes N] [--writable]\n"
          "       [--host IP --port PORT | --listen-fd N --control-fd M]\n", stderr);
    return 2;
}
