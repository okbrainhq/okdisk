/* Scratch acceptance worker. Use the SDK's copyfile flags and capture the callback errno. */
#include <copyfile.h>
#include <errno.h>
#include <stdio.h>
#include <string.h>

static const char *operation(int what)
{
    switch (what) {
    case COPYFILE_RECURSE_FILE: return "file";
    case COPYFILE_RECURSE_DIR: return "directory";
    case COPYFILE_RECURSE_DIR_CLEANUP: return "directory metadata/finalize";
    case COPYFILE_COPY_DATA: return "data";
    case COPYFILE_COPY_XATTR: return "extended attributes";
    default: return "unknown";
    }
}

static const char *path(const char *value)
{
    return value ? value : "(not reported)";
}

static int status(int what, int stage, copyfile_state_t state,
                  const char *src, const char *dst, void *context)
{
    int error = errno;
    (void)state;
    (void)context;
    if (stage == COPYFILE_START)
        fprintf(stderr, "copyfile start [%s] %s -> %s\n", operation(what), path(src), path(dst));
    if (stage == COPYFILE_ERR) {
        fprintf(stderr, "copyfile first error [%s] %s -> %s: errno=%d (%s)\n",
                operation(what), path(src), path(dst), error, error ? strerror(error) : "not reported");
        errno = error;
        return COPYFILE_QUIT;
    }
    errno = error;
    return COPYFILE_CONTINUE;
}

int main(int argc, char **argv)
{
    if (argc != 4 || (strcmp(argv[1], "data") && strcmp(argv[1], "preserve"))) {
        fprintf(stderr, "usage: copyfile-worker data|preserve source-directory new-destination\n");
        return 2;
    }
    copyfile_state_t state = copyfile_state_alloc();
    if (!state || copyfile_state_set(state, COPYFILE_STATE_STATUS_CB, status) < 0) {
        perror("copyfile callback setup");
        if (state) copyfile_state_free(state);
        return 1;
    }
    copyfile_flags_t flags = COPYFILE_RECURSIVE | COPYFILE_EXCL | COPYFILE_NOFOLLOW;
    flags |= !strcmp(argv[1], "data") ? COPYFILE_DATA : COPYFILE_ALL;
    errno = 0;
    int result = copyfile(argv[2], argv[3], state, flags);
    int error = errno;
    copyfile_state_free(state);
    if (result != 0) {
        fprintf(stderr, "copyfile (%s) %s -> %s: errno=%d (%s)\n", argv[1], argv[2], argv[3],
                error, error ? strerror(error) : "not reported");
        return 1;
    }
    return 0;
}
