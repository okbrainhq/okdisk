/* native/platform.h - small OS portability helpers (Linux and macOS).
 *
 * Keeps Linux syscalls and behavior unchanged (pipe2, getrandom, renameat2, /proc/self/exe,
 * PR_SET_PDEATHSIG, pidfd_open) while providing equivalent macOS/POSIX implementations. */
#ifndef OKDISK_NATIVE_PLATFORM_H
#define OKDISK_NATIVE_PLATFORM_H

#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stddef.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/types.h>
#include <unistd.h>

#if defined(__linux__)
#include <sys/prctl.h>
#include <sys/random.h>
#include <sys/syscall.h>
#elif defined(__APPLE__)
#include <mach-o/dyld.h>
#include <spawn.h>
#endif

static inline int nat_pipe_cloexec(int fds[2], int nonblock)
{
#if defined(__linux__)
    return pipe2(fds, O_CLOEXEC | (nonblock ? O_NONBLOCK : 0));
#else
    /* Note: on macOS all child launches go through nat_spawn_darwin() with
     * POSIX_SPAWN_CLOEXEC_DEFAULT, so no FD can leak across exec even concurrently
     * with non-atomic pipe()+fcntl(). Setting FD_CLOEXEC here is defense in depth. */
    if (pipe(fds) != 0) return -1;
    for (int i = 0; i < 2; i++) {
        int fl = fcntl(fds[i], F_GETFD, 0);
        if (fl < 0 || fcntl(fds[i], F_SETFD, fl | FD_CLOEXEC) != 0) goto fail;
        if (nonblock) {
            fl = fcntl(fds[i], F_GETFL, 0);
            if (fl < 0 || fcntl(fds[i], F_SETFL, fl | O_NONBLOCK) != 0) goto fail;
        }
    }
    return 0;
fail: {
        int e = errno;
        close(fds[0]);
        close(fds[1]);
        fds[0] = fds[1] = -1;
        errno = e;
        return -1;
    }
#endif
}

#if defined(__APPLE__)
static inline int nat_pipe_hi(int fds[2])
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

/* macOS atomic child spawn via posix_spawn(2):
 * - POSIX_SPAWN_CLOEXEC_DEFAULT atomically closes every FD in the child except stdin/stdout/stderr
 *   explicitly wired by file_actions, preventing concurrent pipe()/socketpair()/dup() FDs from
 *   ever leaking across exec, and eliminates the exec-error pipe entirely (posix_spawn returns
 *   errno directly).
 * - POSIX_SPAWN_SETPGROUP (pgroup 0) places the child in its own process group (matches setpgid).
 * - POSIX_SPAWN_SETSIGDEF + POSIX_SPAWN_SETSIGMASK match Linux child_exec signal handling.
 * Returns 0 on success (setting *pid, *out_r, *err_r), or a positive errno on failure. */
