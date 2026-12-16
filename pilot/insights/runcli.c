/* runcli.c - see runcli.h. */
#include "runcli.h"

#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <spawn.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

/* Same environment linux/server/cli.go gives okdiskctl. */
static char *const child_env[] = { "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "LC_ALL=C.UTF-8", NULL };

/* Pipes are created close-on-exec, then dup2'd onto the child's stdout/stderr. pipe() plus
 * FD_CLOEXEC is not atomic, so creating pipes and spawning is serialised: otherwise a child spawned
 * by another worker thread could inherit this request's write end and delay its EOF. */
static pthread_mutex_t spawn_lock = PTHREAD_MUTEX_INITIALIZER;

static long long now_ms(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (long long)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

static int cloexec_pipe(int fds[2])
{
    if (pipe(fds) != 0) return -1;
    if (fcntl(fds[0], F_SETFD, FD_CLOEXEC) != 0 || fcntl(fds[1], F_SETFD, FD_CLOEXEC) != 0) {
        int e = errno;
        close(fds[0]);
        close(fds[1]);
        errno = e;
        return -1;
    }
    return 0;
}

static int spawn(char *const argv[], pid_t *pid, int *out_r, int *err_r)
{
    int out[2] = { -1, -1 }, err[2] = { -1, -1 }, rc = -1, e = 0;
    posix_spawn_file_actions_t fa;
    posix_spawnattr_t at;
    sigset_t none, dfl;

    if ((e = posix_spawn_file_actions_init(&fa)) != 0) return e;
    if ((e = posix_spawnattr_init(&at)) != 0) {
        posix_spawn_file_actions_destroy(&fa);
        return e;
    }
    sigemptyset(&none);
    sigemptyset(&dfl);
    sigaddset(&dfl, SIGPIPE);
    sigaddset(&dfl, SIGINT);
    sigaddset(&dfl, SIGTERM);
    sigaddset(&dfl, SIGHUP);
    sigaddset(&dfl, SIGCHLD);
    /* Own process group (so a timeout can kill everything it started), no blocked signals, and
     * default dispositions for signals the server may ignore or handle. */
    if ((e = posix_spawnattr_setflags(&at, POSIX_SPAWN_SETPGROUP | POSIX_SPAWN_SETSIGMASK |
                                               POSIX_SPAWN_SETSIGDEF)) != 0 ||
        (e = posix_spawnattr_setpgroup(&at, 0)) != 0 || (e = posix_spawnattr_setsigmask(&at, &none)) != 0 ||
        (e = posix_spawnattr_setsigdefault(&at, &dfl)) != 0)
        goto out;

    pthread_mutex_lock(&spawn_lock);
    if (cloexec_pipe(out) != 0 || cloexec_pipe(err) != 0) {
        e = errno;
    } else if ((e = posix_spawn_file_actions_addopen(&fa, 0, "/dev/null", O_RDONLY, 0)) == 0 &&
               (e = posix_spawn_file_actions_adddup2(&fa, out[1], 1)) == 0 &&
               (e = posix_spawn_file_actions_adddup2(&fa, err[1], 2)) == 0) {
        e = posix_spawn(pid, argv[0], &fa, &at, argv, child_env);
    }
    pthread_mutex_unlock(&spawn_lock);
    if (e == 0) {
        *out_r = out[0];
        *err_r = err[0];
        out[0] = err[0] = -1;
        rc = 0;
    }
out:
    for (int i = 0; i < 2; i++) {
        if (out[i] >= 0) close(out[i]);
        if (err[i] >= 0) close(err[i]);
    }
    posix_spawnattr_destroy(&at);
    posix_spawn_file_actions_destroy(&fa);
    return rc == 0 ? 0 : e;
}

static void keep_tail(runcli_result *r, const char *buf, size_t n)
{
    if (n >= RUNCLI_ERR_TAIL) {
        memcpy(r->err_tail, buf + n - RUNCLI_ERR_TAIL, RUNCLI_ERR_TAIL);
        r->err_len = RUNCLI_ERR_TAIL;
    } else {
        if (r->err_len + n > RUNCLI_ERR_TAIL) {
            size_t drop = r->err_len + n - RUNCLI_ERR_TAIL;
            memmove(r->err_tail, r->err_tail + drop, r->err_len - drop);
            r->err_len -= drop;
        }
        memcpy(r->err_tail + r->err_len, buf, n);
        r->err_len += n;
    }
    r->err_tail[r->err_len] = '\0';
}

/* 1 once the child has exited (without reaping it, so its pid and process group id stay reserved
 * for the group kill below), with *code set; 0 while it runs. */
static int child_exited(pid_t pid, int *code)
{
    siginfo_t si;
    memset(&si, 0, sizeof si);
    if (waitid(P_PID, (id_t)pid, &si, WEXITED | WNOHANG | WNOWAIT) != 0 || si.si_pid != pid) return 0;
    *code = si.si_code == CLD_EXITED ? si.si_status : -si.si_status;
    return 1;
}

int runcli(char *const argv[], unsigned timeout_ms, size_t out_max, runcli_result *r)
{
    struct pollfd pfd[2];
    int fds[2] = { -1, -1 }, open_n = 2, code = 0;
    long long deadline = now_ms() + timeout_ms;
    pid_t pid;
    char ebuf[4096];

    memset(r, 0, sizeof *r);
    if (!(r->out = malloc(out_max + 1))) {
        r->status = RUNCLI_SPAWN_FAILED;
        r->err = ENOMEM;
        return -1;
    }
    r->out[0] = '\0';
    if ((r->err = spawn(argv, &pid, &fds[0], &fds[1])) != 0) {
        r->status = RUNCLI_SPAWN_FAILED;
        return -1;
    }
    r->status = RUNCLI_EXITED;

    for (;;) {
        long long left = deadline - now_ms();
        if (left <= 0) {
            r->status = RUNCLI_TIMEOUT;
            break;
        }
        if (open_n == 0) {
            /* Both pipes closed: wait (bounded) for the exit itself. */
            if (child_exited(pid, &code)) break;
            poll(NULL, 0, left < 5 ? (int)left : 5);
            continue;
        }
        int n = 0;
        for (int i = 0; i < 2; i++)
            if (fds[i] >= 0) pfd[n++] = (struct pollfd){ .fd = fds[i], .events = POLLIN };
        int pr = poll(pfd, (nfds_t)n, left > 60000 ? 60000 : (int)left);
        if (pr < 0) {
            if (errno == EINTR) continue;
            r->status = RUNCLI_IO_ERROR;
            r->err = errno;
            break;
        }
        for (int k = 0; k < n && r->status == RUNCLI_EXITED; k++) {
            if (!pfd[k].revents) continue;
            int is_out = pfd[k].fd == fds[0];
            ssize_t got = is_out ? read(pfd[k].fd, r->out + r->out_len, out_max + 1 - r->out_len)
                                 : read(pfd[k].fd, ebuf, sizeof ebuf);
            if (got < 0) {
                if (errno == EINTR || errno == EAGAIN) continue;
                r->status = RUNCLI_IO_ERROR;
                r->err = errno;
            } else if (got == 0) {
                close(pfd[k].fd);
                fds[is_out ? 0 : 1] = -1;
                open_n--;
            } else if (is_out) {
                r->out_len += (size_t)got;
                if (r->out_len > out_max) r->status = RUNCLI_TOO_LARGE;
            } else {
                keep_tail(r, ebuf, (size_t)got);
            }
        }
        if (r->status != RUNCLI_EXITED) break;
    }

    /* Kill whatever is left of the group (everything on failure; on success only stray
     * descendants, the exited leader keeps the group id reserved until it is reaped), then reap. */
    kill(-pid, SIGKILL);
    while (waitpid(pid, NULL, 0) < 0 && errno == EINTR) {
    }
    for (int i = 0; i < 2; i++)
        if (fds[i] >= 0) close(fds[i]);
    if (r->status != RUNCLI_EXITED) {
        r->out_len = 0;
        r->out[0] = '\0';
        return -1;
    }
    r->exit_code = code;
    r->out[r->out_len] = '\0';
    return 0;
}

void runcli_free(runcli_result *r)
{
    free(r->out);
    r->out = NULL;
    r->out_len = 0;
}
