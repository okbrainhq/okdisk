#include "client.h"
#include "filesystem.h"

#include <errno.h>
#include <fcntl.h>
#include <mach-o/dyld.h>
#include <poll.h>
#include <pthread.h>
#include <pwd.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

unsigned local_port = DEFAULT_PORT;
_Static_assert(ATOMIC_BOOL_LOCK_FREE == 2, "signal flag must be lock-free");
atomic_bool stopping;
char mutation_token[65];
static int state_fd = -1;
static struct endpoint configured;
static pthread_mutex_t config_lock = PTHREAD_MUTEX_INITIALIZER;
static pthread_mutex_t clients_lock = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t clients_done = PTHREAD_COND_INITIALIZER;
static unsigned clients;

uint64_t now_ms(void) {
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return (uint64_t)t.tv_sec * 1000 + (uint64_t)t.tv_nsec / 1000000;
}

int wait_fd(int fd, short events, uint64_t deadline) {
    struct pollfd p = { .fd = fd, .events = events };
    while (!stopping) {
        uint64_t now = now_ms();
        if (now >= deadline) { errno = ETIMEDOUT; return -1; }
        int n = poll(&p, 1, deadline - now > 200 ? 200 : (int)(deadline - now));
        if (n > 0) return 0;  /* let the following syscall report EOF or the error */
        if (n < 0 && errno != EINTR) return -1;
    }
    errno = EINTR;
    return -1;
}

int nonblocking(int fd) {
    int flags = fcntl(fd, F_GETFL);
    return flags == -1 || fcntl(fd, F_SETFL, flags | O_NONBLOCK) == -1 ||
        fcntl(fd, F_SETFD, FD_CLOEXEC) == -1 ? -1 : 0;
}

bool number(const char *s, uint64_t max, uint64_t *result) {
    uint64_t n = 0;
    if (!s || !*s) return false;
    for (; *s; ++s) {
        if (*s < '0' || *s > '9' || n > max / 10 ||
            (n == max / 10 && (unsigned)(*s - '0') > max % 10)) return false;
        n = n * 10 + (unsigned)(*s - '0');
    }
    *result = n;
    return true;
}

static int hex(unsigned char c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

static size_t utf8_width(const unsigned char *s) {
    unsigned c = *s;
    if (c < 0x80) return 1;
    size_t n = c >= 0xc2 && c <= 0xdf ? 2 : c >= 0xe0 && c <= 0xef ? 3 :
               c >= 0xf0 && c <= 0xf4 ? 4 : 0;
    for (size_t i = 1; i < n; ++i) {
        unsigned b = s[i];
        if (b < 0x80 || b > 0xbf || (i == 1 && ((c == 0xe0 && b < 0xa0) ||
            (c == 0xed && b >= 0xa0) || (c == 0xf0 && b < 0x90) || (c == 0xf4 && b >= 0x90)))) return 0;
    }
    return n;
}

bool valid_utf8(const char *s) {
    while (*s) {
        size_t n = utf8_width((const unsigned char *)s);
        if (!n) return false;
        s += n;
    }
    return true;
}

bool dir_id(const char *s) {
    return strlen(s) == DIR_LEN && strspn(s, "0123456789abcdef") == DIR_LEN;
}

bool remote_path(char *s, bool browse) {
    size_t n = strlen(s);
    if (browse && n && s[0] == '/') { memmove(s, s + 1, n); --n; }
    if (browse && n && s[n - 1] == '/') s[--n] = '\0';
    if (n == 0) return browse;
    if (n > REMOTE_MAX || *s == '-' || !valid_utf8(s)) return false;
    for (;;) {
        size_t len = strcspn(s, "/");
        if (len == 0 || len > 255 || (len == 1 && s[0] == '.') ||
            (len == 2 && s[0] == '.' && s[1] == '.')) return false;
        for (size_t i = 0; i < len; i++) {
            unsigned char c = (unsigned char)s[i];
            if (c < 32 || c == 127 || c == '\\') return false;
        }
        if (!s[len]) return true;
        s += len + 1;
    }
}

bool decode(char *out, size_t cap, const char *s, bool form, bool no_encoded_slash) {
    while (*s) {
        unsigned char c = (unsigned char)*s++;
        if (c == '%') {
            if (!s[0] || !s[1] || hex(s[0]) < 0 || hex(s[1]) < 0) return false;
            c = (unsigned char)(16 * hex(s[0]) + hex(s[1]));
            s += 2;
            if (no_encoded_slash && c == '/') return false;
        } else if (c == '+' && form) c = ' ';
        if (!c || cap <= 1) return false;
        *out++ = (char)c;
        --cap;
    }
    *out = '\0';
    return true;
}

void encode(char *out, const char *s, bool keep_slash) {
    static const char digits[] = "0123456789ABCDEF";
    for (; *s; ++s) {
        unsigned char c = (unsigned char)*s;
        if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
            c == '-' || c == '_' || c == '.' || c == '~' || (keep_slash && c == '/')) *out++ = (char)c;
        else { *out++ = '%'; *out++ = digits[c >> 4]; *out++ = digits[c & 15]; }
    }
    *out = '\0';
}