static inline int nat_spawn_darwin(char *const argv[], char *const envp[], pid_t *pid, int *out_r, int *err_r)
{
    int out[2] = { -1, -1 }, err[2] = { -1, -1 };
    int e = 0, fa_init = 0, attr_init = 0;
    posix_spawn_file_actions_t fa;
    posix_spawnattr_t attr;
    sigset_t defs, none;
    pid_t c = -1;

    if (nat_pipe_hi(out) != 0 || nat_pipe_hi(err) != 0) {
        e = errno ? errno : EIO;
        goto out;
    }
    if ((e = posix_spawn_file_actions_init(&fa)) != 0) goto out;
    fa_init = 1;
    if ((e = posix_spawnattr_init(&attr)) != 0) goto out;
    attr_init = 1;

    sigemptyset(&defs);
    for (int s = 1; s < NSIG; s++) {
        struct sigaction cur;
        if (s == SIGKILL || s == SIGSTOP || sigaction(s, NULL, &cur) != 0) continue;
        int handled = (cur.sa_flags & SA_SIGINFO) || (cur.sa_handler != SIG_DFL && cur.sa_handler != SIG_IGN);
        if (handled || s == SIGPIPE || s == SIGINT || s == SIGTERM || s == SIGHUP || s == SIGCHLD)
            sigaddset(&defs, s);
    }
    sigemptyset(&none);

    if ((e = posix_spawnattr_setsigdefault(&attr, &defs)) != 0) goto out;
    if ((e = posix_spawnattr_setsigmask(&attr, &none)) != 0) goto out;
    if ((e = posix_spawnattr_setpgroup(&attr, 0)) != 0) goto out;
    if ((e = posix_spawnattr_setflags(
             &attr, (short)(POSIX_SPAWN_SETSIGDEF | POSIX_SPAWN_SETSIGMASK | POSIX_SPAWN_SETPGROUP |
                            POSIX_SPAWN_CLOEXEC_DEFAULT))) != 0)
        goto out;
    if ((e = posix_spawn_file_actions_addopen(&fa, STDIN_FILENO, "/dev/null", O_RDONLY, 0)) != 0) goto out;
    if ((e = posix_spawn_file_actions_adddup2(&fa, out[1], STDOUT_FILENO)) != 0) goto out;
    if ((e = posix_spawn_file_actions_adddup2(&fa, err[1], STDERR_FILENO)) != 0) goto out;

    e = posix_spawn(&c, argv[0], &fa, &attr, argv, envp);
    if (e == 0) {
        *pid = c;
        *out_r = out[0];
        *err_r = err[0];
        out[0] = err[0] = -1;
    }
out:
    if (attr_init) posix_spawnattr_destroy(&attr);
    if (fa_init) posix_spawn_file_actions_destroy(&fa);
    for (int i = 0; i < 2; i++) {
        if (out[i] >= 0) close(out[i]);
        if (err[i] >= 0) close(err[i]);
    }
    return e;
}
#endif

static inline int nat_random_bytes(void *buf, size_t n)
{
#if defined(__linux__)
    size_t got = 0;
    while (got < n) {
        ssize_t r = getrandom((char *)buf + got, n - got, 0);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) return -1;
        got += (size_t)r;
    }
    return 0;
#elif defined(__APPLE__)
    if (n > 0) arc4random_buf(buf, n);
    return 0;
#else
    size_t got = 0;
    while (got < n) {
        size_t chunk = n - got > 256 ? 256 : n - got;
        if (getentropy((char *)buf + got, chunk) != 0) return -1;
        got += chunk;
    }
    return 0;
#endif
}

static inline int nat_rename_noreplace(int olddirfd, const char *oldpath, int newdirfd, const char *newpath)
{
#if defined(__linux__)
    return renameat2(olddirfd, oldpath, newdirfd, newpath, RENAME_NOREPLACE);
#elif defined(__APPLE__)
    return renameatx_np(olddirfd, oldpath, newdirfd, newpath, RENAME_EXCL);
#else
    (void)olddirfd;
    (void)oldpath;
    (void)newdirfd;
    (void)newpath;
    errno = ENOSYS;
    return -1;
#endif
}

static inline char *nat_self_exe_realpath(void)
{
#if defined(__linux__)
    return realpath("/proc/self/exe", NULL);
#elif defined(__APPLE__)
    uint32_t sz = 0;
    (void)_NSGetExecutablePath(NULL, &sz);
    if (sz == 0) return NULL;
    char *buf = malloc(sz);
    if (!buf) return NULL;
    if (_NSGetExecutablePath(buf, &sz) != 0) {
        free(buf);
        return NULL;
    }
    char *real = realpath(buf, NULL);
    free(buf);
    return real;
#else
    return NULL;
#endif
}

static inline int nat_set_pdeathsig_kill(void)
{
#if defined(__linux__)
    return prctl(PR_SET_PDEATHSIG, SIGKILL);
#else
    /* macOS has no kernel PR_SET_PDEATHSIG; child still checks getppid() before execve,
     * and normal cancel/timeout/shutdown signals kill the child's process group. */
    return 0;
#endif
}

static inline int nat_pidfd_open(pid_t pid)
{
#if defined(__linux__) && defined(SYS_pidfd_open)
    return (int)syscall(SYS_pidfd_open, pid, 0);
#else
    (void)pid;
    errno = ENOSYS;
    return -1;
#endif
}

#endif
