/* pool_cli.c - see pool_cli.h. Linux only: fork + execve of the absolute CLI path with the
 * environment linux/server/cli.go gives okdiskctl, stdin /dev/null, its own process group and
 * PR_SET_PDEATHSIG, so a killed server takes the running CLI with it. On timeout or oversized
 * output the whole process group gets SIGKILL; the child is always reaped. */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "platform.h"
#include "pool_cli.h"

#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

static char *const child_env[] = { "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "LC_ALL=C.UTF-8", NULL };

static long long now_ms(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (long long)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

#if defined(__APPLE__)
static int spawn(char *const argv[], pid_t *pid, int *out_r, int *err_r)
{
    return nat_spawn_darwin(argv, child_env, pid, out_r, err_r);
}
#else
static int pipe_hi(int fds[2])
{
    if (nat_pipe_cloexec(fds, 0) != 0) return -1;
    for (int i = 0; i < 2; i++) {
        if (fds[i] > 2) continue;
        int d = fcntl(fds[i], F_DUPFD_CLOEXEC, 3), e = errno;
        close(fds[i]);
        fds[i] = d;
        if (d < 0) {
            if (fds[1 - i] >= 0) close(fds[1 - i]);
            fds[0] = fds[1] = -1;
            errno = e;
            return -1;
        }
    }
    return 0;
}

static const struct sigaction sa_default = { .sa_handler = SIG_DFL };

static _Noreturn void child_exec(char *const argv[], int out_w, int err_w, int errw, pid_t parent)
{
    sigset_t none;
    int nul, e;
    for (int s = 1; s < NSIG; s++) {
        struct sigaction cur;
        if (s == SIGKILL || s == SIGSTOP || sigaction(s, NULL, &cur) != 0) continue;
        int handled = (cur.sa_flags & SA_SIGINFO) || (cur.sa_handler != SIG_DFL && cur.sa_handler != SIG_IGN);
        if (handled || s == SIGPIPE || s == SIGINT || s == SIGTERM || s == SIGHUP || s == SIGCHLD)
            sigaction(s, &sa_default, NULL);
    }
    if (nat_set_pdeathsig_kill() != 0) goto fail;
    if (getppid() != parent) {
        errno = ESRCH;
        goto fail;
    }
    if (setpgid(0, 0) != 0 || dup2(out_w, 1) < 0 || dup2(err_w, 2) < 0) goto fail;
    if ((nul = open("/dev/null", O_RDONLY)) < 0) goto fail;
    if (nul != 0 && (dup2(nul, 0) < 0 || close(nul) != 0)) goto fail;
    sigemptyset(&none);
    sigprocmask(SIG_SETMASK, &none, NULL);
    execve(argv[0], argv, child_env);
fail:
    e = errno ? errno : EINVAL;
    while (write(errw, &e, sizeof e) < 0 && errno == EINTR) {
    }
    _exit(127);
}

static int spawn(char *const argv[], pid_t *pid, int *out_r, int *err_r)
{
    int out[2] = { -1, -1 }, err[2] = { -1, -1 }, ep[2] = { -1, -1 }, e = 0, ce;
    pid_t parent = getpid(), c;
    sigset_t all, old;
    if (pipe_hi(out) != 0 || pipe_hi(err) != 0 || pipe_hi(ep) != 0) {
        e = errno;
        goto out;
    }
    sigfillset(&all);
    pthread_sigmask(SIG_SETMASK, &all, &old);
    c = fork();
    if (c == 0) child_exec(argv, out[1], err[1], ep[1], parent);
    if (c < 0) e = errno;
    pthread_sigmask(SIG_SETMASK, &old, NULL);
    if (c < 0) goto out;
    close(ep[1]);
    ep[1] = -1;
    ssize_t n;
    while ((n = read(ep[0], &ce, sizeof ce)) < 0 && errno == EINTR) {
    }
    if (n != 0) {
        e = n == (ssize_t)sizeof ce ? ce : EIO;
        if (n < 0) kill(c, SIGKILL);
        while (waitpid(c, NULL, 0) < 0 && errno == EINTR) {
        }
    } else {
        *pid = c;
        *out_r = out[0];
        *err_r = err[0];
        out[0] = err[0] = -1;
    }
out:
    for (int i = 0; i < 2; i++) {
        if (out[i] >= 0) close(out[i]);
        if (err[i] >= 0) close(err[i]);
        if (ep[i] >= 0) close(ep[i]);
    }
    return e;
}
#endif

static void set_err(pcli_res *r, const char *code, const char *msg)
{
    snprintf(r->code, sizeof r->code, "%s", code);
    snprintf(r->msg, sizeof r->msg, "%s", msg);
}

/* Last stderr bytes, trimmed, made printable. */
static void stderr_tail(char *dst, size_t cap, const char *tail, size_t n)
{
    while (n && (tail[n - 1] == '\n' || tail[n - 1] == ' ' || tail[n - 1] == '\r')) n--;
    if (n > 500) {
        tail += n - 500;
        n = 500;
    }
    size_t o = 0;
    for (size_t i = 0; i < n && o + 1 < cap; i++) {
        unsigned char c = (unsigned char)tail[i];
        dst[o++] = (c < 0x20 || c >= 0x7f) ? '?' : (char)c;
    }
    dst[o] = '\0';
}

int pcli_run(const char *cli, const char *state, pcli_res *r, const char *const args[])
{
    char *argv[PCLI_MAX_ARGS + 4];
    int argc = 0, fds[2] = { -1, -1 }, open_n = 2, timed_out = 0, too_large = 0, io_err = 0, status = 0;
    pid_t pid = -1;
    char ebuf[4096], etail[4096];
    size_t etail_len = 0, cap = 65536, len = 0;
    char *out = NULL;
    long long deadline = now_ms() + (long long)pcli_timeout_for(args[0] ? args[0] : "");

    memset(r, 0, sizeof *r);
    argv[argc++] = (char *)cli;
    argv[argc++] = "--state";
    argv[argc++] = (char *)state;
    for (int i = 0; args[i]; i++) {
        if (i >= PCLI_MAX_ARGS) {
            set_err(r, "internal", "too many CLI arguments");
            return -1;
        }
        argv[argc++] = (char *)args[i];
    }
    argv[argc] = NULL;
    if (!(out = malloc(cap))) {
        set_err(r, "cli_unavailable", "out of memory");
        return -1;
    }
    int e = spawn(argv, &pid, &fds[0], &fds[1]);
    if (e) {
        free(out);
        snprintf(r->code, sizeof r->code, "cli_unavailable");
        snprintf(r->msg, sizeof r->msg, "cannot run okdiskctl: %s", strerror(e));
        return -1;
    }
    while (open_n > 0) {
        long long left = deadline - now_ms();
        if (left <= 0) {
            timed_out = 1;
            break;
        }
        struct pollfd pfd[2];
        int n = 0;
        for (int i = 0; i < 2; i++)
            if (fds[i] >= 0) pfd[n++] = (struct pollfd){ .fd = fds[i], .events = POLLIN };
        int pr = poll(pfd, (nfds_t)n, left > 60000 ? 60000 : (int)left);
        if (pr < 0) {
            if (errno == EINTR) continue;
            io_err = errno;
            break;
        }
        for (int k = 0; k < n; k++) {
            if (!pfd[k].revents) continue;
            int is_out = pfd[k].fd == fds[0];
            ssize_t got;
            if (is_out) {
                if (len + 4096 > cap) {
                    size_t nc = cap * 2;
                    char *np = nc <= PCLI_OUT_MAX + 4096 ? realloc(out, nc) : NULL;
                    if (!np) {
                        too_large = 1;
                        break;
                    }
                    out = np;
                    cap = nc;
                }
                got = read(pfd[k].fd, out + len, cap - len - 1);
            } else {
                got = read(pfd[k].fd, ebuf, sizeof ebuf);
            }
            if (got < 0) {
                if (errno == EINTR || errno == EAGAIN) continue;
                io_err = errno;
                break;
            }
            if (got == 0) {
                close(pfd[k].fd);
                fds[is_out ? 0 : 1] = -1;
                open_n--;
            } else if (is_out) {
                len += (size_t)got;
                if (len > PCLI_OUT_MAX) too_large = 1;
            } else {
                size_t g = (size_t)got;
                if (g >= sizeof etail) {
                    memcpy(etail, ebuf + g - sizeof etail, sizeof etail);
                    etail_len = sizeof etail;
                } else {
                    if (etail_len + g > sizeof etail) {
                        size_t drop = etail_len + g - sizeof etail;
                        memmove(etail, etail + drop, etail_len - drop);
                        etail_len -= drop;
                    }
                    memcpy(etail + etail_len, ebuf, g);
                    etail_len += g;
                }
            }
        }
        if (too_large || io_err) break;
    }
    /* Wait for the exit within the deadline, then kill whatever is left of the group. */
    if (!timed_out && !too_large && !io_err) {
        for (;;) {
            pid_t w = waitpid(pid, &status, WNOHANG);
            if (w == pid) {
                pid = -1;
                break;
            }
            if (w < 0 && errno != EINTR) {
                io_err = errno;
                break;
            }
            if (now_ms() >= deadline) {
                timed_out = 1;
                break;
            }
            struct timespec ts = { 0, 200000 };
            nanosleep(&ts, NULL);
        }
    }
    if (pid > 0) {
        kill(-pid, SIGKILL);
        while (waitpid(pid, &status, 0) < 0 && errno == EINTR) {
        }
    }
    for (int i = 0; i < 2; i++)
        if (fds[i] >= 0) close(fds[i]);
    if (timed_out || too_large || io_err) {
        free(out);
        if (timed_out) set_err(r, "timeout", "okdiskctl did not answer in time");
        else if (too_large) set_err(r, "cli_output_too_large", "okdiskctl printed more than the limit");
        else set_err(r, "cli_unavailable", "reading the output of okdiskctl failed");
        return -1;
    }
    r->exit_code = WIFEXITED(status) ? WEXITSTATUS(status) : WIFSIGNALED(status) ? -WTERMSIG(status) : -1;
    out[len] = '\0';
    char perr_buf[128];
    pj_val *doc = pj_parse(out, len, perr_buf, sizeof perr_buf);
    free(out);
    if (doc && doc->t != PJ_OBJ) {
        pj_free(doc);
        doc = NULL;
    }
    r->doc = doc;
    if (doc && pj_true(pj_get(doc, "ok"))) {
        r->ok = 1;
        return 0;
    }
    const char *code = doc ? pj_str(pj_get(doc, "error")) : NULL;
    if (code && *code) {
        const char *msg = pj_str(pj_get(doc, "message"));
        set_err(r, code, msg && *msg ? msg : code);
        return -1;
    }
    if (r->exit_code != 0) {
        char tail[512];
        stderr_tail(tail, sizeof tail, etail, etail_len);
        snprintf(r->code, sizeof r->code, "cli_failed");
        snprintf(r->msg, sizeof r->msg, "okdiskctl exited with status %d: %s", r->exit_code, tail);
        return -1;
    }
    set_err(r, "cli_bad_output", "okdiskctl did not print a JSON result");
    return -1;
}

void pcli_free(pcli_res *r)
{
    pj_free(r->doc);
    r->doc = NULL;
}

unsigned pcli_timeout_for(const char *cmd)
{
    static const char *const data[] = { "get", "get-range", "put", "put-if-absent", "create-with-attrs", "write-at",
                                        "write-at-if-generation", "resize", "repair", "rebalance", NULL };
    for (int i = 0; data[i]; i++)
        if (!strcmp(data[i], cmd)) return PCLI_DATA_TIMEOUT_MS;
    return PCLI_TIMEOUT_MS;
}

int pcli_is_write(const char *cmd)
{
    static const char *const ro[] = { "status", "insights", "list", "browse", "get", "get-range", "preflight",
                                      "capacity", "check", "trash-list", "trash-browse", NULL };
    for (int i = 0; ro[i]; i++)
        if (!strcmp(ro[i], cmd)) return 0;
    return 1;
}