void json_string(FILE *f, const char *s) {
    fputc('"', f);
    while (*s) {
        unsigned char c = (unsigned char)*s;
        if (c == '"' || c == '\\') { fputc('\\', f); fputc(c, f); s++; }
        else if (c < 32 || c == 127) { fprintf(f, "\\u%04x", (unsigned)c); s++; }
        else {
            size_t n = utf8_width((const unsigned char *)s);
            if (!n) { fputs("\\ufffd", f); s++; }
            else { fwrite(s, 1, n, f); s += n; }
        }
    }
    fputc('"', f);
}

bool endpoint_parse(struct endpoint *out, const char *host, const char *port) {
    uint64_t p;
    if (!number(port, 65535, &p) || !p) return false;
    /* Fixed alias only: use the same numeric endpoint for sockets, disk and mounts. */
    if (!strcasecmp(host, "localhost")) host = "127.0.0.1";
    struct endpoint ep = { .port = (unsigned)p };
    struct sockaddr_in a4 = { .sin_len = sizeof(a4), .sin_family = AF_INET, .sin_port = htons((uint16_t)p) };
    struct sockaddr_in6 a6 = { .sin6_len = sizeof(a6), .sin6_family = AF_INET6, .sin6_port = htons((uint16_t)p) };
    if (inet_pton(AF_INET, host, &a4.sin_addr) == 1) {
        uint32_t addr = ntohl(a4.sin_addr.s_addr);
        if (!addr || IN_MULTICAST(addr) || addr == UINT32_MAX ||
            (p == local_port && addr >> 24 == 127)) return false;
        memcpy(&ep.address, &a4, sizeof(a4));
        ep.length = sizeof(a4);
        if (!inet_ntop(AF_INET, &a4.sin_addr, ep.ip, sizeof(ep.ip)) || strcmp(host, ep.ip)) return false;
    } else if (inet_pton(AF_INET6, host, &a6.sin6_addr) == 1) {
        if (IN6_IS_ADDR_UNSPECIFIED(&a6.sin6_addr) || IN6_IS_ADDR_MULTICAST(&a6.sin6_addr) ||
            IN6_IS_ADDR_V4MAPPED(&a6.sin6_addr) || IN6_IS_ADDR_LINKLOCAL(&a6.sin6_addr)) return false;
        memcpy(&ep.address, &a6, sizeof(a6));
        ep.length = sizeof(a6);
        if (!inet_ntop(AF_INET6, &a6.sin6_addr, ep.ip, sizeof(ep.ip))) return false;
    } else return false;
    *out = ep;
    return true;
}

struct endpoint endpoint_get(void) {
    pthread_mutex_lock(&config_lock);
    struct endpoint ep = configured;
    pthread_mutex_unlock(&config_lock);
    return ep;
}

static int private_file(char *name, const char *prefix) {
    for (int i = 0; i < 8; ++i) {
        snprintf(name, 64, "%s-%08x%08x", prefix, arc4random(), arc4random());
        int fd = openat(state_fd, name, O_RDWR | O_CREAT | O_EXCL | O_CLOEXEC, 0600);
        if (fd >= 0 || errno != EEXIST) return fd;
    }
    return -1;
}

int stage_open(void) {
    char name[64];
    int fd = private_file(name, ".transfer");
    if (fd >= 0 && unlinkat(state_fd, name, 0) != 0) { close(fd); return -1; }
    return fd;
}

bool endpoint_save(const struct endpoint *ep) {
    pthread_mutex_lock(&config_lock);
    char name[64];
    int fd = private_file(name, ".endpoint");
    bool ok = false;
    if (fd >= 0) {
        char body[80];
        int len = snprintf(body, sizeof(body), "%s\n%u\n", ep->ip, ep->port);
        bool synced = write(fd, body, (size_t)len) == len && fsync(fd) == 0;
        int closed = close(fd);
        if (synced && closed == 0 && renameat(state_fd, name, state_fd, "endpoint") == 0) {
            configured = *ep;
            ok = true;
            if (fsync(state_fd) != 0 && errno != EINVAL && errno != ENOTSUP)
                perror("okdisk-client: syncing state directory");
        } else unlinkat(state_fd, name, 0);
    }
    pthread_mutex_unlock(&config_lock);
    return ok;
}

static bool private_regular(int fd) {
    struct stat s;
    return fstat(fd, &s) == 0 && S_ISREG(s.st_mode) && s.st_uid == geteuid() &&
           s.st_nlink == 1 && !(s.st_mode & 077);
}

static int open_state(const char *path) {
    char dst[PATH_MAX];
    if (!*path || strlcpy(dst, path, sizeof(dst)) >= sizeof(dst)) { errno = EINVAL; return -1; }
    size_t len = strlen(dst);
    while (len > 1 && dst[len - 1] == '/') dst[--len] = '\0';
    for (char *p = dst + 1; *p; ++p) if (*p == '/') {
        *p = 0;
        if (mkdir(dst, 0700) != 0 && errno != EEXIST) return -1;
        *p = '/';
    }
    if (mkdir(dst, 0700) != 0 && errno != EEXIST) return -1;
    state_fd = open(dst, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (state_fd < 0) return -1;
    struct stat s;
    if (fstat(state_fd, &s) != 0 || s.st_uid != geteuid() || (s.st_mode & 077)) { errno = EACCES; return -1; }
    int lock = openat(state_fd, "lock", O_CREAT | O_RDWR | O_NOFOLLOW | O_CLOEXEC | O_NONBLOCK, 0600);
    if (lock < 0) return -1;
    if (!private_regular(lock)) { errno = EACCES; return -1; }
    if (flock(lock, LOCK_EX | LOCK_NB) < 0) return -1;

    int fd = openat(state_fd, "endpoint", O_RDONLY | O_NOFOLLOW | O_CLOEXEC | O_NONBLOCK);
    if (fd < 0) return errno == ENOENT ? 0 : -1;
    if (!private_regular(fd)) { close(fd); errno = EACCES; return -1; }
    char b[128];
    ssize_t n = read(fd, b, sizeof(b) - 1);
    close(fd);
    if (n <= 0 || n >= (ssize_t)(sizeof(b) - 1) || memchr(b, 0, (size_t)n)) { errno = EINVAL; return -1; }
    b[n] = '\0';
    char *port = strchr(b, '\n');
    char *end = port ? strchr(port + 1, '\n') : NULL;
    if (!end || end[1]) { errno = EINVAL; return -1; }
    *port++ = *end = '\0';
    if (!endpoint_parse(&configured, b, port)) {
        /* A previously valid endpoint may now be this instance's port. Keep the UI usable. */
        fprintf(stderr, "okdisk-client: saved endpoint unusable; configure an API address in the UI\n");
    }
    return 0;
}

static void stop_signal(int signum) { (void)signum; stopping = 1; }

static void *handle(void *arg) {
    int fd = (int)(intptr_t)arg;
    serve(fd);
    close(fd);
    pthread_mutex_lock(&clients_lock);
    --clients;
    pthread_cond_signal(&clients_done);
    pthread_mutex_unlock(&clients_lock);
    return NULL;
}

int main(int argc, char **argv) {
    char executable[PATH_MAX], canonical[PATH_MAX];
    uint32_t cap = sizeof(executable);
    if (_NSGetExecutablePath(executable, &cap) != 0 || !realpath(executable, canonical)) {
        fputs("okdisk-client: cannot resolve executable directory\n", stderr);
        return 1;
    }
    if (argc == 2 && !strcmp(argv[1], "--check-filesystem")) {
        char type[MFSTYPENAMELEN];
        const char *problem = filesystem_preflight(canonical, type);
        if (problem) { fprintf(stderr, "%s\n", problem); return 1; }
        printf("macOS reports this bundled FSKit module enabled (%s); no mount was attempted.\n", type);
        return 0;
    }
    const char *state = NULL;
    bool have_port = false;
    for (int i = 1; i < argc; ++i) {
        if (strcmp(argv[i], "--port") == 0 && !have_port && i + 1 < argc) {
            uint64_t p;
            if (!number(argv[++i], 65535, &p) || !p) goto usage;
            local_port = (unsigned)p;
            have_port = true;
        } else if (strcmp(argv[i], "--state") == 0 && !state && i + 1 < argc) state = argv[++i];
        else if (strcmp(argv[i], "--help") == 0 && argc == 2) {
            puts("usage: okdisk-client [--port N] [--state DIR] | --check-filesystem");
            return 0;
        } else goto usage;
    }
    char default_state[PATH_MAX];
    if (!state) {
        struct passwd *pw = getpwuid(geteuid());
        if (!pw || snprintf(default_state, sizeof(default_state), "%s/Library/Application Support/OKDisk/Client", pw->pw_dir) >= (int)sizeof(default_state)) {
            fputs("okdisk-client: cannot resolve default state path; use --state\n", stderr);
            return 1;
        }
        state = default_state;
    }
    umask(077);
    if (open_state(state) != 0) { perror("okdisk-client: opening private state"); return 1; }
    mounts_init(canonical);
    for (size_t i = 0; i < 8; ++i) snprintf(mutation_token + i * 8, 9, "%08x", arc4random());

    struct sigaction sa = { .sa_handler = stop_signal };
    sigemptyset(&sa.sa_mask);
    sigaction(SIGINT, &sa, NULL);
    sigaction(SIGTERM, &sa, NULL);
    signal(SIGPIPE, SIG_IGN);
    int listener = socket(AF_INET, SOCK_STREAM, 0);
    struct sockaddr_in addr = { .sin_len = sizeof(addr), .sin_family = AF_INET,
        .sin_port = htons((uint16_t)local_port), .sin_addr.s_addr = htonl(INADDR_LOOPBACK) };
    int one = 1;
    if (listener < 0 || nonblocking(listener) != 0 ||
        setsockopt(listener, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one)) != 0 ||
        bind(listener, (struct sockaddr *)&addr, sizeof(addr)) != 0 || listen(listener, 32) != 0) {
        perror("okdisk-client: listening on loopback");
        return 1;
    }
    printf("okdisk-client: http://127.0.0.1:%u/\n", local_port);
    fflush(stdout);
    pthread_attr_t attr;
    pthread_attr_init(&attr);
    pthread_attr_setdetachstate(&attr, PTHREAD_CREATE_DETACHED);
    while (!stopping) {
        mounts_tick();
        if (wait_fd(listener, POLLIN, now_ms() + 200) != 0) continue;
        int fd = accept(listener, NULL, NULL);
        if (fd < 0) continue;
        if (nonblocking(fd) != 0) { close(fd); continue; }
        pthread_mutex_lock(&clients_lock);
        pthread_t thread;
        if (clients < 12 && pthread_create(&thread, &attr, handle, (void *)(intptr_t)fd) == 0) ++clients;
        else {
            const char busy[] = "HTTP/1.1 503 Service Unavailable\r\nCache-Control: no-store\r\nConnection: close\r\nContent-Length: 0\r\n\r\n";
            (void)send(fd, busy, sizeof(busy) - 1, 0);
            close(fd);
        }
        pthread_mutex_unlock(&clients_lock);
    }
    close(listener);
    pthread_attr_destroy(&attr);
    pthread_mutex_lock(&clients_lock);
    while (clients) pthread_cond_wait(&clients_done, &clients_lock);
    pthread_mutex_unlock(&clients_lock);
    return mounts_shutdown();
usage:
    fputs("usage: okdisk-client [--port N] [--state DIR] | --check-filesystem\n", stderr);
    return 2;
}
