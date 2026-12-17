/* native/existing.c - existing-Go mode: okdiskd's command line, layout checks and service lock.
 * See existing.h and native/EXISTING.md. Linux only.
 *
 * Order (nothing is written until existing_prepare): flags -> state and service directory
 * (canonical, owned, not overlapping, the okdiskd marker, only names okdiskd itself keeps there) ->
 * flock of DIR/service.lock (okdiskd's own lock, never created here) -> service.json, jobs.json and
 * the pool files read and checked -> the catalog through okdiskctl status (every store validated)
 * -> existing_prepare: DIR/candidates, DIR/tmp (when missing) and DIR/tmp/run.XXXXXX. */
#include "existing.h"
#include "platform.h"

#include <ctype.h>
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <math.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <unistd.h>

#define SERVICE_MARKER_LINE "okdiskd service directory\n" /* what okdiskd writes (app.go) */
#define CONFIG_FILE_MAX ((size_t)1 << 20)
#define JOBS_FILE_MAX ((size_t)256 << 20) /* admin.c ignores a larger file: refused here */
#define POOL_FILE_MAX ((size_t)64 << 20)
#define RESERVED_PREFIX ".okdisk-pool/"
#define CLI_SYNC_MAX_MS 55000 /* main.c: handler CLI calls stay within OkCore's 60 s timeout */

static int fail(char *why, size_t cap, const char *fmt, const char *a1, const char *a2)
{
    snprintf(why, cap, fmt, a1 ? a1 : "", a2 ? a2 : "");
    return -1;
}

/* ---- flags (Go's flag package) --------------------------------------------------------------- */

int existing_requested(int argc, char **argv)
{
    return argc >= 2 && (!strcmp(argv[1], "--existing") || !strcmp(argv[1], "-existing"));
}

int existing_compat_requested(int argc, char **argv)
{
    if (argc < 2 || existing_requested(argc, argv)) return 0;
    for (int i = 1; i < argc; i++)
        if (!strcmp(argv[i], "--fixture")) return 0;
    return 1;
}

static void existing_usage(FILE *f, int compat)
{
    if (compat)
        fprintf(f,
                "usage: okdisk-native --state STATE [okdiskd flags]            (okdiskd's command line)\n"
                "       okdisk-native --existing --state STATE [okdiskd flags] (never creates anything)\n"
                "       okdisk-native --fixture ROOT --cli CLI [...]           (pilot fixture, README.md)\n"
                "  Serves okdiskd's admin site on 127.0.0.1 (native/EXISTING.md). Without --existing a\n"
                "  missing state or service directory (its parent must exist) or an empty service\n"
                "  directory gets okdiskd's fresh layout. okdiskd's flags (-f, --f, -f=v, --f=v, -f v):\n"
                "  --state DIR            okdiskd core state directory (required)\n"
                "  --service-dir DIR      okdiskd service directory (default: <state>.service)\n");
    else
        fprintf(f,
                "usage: okdisk-native --existing --state STATE [okdiskd flags]\n"
                "  Serves the admin site of an existing okdiskd state and service directory on\n"
                "  127.0.0.1 (native/EXISTING.md). okdiskd's flags (-f, --f, -f=v, --f=v, -f v):\n"
                "  --state DIR            okdiskd core state directory (required, must exist)\n"
                "  --service-dir DIR      okdiskd service directory (default: <state>.service; must exist)\n");
    fprintf(f,
            "  --cli PATH             okdiskctl (default: okdiskctl next to this binary)\n"
            "  --admin-port N         loopback port of the admin site, 0..65535 (default 8770)\n"
            "  --cli-timeout S        per-CLI-command timeout in seconds (default 600; calls made\n"
            "                         while answering a request are capped at 55 s)\n"
            "  --maint-timeout S      maintenance job timeout in seconds (default 0: none)\n"
            "  --shutdown-grace S     seconds to wait for a running job at shutdown (default 30)\n"
            "  --max-transfers N      concurrent file transfers (default 8)\n"
            "  --max-temp-bytes N     staging budget and share per-file cap in bytes (default 8 GiB)\n"
            "  --disk-reserve N       minimum free bytes kept on staging filesystem (default 256 MiB)\n"
            "  --print-login-url      obsolete no-op, as okdiskd\n"
            "  --log-level L          accepted and ignored, as okdiskd\n");
}

/* strconv.ParseBool */
static int parse_bool(const char *s, int *out)
{
    static const char *const t[] = { "1", "t", "T", "TRUE", "true", "True" };
    static const char *const f[] = { "0", "f", "F", "FALSE", "false", "False" };
    for (size_t i = 0; i < 6; i++) {
        if (!strcmp(s, t[i])) return *out = 1, 0;
        if (!strcmp(s, f[i])) return *out = 0, 0;
    }
    return -1;
}

/* strconv.ParseInt(s, 0, 64), without '_' separators. */
static int parse_int(const char *s, long long *out)
{
    char *end;
    if (!*s || isspace((unsigned char)*s)) return -1;
    errno = 0;
    long long v = strtoll(s, &end, 0);
    if (errno || *end) return -1;
    *out = v;
    return 0;
}

static int parse_float(const char *s, double *out)
{
    char *end;
    if (!*s || isspace((unsigned char)*s)) return -1;
    errno = 0;
    double v = strtod(s, &end);
    if (errno || *end || !isfinite(v)) return -1;
    *out = v;
    return 0;
}

/* filepath.Clean of a non-empty path into out: one separator, no "." element, an inner ".."
 * removes the element before it, ".." at the start of a rooted path is dropped. */
static int go_clean(const char *p, char *out, size_t cap)
{
    size_t n = strlen(p), o = 0, depth = 0; /* depth: elements in out that a ".." may remove */
    int rooted = p[0] == '/';
    if (!n || n >= cap) return -1;
    if (rooted) out[o++] = '/';
    for (size_t i = 0; i < n;) {
        while (i < n && p[i] == '/') i++;
        size_t s = i;
        while (i < n && p[i] != '/') i++;
        size_t len = i - s;
        if (!len || (len == 1 && p[s] == '.')) continue;
        if (len == 2 && p[s] == '.' && p[s + 1] == '.') {
            if (depth) { /* drop the last element (and its separator) */
                while (o > (size_t)rooted && out[o - 1] != '/') o--;
                if (o > (size_t)rooted) o--;
                depth--;
                continue;
            }
            if (rooted) continue;
            if (o) out[o++] = '/';
            out[o++] = '.', out[o++] = '.';
            continue;
        }
        if (o > (size_t)rooted) out[o++] = '/';
        memcpy(out + o, p + s, len);
        o += len;
        depth++;
    }
    if (!o) out[o++] = '.';
    out[o] = '\0';
    return 0;
}

static int set_str(char *dst, size_t cap, const char *v)
{
    if (strlen(v) >= cap) return -1;
    memcpy(dst, v, strlen(v) + 1);
    return 0;
}

/* The okdiskctl okdiskd would pick: --cli, else okdiskctl next to the real executable, else
 * build/okdiskctl (relative to the working directory). Made absolute and canonical here. */
static int resolve_cli(const char *arg, char *out, size_t cap)
{
    char buf[PATH_MAX];
    struct stat st;
    const char *pick = arg;
    if (!pick || !*pick) {
        char *exe = nat_self_exe_realpath();
        pick = "build/okdiskctl";
        if (exe) {
            char *slash = strrchr(exe, '/');
            if (slash && (size_t)(slash - exe) + sizeof "/okdiskctl" <= sizeof buf) {
                memcpy(buf, exe, (size_t)(slash - exe));
                memcpy(buf + (slash - exe), "/okdiskctl", sizeof "/okdiskctl");
                if (stat(buf, &st) == 0 && S_ISREG(st.st_mode)) pick = buf;
            }
            free(exe);
        }
    }
    char *real = realpath(pick, NULL);
    if (!real) return -1;
    int ok = strlen(real) < cap && stat(real, &st) == 0 && S_ISREG(st.st_mode) && access(real, X_OK) == 0;
    if (ok) memcpy(out, real, strlen(real) + 1);
    free(real);
    return ok ? 0 : -1;
}

/* realpath of p into out (c->compat: or, when only the last element is missing, the realpath of
 * its existing parent directory plus that element; *missing = 1). 0, or -1 with errno. */
static int resolve_dir(const char *p, int compat, char *out, size_t cap, int *missing)
{
    char clean[PATH_MAX], parent[PATH_MAX];
    struct stat st;
    *missing = 0;
    char *r = realpath(p, NULL);
    if (r) {
        int ok = strlen(r) < cap;
        if (ok) memcpy(out, r, strlen(r) + 1);
        free(r);
        return ok ? 0 : (errno = ENAMETOOLONG, -1);
    }
    if (!compat || errno != ENOENT) return -1;
    if (go_clean(p, clean, sizeof clean) != 0) return errno = ENAMETOOLONG, -1;
    char *slash = strrchr(clean, '/');
    const char *base = slash ? slash + 1 : clean;
    if (!*base || !strcmp(base, ".") || !strcmp(base, "..")) return errno = EINVAL, -1;
    if (!slash) snprintf(parent, sizeof parent, ".");
    else if (slash == clean) snprintf(parent, sizeof parent, "/");
    else snprintf(parent, sizeof parent, "%.*s", (int)(slash - clean), clean);
    if (!(r = realpath(parent, NULL))) return -1; /* only the last element may be missing */
    int ok = stat(r, &st) == 0 && S_ISDIR(st.st_mode) &&
             snprintf(out, cap, "%s/%s", strcmp(r, "/") ? r : "", base) < (int)cap;
    free(r);
    if (!ok) return errno = ENOTDIR, -1;
    if (lstat(out, &st) == 0 || errno != ENOENT) return errno = ELOOP, -1; /* e.g. a dangling symlink */
    *missing = 1;
    return 0;
}

static int parse_flags(int argc, char **argv, int first, int compat, existing_cfg *c)
{
    const char *state = NULL, *service = NULL, *cli = NULL;
    memset(c, 0, sizeof *c);
    c->compat = compat;
    c->admin_port = EXISTING_ADMIN_PORT_DEFAULT;
    c->cli_timeout_s = 600.0;
    c->shutdown_grace_s = 30.0;
    c->max_transfers = 8;
    c->max_temp_bytes = 8LL << 30;
    c->disk_reserve = 256LL << 20;
    snprintf(c->log_level, sizeof c->log_level, "INFO");
    for (int i = first; i < argc; i++) {
        const char *arg = argv[i];
        if (!strcmp(arg, "--") && i + 1 == argc) break;
        if (arg[0] != '-' || !arg[1]) {
            fprintf(stderr, "okdisk-native: unexpected argument %s (okdiskd takes flags only)\n", arg);
            return 2;
        }
        const char *name = arg + 1 + (arg[1] == '-');
        if (!*name || *name == '-' || *name == '=') {
            fprintf(stderr, "okdisk-native: bad flag syntax: %s\n", arg);
            return 2;
        }
        char key[64];
        const char *eq = strchr(name, '='), *val = eq ? eq + 1 : NULL;
        size_t kl = eq ? (size_t)(eq - name) : strlen(name);
        if (kl >= sizeof key) kl = sizeof key - 1;
        memcpy(key, name, kl);
        key[kl] = '\0';
        if (!strcmp(key, "h") || !strcmp(key, "help")) {
            existing_usage(stderr, compat);
            return 1;
        }
        if (!strcmp(key, "print-login-url")) {
            if (val && parse_bool(val, &c->print_login_url) != 0) {
                fprintf(stderr, "okdisk-native: invalid boolean value \"%s\" for -%s\n", val, key);
                return 2;
            }
            if (!val) c->print_login_url = 1;
            continue;
        }
        static const char *const known[] = { "state", "cli", "service-dir", "admin-port", "cli-timeout",
                                             "maint-timeout", "max-transfers", "max-temp-bytes",
                                             "disk-reserve", "shutdown-grace", "log-level" };
        size_t k = 0;
        while (k < sizeof known / sizeof known[0] && strcmp(key, known[k])) k++;
        if (k == sizeof known / sizeof known[0]) {
            fprintf(stderr, "okdisk-native: flag provided but not defined: -%s\n", key);
            existing_usage(stderr, compat);
            return 2;
        }
        if (!val) {
            if (i + 1 >= argc) {
                fprintf(stderr, "okdisk-native: flag needs an argument: -%s\n", key);
                return 2;
            }
            val = argv[++i];
        }
        int bad = 0;
        switch (k) {
        case 0: state = val; break;
        case 1: cli = val; break;
        case 2: service = val; break;
        case 3: bad = parse_int(val, &c->admin_port); break;
        case 4: bad = parse_float(val, &c->cli_timeout_s); break;
        case 5: bad = parse_float(val, &c->maint_timeout_s); break;
        case 6: bad = parse_int(val, &c->max_transfers); break;
        case 7: bad = parse_int(val, &c->max_temp_bytes); break;
        case 8: bad = parse_int(val, &c->disk_reserve); break;
        case 9: bad = parse_float(val, &c->shutdown_grace_s); break;
        default: bad = set_str(c->log_level, sizeof c->log_level, val); break;
        }
        if (bad) {
            fprintf(stderr, "okdisk-native: invalid value \"%s\" for flag -%s\n", val, key);
            return 2;
        }
    }
    /* okdiskd's own checks and defaults */
    if (!state || !*state) {
        fprintf(stderr, "okdisk-native: --state is required\n");
        return 2;
    }
    if (c->admin_port < 0 || c->admin_port > 65535) {
        fprintf(stderr, "okdisk-native: --admin-port must be 0-65535\n");
        return 2;
    }
    if (c->cli_timeout_s <= 0) c->cli_timeout_s = 600.0; /* NewCli */
    if (c->maint_timeout_s < 0) c->maint_timeout_s = 0;
    if (c->shutdown_grace_s < 0) c->shutdown_grace_s = 0;
    if (c->max_transfers <= 0) c->max_transfers = 8;   /* NewService */
    if (c->max_temp_bytes <= 0) c->max_temp_bytes = 8LL << 30;
    if (c->disk_reserve < 0) c->disk_reserve = 0;
    if (c->maint_timeout_s > 86400.0 || c->shutdown_grace_s > 600.0) {
        fprintf(stderr, "okdisk-native: --maint-timeout is limited to 86400 s and --shutdown-grace to 600 s here\n");
        return 2;
    }
    if (c->print_login_url)
        fprintf(stderr, "okdisk-native: WARNING --print-login-url is obsolete (login was removed); ignoring\n");

    /* Paths: --state must exist (okdiskd resolves symlinks: so does this); the service directory
     * defaults to Clean(--state) + ".service", as okdiskd, and must exist too. Without --existing
     * either may be missing below an existing parent directory (existing_init creates it). */
    if (resolve_dir(state, compat, c->state, sizeof c->state, &c->state_missing) != 0) {
        fprintf(stderr, "okdisk-native: refusing --state %s: %s%s\n", state, strerror(errno),
                compat ? " (only its last element may be missing)" : "");
        return 2;
    }
    char svc[PATH_MAX];
    if (service && *service) {
        if (set_str(svc, sizeof svc, service) != 0) svc[0] = '\0';
    } else if (go_clean(state, svc, sizeof svc - 16) == 0) {
        strcat(svc, ".service");
    } else {
        svc[0] = '\0';
    }
    if (!svc[0] || resolve_dir(svc, compat, c->service, sizeof c->service, &c->service_missing) != 0) {
        int e = svc[0] ? errno : ENAMETOOLONG;
        if (compat)
            fprintf(stderr, "okdisk-native: refusing --service-dir %s: %s (only its last element may be missing)\n",
                    svc[0] ? svc : "(too long)", strerror(e));
        else
            fprintf(stderr,
                    "okdisk-native: refusing --service-dir %s: %s (this mode only opens a service directory okdiskd "
                    "already made; it creates none)\n",
                    svc[0] ? svc : "(too long)", strerror(e));
        return 2;
    }
    if (resolve_cli(cli, c->cli, sizeof c->cli) != 0) {
        fprintf(stderr, "okdisk-native: okdiskctl not found or not executable at %s (pass --cli)\n",
                cli && *cli ? cli : "the default locations");
        return 2;
    }
    return 0;
}

int existing_parse(int argc, char **argv, existing_cfg *c)
{
    return parse_flags(argc, argv, 2, 0, c);
}

int existing_parse_compat(int argc, char **argv, existing_cfg *c)
{
    return parse_flags(argc, argv, 1, 1, c);
}

/* ---- layout ---------------------------------------------------------------------------------- */

int existing_overlap(const char *a, const char *b)
{
    size_t la = strlen(a), lb = strlen(b);
    if (!strcmp(a, b)) return 1;
    if (la < lb && !strncmp(b, a, la) && (b[la] == '/' || (la == 1 && a[0] == '/'))) return 1;
    if (lb < la && !strncmp(a, b, lb) && (a[lb] == '/' || (lb == 1 && b[0] == '/'))) return 1;
    return 0;
}

/* Read a whole regular file opened without following a symlink and owned by this user. NULL
 * with why set when it is not one, too large or unreadable; *len gets the size. */
static char *read_file(const char *dir, const char *name, size_t max, size_t *len, char *why, size_t cap)
{
    char p[PATH_MAX];
    struct stat st;
    if (snprintf(p, sizeof p, "%s/%s", dir, name) >= (int)sizeof p) return fail(why, cap, "path too long: %s/%s", dir, name), NULL;
    int fd = open(p, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC | O_NOCTTY);
    if (fd < 0) return fail(why, cap, "cannot open %s: %s", p, strerror(errno)), NULL;
    char *buf = NULL;
    if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) || st.st_uid != geteuid()) {
        fail(why, cap, "%s is not a regular file owned by this user", p, NULL);
    } else if ((size_t)st.st_size > max) {
        fail(why, cap, "%s is larger than this daemon reads", p, NULL);
    } else if ((buf = malloc((size_t)st.st_size + 1))) {
        size_t got = 0;
        while (got < (size_t)st.st_size) {
            ssize_t r = read(fd, buf + got, (size_t)st.st_size - got);
            if (r < 0 && errno == EINTR) continue;
            if (r <= 0) break;
            got += (size_t)r;
        }
        if (got != (size_t)st.st_size) {
            free(buf);
            buf = NULL;
            fail(why, cap, "cannot read %s", p, NULL);
        } else {
            buf[got] = '\0';
            *len = got;
        }
    }
    close(fd);
    return buf;
}

static app_jv *parse_file(const char *dir, const char *name, size_t max, char *why, size_t cap)
{
    size_t len = 0;
    char *buf = read_file(dir, name, max, &len, why, cap);
    if (!buf) return NULL;
    app_jv *doc = app_json_parse_all(buf, len);
    free(buf);
    if (!doc) fail(why, cap, "%s/%s is not valid JSON (left untouched)", dir, name);
    return doc;
}

static int is_hex_lower(const char *s, size_t n)
{
    for (size_t i = 0; i < n; i++)
        if (!((s[i] >= '0' && s[i] <= '9') || (s[i] >= 'a' && s[i] <= 'f'))) return 0;
    return 1;
}

/* The names okdiskd keeps in its service directory (app.go, config.go, jobs.go, linux/pool), plus
 * AtomicWrite's leftover ".tmp-*" files. Anything else is a layout this daemon does not know. */
static int scan_service_dir(existing_cfg *c, char *why, size_t cap)
{
    static const struct { const char *name; int dir; } known[] = {
        { EXISTING_SERVICE_MARKER, 0 }, { "service.lock", 0 }, { "service.json", 0 }, { "jobs.json", 0 },
        { "pools.json", 0 },            { "pool-ops.json", 0 }, { "pool-bin.json", 0 }, { "pool-lost", 1 },
        { "candidates", 1 },            { "tmp", 1 },
    };
    DIR *d = opendir(c->service);
    if (!d) return fail(why, cap, "cannot list the service directory %s: %s", c->service, strerror(errno));
    int rc = 0;
    struct dirent *e;
    while (!rc && (e = readdir(d))) {
        const char *n = e->d_name;
        if (!strcmp(n, ".") || !strcmp(n, "..")) continue;
        char p[PATH_MAX];
        struct stat st;
        if (snprintf(p, sizeof p, "%s/%s", c->service, n) >= (int)sizeof p || lstat(p, &st) != 0) {
            rc = fail(why, cap, "cannot inspect %s/%s", c->service, n);
            break;
        }
        if (!strcmp(n, "admin.token")) {
            rc = fail(why, cap,
                      "%s holds admin.token from an earlier okdiskd: okdiskd would migrate this directory "
                      "(rewrite service.json, remove the token); start okdiskd once, then this daemon",
                      c->service, NULL);
            break;
        }
        if ((!strncmp(n, ".tmp-", 5) || !strcmp(n, "jobs.json.tmp")) &&
            S_ISREG(st.st_mode) && st.st_uid == geteuid())
            continue;
        size_t k = 0;
        while (k < sizeof known / sizeof known[0] && strcmp(n, known[k].name)) k++;
        if (k == sizeof known / sizeof known[0]) {
            rc = fail(why, cap, "the service directory holds %s, which okdiskd does not keep there: unsupported layout", p, NULL);
        } else if (st.st_uid != geteuid() || (known[k].dir ? !S_ISDIR(st.st_mode) : !S_ISREG(st.st_mode))) {
            rc = fail(why, cap, "%s is not a %s owned by this user (a symlink is refused)", p,
                      known[k].dir ? "directory" : "regular file");
        } else if (!strcmp(n, "jobs.json")) {
            c->has_jobs = 1;
        } else if (!strcmp(n, "pools.json")) {
            c->has_registry = 1;
        } else if (!strcmp(n, "pool-ops.json")) {
            c->has_journal = 1;
        }
    }
    closedir(d);
    return rc;
}

static void copy_jstr(char *dst, size_t cap, const app_jv *v)
{
    if (v && v->type == 's') snprintf(dst, cap, "%s", v->str);
}

/* service.json as config.go load() reads it; refused where okdiskd would rewrite the file
 * (migrate: no current version 2 or user_tokens present; dropTLS: tls_cert/tls_key). */
static int load_config(existing_cfg *c, char *why, size_t cap)
{
    existing_listener *u = &c->user;
    existing_share *s = &c->share;
    long long n;
    u->enabled = 0, snprintf(u->host, sizeof u->host, "127.0.0.1"), u->port = 8771, u->max_upload_bytes = 1LL << 30;
    s->enabled = 0, snprintf(s->host, sizeof s->host, "127.0.0.1"), s->port = 8773, s->writable = 0;
    snprintf(s->backend, sizeof s->backend, "native");
    char p[PATH_MAX];
    struct stat st;
    snprintf(p, sizeof p, "%s/service.json", c->service);
    if (lstat(p, &st) != 0 && errno == ENOENT) return 0; /* defaults (no admin.token: scanned) */
    app_jv *doc = parse_file(c->service, "service.json", CONFIG_FILE_MAX, why, cap);
    if (!doc) return -1;
    int rc = 0;
    const app_jv *ver = app_json_get(doc, "version"), *ul = app_json_get(doc, "user_listener"),
                 *sh = app_json_get(doc, "share");
    if (doc->type != 'o') {
        rc = fail(why, cap, "%s is not a JSON object", p, NULL);
    } else if (!app_json_int(ver, &n) || n != EXISTING_CONFIG_VERSION || app_json_get(doc, "user_tokens")) {
        rc = fail(why, cap,
                  "%s is from an earlier okdiskd (not version 2): okdiskd would migrate it; start okdiskd once, then "
                  "this daemon",
                  p, NULL);
    } else if (ul && ul->type == 'o' && (app_json_get(ul, "tls_cert") || app_json_get(ul, "tls_key"))) {
        rc = fail(why, cap, "%s holds obsolete TLS settings that okdiskd would remove: start okdiskd once, then this daemon", p, NULL);
    } else {
        c->has_config = 1;
        if (ul && ul->type == 'o') {
            const app_jv *v = app_json_get(ul, "enabled");
            if (v && v->type == 'b') u->enabled = v->boolean;
            copy_jstr(u->host, sizeof u->host, app_json_get(ul, "host"));
            if (app_json_int(app_json_get(ul, "port"), &n)) u->port = n;
            if (app_json_int(app_json_get(ul, "max_upload_bytes"), &n)) u->max_upload_bytes = n;
            const app_jv *ah = app_json_get(ul, "allowed_hosts");
            if (ah && ah->type == 'a')
                for (const app_jv *h = ah->child; h; h = h->next) u->allowed_hosts += h->type == 's';
        }
        if (sh && sh->type == 'o') {
            const app_jv *v = app_json_get(sh, "enabled");
            if (v && v->type == 'b') s->enabled = v->boolean;
            copy_jstr(s->host, sizeof s->host, app_json_get(sh, "host"));
            if (app_json_int(app_json_get(sh, "port"), &n)) s->port = n;
            v = app_json_get(sh, "writable");
            if (v && v->type == 'b') s->writable = v->boolean;
            v = app_json_get(sh, "backend");
            if (v && v->type == 's' && v->len) snprintf(s->backend, sizeof s->backend, "%s", strcmp(v->str, "python") ? v->str : "native");
            const app_jv *acl = app_json_get(sh, "acl");
            if (acl && acl->type == 'a')
                for (const app_jv *r = acl->child; r; r = r->next) s->acl_rules += r->type == 'o';
        }
        copy_jstr(c->notice, sizeof c->notice, app_json_get(doc, "notice"));
    }
    app_json_free(doc);
    return rc;
}

/* jobs.json: admin.c keeps entries with a 16-digit lowercase hex id and rewrites the file on the
 * next change, so any other entry would be dropped silently: refused instead (okdiskd writes
 * exactly such ids). */
static int check_jobs(existing_cfg *c, char *why, size_t cap)
{
    if (!c->has_jobs) return 0;
    app_jv *doc = parse_file(c->service, "jobs.json", JOBS_FILE_MAX, why, cap);
    if (!doc) return -1;
    int rc = 0;
    if (doc->type != 'a') rc = fail(why, cap, "%s/jobs.json is not a JSON array (left untouched)", c->service, NULL);
    for (const app_jv *e = doc->child; !rc && e; e = e->next) {
        const app_jv *id = app_json_get(e, "id"), *kind = app_json_get(e, "kind"), *st = app_json_get(e, "state");
        if (e->type != 'o' || !id || id->type != 's' || id->len != 16 || !is_hex_lower(id->str, 16) || !kind ||
            kind->type != 's' || !st || st->type != 's')
            rc = fail(why, cap, "%s/jobs.json holds an entry this daemon cannot keep (left untouched)", c->service, NULL);
    }
    app_json_free(doc);
    return rc;
}

/* The pool files. pools.json and pool-ops.json are counted (the pool module checks them fully when
 * it serves this directory); pool-bin.json must hold no group (there are no pool bin routes here,
 * so groups would go stale). pool-lost/ is left as it is. */
static int check_pool_files(existing_cfg *c, char *why, size_t cap)
{
    long long v;
    if (c->has_registry) {
        app_jv *doc = parse_file(c->service, "pools.json", POOL_FILE_MAX, why, cap);
        if (!doc) return -1;
        const app_jv *pools = app_json_get(doc, "pools");
        int ok = doc->type == 'o' && app_json_int(app_json_get(doc, "version"), &v) && v == 1 &&
                 (!pools || pools->type == 'a' || pools->type == 'n');
        if (ok && pools && pools->type == 'a') c->pools = pools->count;
        app_json_free(doc);
        if (!ok) return fail(why, cap, "%s/pools.json is not a version 1 registry (left untouched)", c->service, NULL);
    }
    if (c->has_journal) {
        app_jv *doc = parse_file(c->service, "pool-ops.json", POOL_FILE_MAX, why, cap);
        if (!doc) return -1;
        const app_jv *ops = app_json_get(doc, "ops");
        int ok = doc->type == 'o' && app_json_int(app_json_get(doc, "version"), &v) && v == 1 &&
                 (!ops || ops->type == 'a' || ops->type == 'n');
        if (ok && ops && ops->type == 'a') c->journal_ops = ops->count;
        app_json_free(doc);
        if (!ok) return fail(why, cap, "%s/pool-ops.json is not a version 1 journal (left untouched)", c->service, NULL);
    }
    char p[PATH_MAX];
    struct stat st;
    snprintf(p, sizeof p, "%s/pool-bin.json", c->service);
    if (lstat(p, &st) == 0) {
        app_jv *doc = parse_file(c->service, "pool-bin.json", POOL_FILE_MAX, why, cap);
        if (!doc) return -1;
        const app_jv *g = app_json_get(doc, "groups");
        int empty = !g || g->type == 'n' || (g->type == 'a' && g->count == 0);
        int ok = doc->type == 'o' && app_json_int(app_json_get(doc, "version"), &v) && v == 1 &&
                 (empty || g->type == 'a');
        app_json_free(doc);
        if (!ok) return fail(why, cap, "%s/pool-bin.json is not a version 1 bin group file (left untouched)", c->service, NULL);
        /* Bin groups are kept by the pool module (pool_bin.c, Go's format); without it they would
         * go stale. */
        if (!empty && !c->pools_served)
            return fail(why, cap,
                        "%s/pool-bin.json holds bin groups of shared directories, which this build does not keep: "
                        "unsupported layout",
                        c->service, NULL);
    }
    return 0;
}

/* Whether (and how) the pool module serves this service directory (existing.h pool_root). */
static void decide_pools(existing_cfg *c)
{
    c->pools_served = 0;
    c->pool_root[0] = '\0';
#ifdef NATIVE_HAVE_POOL
    if (&pool_uses_app_service && pool_uses_app_service) {
        c->pools_served = 1;
        return;
    }
    const char *slash = strrchr(c->service, '/');
    if (slash && slash != c->service && !strcmp(slash + 1, "service")) {
        memcpy(c->pool_root, c->service, (size_t)(slash - c->service));
        c->pool_root[slash - c->service] = '\0';
        c->pools_served = 1;
    }
#endif
}

/* The catalog (okdiskctl status): every store validated (app_catalog_check), and without pool
 * service no member directory, live or binned. */
static int check_catalog(app *a, existing_cfg *c, char *why, size_t cap)
{
    app_cli_res r;
    int rc = app_catalog_check(a, &r, why, cap);
    if (rc == 0 && !c->pools_served) {
        static const char *const lists[] = { "dirs", "trashed_dirs" };
        for (int k = 0; k < 2 && !rc; k++) {
            const app_jv *arr = app_json_get(r.doc, lists[k]);
            for (const app_jv *d = arr && arr->type == 'a' ? arr->child : NULL; d && !rc; d = d->next) {
                const app_jv *name = app_json_get(d, "name");
                if (name && name->type == 's' && !strncmp(name->str, RESERVED_PREFIX, strlen(RESERVED_PREFIX)))
                    rc = 1;
            }
        }
        if (rc)
            snprintf(why, cap,
                     "the catalog holds member directories of shared directories, which this build serves only from a "
                     "service directory named \"service\" (pool module without a->service support)");
    }
    app_cli_free(&r);
    return rc ? -1 : 0;
}

static int owned_dir(const char *p, struct stat *st)
{
    return lstat(p, st) == 0 && S_ISDIR(st->st_mode) && st->st_uid == geteuid();
}

/* The marker okdiskd writes (app.go): a regular file owned by this user with okdiskd's line. */
int existing_marker_ok(const char *svc)
{
    char p[PATH_MAX], buf[64];
    struct stat st;
    if (snprintf(p, sizeof p, "%s/" EXISTING_SERVICE_MARKER, svc) >= (int)sizeof p) return 0;
    int fd = open(p, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC | O_NOCTTY);
    if (fd < 0) return 0;
    size_t want = sizeof SERVICE_MARKER_LINE - 1;
    int ok = fstat(fd, &st) == 0 && S_ISREG(st.st_mode) && st.st_uid == geteuid() && (size_t)st.st_size == want &&
             pread(fd, buf, sizeof buf, 0) == (ssize_t)want && !memcmp(buf, SERVICE_MARKER_LINE, want);
    close(fd);
    return ok;
}

int existing_check(app *a, int first, char *why, size_t cap)
{
    struct stat ss = { 0 }, vs;
    /* okdiskd-compatible start: a missing state directory is created only after validation */
    int pending = a->xcfg && a->xcfg->state_pending;
    if (!pending && !owned_dir(a->state, &ss)) return fail(why, cap, "the state directory is not a directory owned by this user: %s", a->state, NULL);
    if (!owned_dir(a->service, &vs) || (vs.st_mode & 0777) != 0700)
        return fail(why, cap, "the service directory is not a private (0700) directory owned by this user: %s", a->service, NULL);
    if (!existing_marker_ok(a->service))
        return fail(why, cap, "%s is not an okdiskd service directory (missing or unexpected " EXISTING_SERVICE_MARKER ")",
                    a->service, NULL);
    if (first) {
        a->state_dev = ss.st_dev, a->state_ino = ss.st_ino;
        a->service_dev = vs.st_dev, a->service_ino = vs.st_ino;
    } else if (ss.st_dev != a->state_dev || ss.st_ino != a->state_ino || vs.st_dev != a->service_dev ||
               vs.st_ino != a->service_ino) {
        return fail(why, cap, "the state or service directory was replaced after startup: %s", a->service, NULL);
    }
    return 0;
}

int existing_open(app *a, existing_cfg *c, int *lock_fd, char *why, size_t cap)
{
    int fd = *lock_fd; /* >= 0: existing_init already holds the lock */
    *lock_fd = -1;
    if (existing_overlap(c->state, c->service) || strlen(c->service) + 64 >= PATH_MAX) {
        if (fd >= 0) close(fd);
        if (strlen(c->service) + 64 >= PATH_MAX) return fail(why, cap, "service directory path too long: %s", c->service, NULL);
        return snprintf(why, cap, "--service-dir and --state must not contain one another (state=%s, service-dir=%s)",
                        c->state, c->service),
               -1;
    }
    a->existing = 1;
    a->xcfg = c;
    a->state = c->state;
    a->service = c->service;
    a->work = c->service;
    a->cli = c->cli;
    a->stores = "/";
    a->root = NULL;
    if (existing_check(a, 1, why, cap) != 0 || scan_service_dir(c, why, cap) != 0) {
        if (fd >= 0) close(fd);
        return -1;
    }

    /* okdiskd's own lock (app.go: O_RDWR|O_CREAT|O_NOFOLLOW, flock LOCK_EX|LOCK_NB); never created
     * here: a service directory okdiskd made always has it (existing_init's fresh layout too). */
    char p[PATH_MAX];
    struct stat st;
    snprintf(p, sizeof p, "%s/service.lock", c->service);
    if (fd >= 0) goto locked;
    fd = open(p, O_RDWR | O_NOFOLLOW | O_CLOEXEC | O_NOCTTY);
    if (fd < 0) return fail(why, cap, "cannot open okdiskd's lock %s: %s", p, strerror(errno));
    if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) || st.st_uid != geteuid()) {
        close(fd);
        return fail(why, cap, "%s is not a regular file owned by this user", p, NULL);
    }
    if (flock(fd, LOCK_EX | LOCK_NB) != 0) {
        int e = errno;
        close(fd);
        return e == EWOULDBLOCK ? fail(why, cap, "another okdiskd or okdisk-native is already using %s", c->service, NULL)
                                : fail(why, cap, "cannot lock %s: %s", p, strerror(e));
    }
locked:
    /* Under the lock: what okdiskd writes is now stable. Read it all again before deciding. */
    c->has_jobs = c->has_registry = c->has_journal = 0;
    decide_pools(c);
    if (scan_service_dir(c, why, cap) != 0 || load_config(c, why, cap) != 0 || check_jobs(c, why, cap) != 0 ||
        check_pool_files(c, why, cap) != 0)
        goto refuse;
    if (!c->pools_served && (c->pools || c->journal_ops)) {
        snprintf(why, cap,
                 "%s lists %zu shared director%s and %zu pending pool operation%s, which this build serves only from a "
                 "service directory named \"service\" (pool module without a->service support): unsupported layout",
                 c->service, c->pools, c->pools == 1 ? "y" : "ies", c->journal_ops, c->journal_ops == 1 ? "" : "s");
        goto refuse;
    }
    a->root = c->pool_root[0] ? c->pool_root : NULL;
    if (check_catalog(a, c, why, cap) != 0) goto refuse;
    if (existing_check(a, 0, why, cap) != 0) goto refuse;
    *lock_fd = fd;
    return 0;
refuse:
    close(fd);
    return -1;
}

static int private_subdir(const char *path)
{
    struct stat st;
    if (mkdir(path, 0700) != 0 && errno != EEXIST) return -1;
    return lstat(path, &st) == 0 && S_ISDIR(st.st_mode) && st.st_uid == geteuid() && !(st.st_mode & 077) ? 0 : -1;
}

static int mktemp_chars(const char *s, size_t n)
{
    for (size_t i = 0; i < n; i++) {
        unsigned char ch = (unsigned char)s[i];
        if (!isalnum(ch) && ch != '_' && ch != '-') return 0;
    }
    return 1;
}

static int is_digits(const char *s, size_t n)
{
    if (!n) return 0;
    for (size_t i = 0; i < n; i++)
        if (s[i] < '0' || s[i] > '9') return 0;
    return 1;
}

static int is_run_dir_name(const char *n)
{
    return strlen(n) == 10 && !strncmp(n, "run.", 4) && mktemp_chars(n + 4, 6);
}

static int is_upload_stage_name(const char *n)
{
    size_t l = strlen(n);
    if (l == 9 && !strncmp(n, "up-", 3) && mktemp_chars(n + 3, 6)) return 1;
    if (l == 38 && !strncmp(n, "patch-", 6) && is_hex_lower(n + 6, 32)) return 1;
    return 0;
}

static int is_dl_subdir_name(const char *n)
{
    return strlen(n) == 9 && (!strncmp(n, "dl-", 3) || !strncmp(n, "xf-", 3)) && mktemp_chars(n + 3, 6);
}

static int is_out_name(const char *n)
{
    return !strcmp(n, "out");
}

static int is_dav_stage_name(const char *n)
{
    size_t l = strlen(n);
    if (l == 8 && n[0] == 'i' && n[1] == '.' && mktemp_chars(n + 2, 6)) return 1;
    if (n[0] == 'o' && n[1] == '.') {
        const char *p1 = n + 2, *d1 = strchr(p1, '.');
        if (!d1 || !is_digits(p1, (size_t)(d1 - p1))) return 0;
        const char *p2 = d1 + 1, *d2 = strchr(p2, '.');
        if (!d2 || !is_digits(p2, (size_t)(d2 - p2))) return 0;
        const char *p3 = d2 + 1;
        return is_digits(p3, strlen(p3));
    }
    return 0;
}

static int is_pool_stage_name(const char *n)
{
    size_t l = strlen(n);
    if (l == 34 && !strncmp(n, "x-", 2) && is_hex_lower(n + 2, 32)) return 1;
    if (l == 36 && !strncmp(n, "get-", 4) && is_hex_lower(n + 4, 32)) return 1;
    if (l == 37 && !strncmp(n, "xfer-", 5) && is_hex_lower(n + 5, 32)) return 1;
    if (l == 38 && (!strncmp(n, "drain-", 6) || !strncmp(n, "patch-", 6)) && is_hex_lower(n + 6, 32)) return 1;
    return 0;
}

static int open_owned_private_dirat(int pfd, const char *name, dev_t want_dev)
{
    struct stat st, st2;
    if (fstatat(pfd, name, &st, AT_SYMLINK_NOFOLLOW) != 0) return -1;
    if (!S_ISDIR(st.st_mode) || st.st_uid != geteuid() || (st.st_mode & 0777) != 0700 || st.st_dev != want_dev)
        return -1;
    int fd = openat(pfd, name, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0) return -1;
    if (fstat(fd, &st2) != 0 || !S_ISDIR(st2.st_mode) || st2.st_uid != geteuid() || (st2.st_mode & 0777) != 0700 ||
        st2.st_dev != want_dev || st2.st_ino != st.st_ino) {
        close(fd);
        return -1;
    }
    return fd;
}

static int run_marker_ok_at(int rfd, dev_t want_dev)
{
    struct stat st;
    char buf[64];
    size_t want = sizeof EXISTING_RUN_MARKER_LINE - 1;
    int fd = openat(rfd, EXISTING_RUN_MARKER, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC | O_NOCTTY);
    if (fd < 0) return 0;
    int ok = fstat(fd, &st) == 0 && S_ISREG(st.st_mode) && st.st_uid == geteuid() && st.st_dev == want_dev &&
             st.st_nlink == 1 && (size_t)st.st_size == want && pread(fd, buf, sizeof buf, 0) == (ssize_t)want &&
             !memcmp(buf, EXISTING_RUN_MARKER_LINE, want);
    close(fd);
    return ok;
}

static void clean_owned_regfiles(int dfd, dev_t want_dev, int (*match)(const char *))
{
    int dupfd = dup(dfd);
    if (dupfd < 0) return;
    DIR *d = fdopendir(dupfd);
    if (!d) {
        close(dupfd);
        return;
    }
    struct dirent *e;
    while ((e = readdir(d))) {
        const char *n = e->d_name;
        struct stat st;
        if (!strcmp(n, ".") || !strcmp(n, "..") || !match(n)) continue;
        if (fstatat(dfd, n, &st, AT_SYMLINK_NOFOLLOW) != 0) continue;
        if (S_ISREG(st.st_mode) && st.st_uid == geteuid() && st.st_dev == want_dev && st.st_nlink == 1)
            (void)unlinkat(dfd, n, 0);
    }
    closedir(d);
}

static void clean_downloads_dir(int dlfd, dev_t want_dev)
{
    int dupfd = dup(dlfd);
    if (dupfd < 0) return;
    DIR *d = fdopendir(dupfd);
    if (!d) {
        close(dupfd);
        return;
    }
    struct dirent *e;
    while ((e = readdir(d))) {
        const char *n = e->d_name;
        if (!strcmp(n, ".") || !strcmp(n, "..") || !is_dl_subdir_name(n)) continue;
        int sfd = open_owned_private_dirat(dlfd, n, want_dev);
        if (sfd < 0) continue;
        clean_owned_regfiles(sfd, want_dev, is_out_name);
        close(sfd);
        (void)unlinkat(dlfd, n, AT_REMOVEDIR);
    }
    closedir(d);
}

static int dir_only_has_marker(int rfd)
{
    int dupfd = dup(rfd);
    if (dupfd < 0) return 0;
    DIR *d = fdopendir(dupfd);
    if (!d) {
        close(dupfd);
        return 0;
    }
    int saw_marker = 0, other = 0;
    struct dirent *e;
    while ((e = readdir(d))) {
        const char *n = e->d_name;
        if (!strcmp(n, ".") || !strcmp(n, "..")) continue;
        if (!strcmp(n, EXISTING_RUN_MARKER)) saw_marker = 1;
        else {
            other = 1;
            break;
        }
    }
    closedir(d);
    return saw_marker && !other;
}

static void clean_one_stale_run(int tmpfd, const char *name, dev_t want_dev)
{
    int rfd = open_owned_private_dirat(tmpfd, name, want_dev);
    if (rfd < 0) return;
    if (!run_marker_ok_at(rfd, want_dev)) {
        close(rfd);
        return;
    }
    int ffd = open_owned_private_dirat(rfd, "files", want_dev);
    if (ffd >= 0) {
        int ufd = open_owned_private_dirat(ffd, "uploads", want_dev);
        if (ufd >= 0) {
            clean_owned_regfiles(ufd, want_dev, is_upload_stage_name);
            close(ufd);
            (void)unlinkat(ffd, "uploads", AT_REMOVEDIR);
        }
        int dlfd = open_owned_private_dirat(ffd, "downloads", want_dev);
        if (dlfd >= 0) {
            clean_downloads_dir(dlfd, want_dev);
            close(dlfd);
            (void)unlinkat(ffd, "downloads", AT_REMOVEDIR);
        }
        close(ffd);
        (void)unlinkat(rfd, "files", AT_REMOVEDIR);
    }
    int dvfd = open_owned_private_dirat(rfd, "dav", want_dev);
    if (dvfd >= 0) {
        clean_owned_regfiles(dvfd, want_dev, is_dav_stage_name);
        close(dvfd);
        (void)unlinkat(rfd, "dav", AT_REMOVEDIR);
    }
    int pfd = open_owned_private_dirat(rfd, "pool", want_dev);
    if (pfd >= 0) {
        clean_owned_regfiles(pfd, want_dev, is_pool_stage_name);
        close(pfd);
        (void)unlinkat(rfd, "pool", AT_REMOVEDIR);
    }
    if (dir_only_has_marker(rfd) && run_marker_ok_at(rfd, want_dev)) {
        if (unlinkat(rfd, EXISTING_RUN_MARKER, 0) == 0) (void)unlinkat(tmpfd, name, AT_REMOVEDIR);
    }
    close(rfd);
}

/* Under the exclusive service lock: remove stale run.XXXXXX staging directories provably created
 * by an earlier run of this daemon (0700 owned dir on the same filesystem with our exact marker
 * file). Never follows symlinks and never deletes unrelated/user files or directories. */
static void clean_stale_runs(const char *tmp_dir)
{
    struct stat tst;
    int tmpfd = open(tmp_dir, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (tmpfd < 0) return;
    if (fstat(tmpfd, &tst) != 0 || !S_ISDIR(tst.st_mode) || tst.st_uid != geteuid() || (tst.st_mode & 077)) {
        close(tmpfd);
        return;
    }
    int dupfd = dup(tmpfd);
    if (dupfd < 0) {
        close(tmpfd);
        return;
    }
    DIR *d = fdopendir(dupfd);
    if (!d) {
        close(dupfd);
        close(tmpfd);
        return;
    }
    struct dirent *e;
    while ((e = readdir(d))) {
        if (is_run_dir_name(e->d_name)) clean_one_stale_run(tmpfd, e->d_name, tst.st_dev);
    }
    closedir(d);
    close(tmpfd);
}

static int write_run_marker(const char *run)
{
    char p[PATH_MAX];
    const size_t len = sizeof EXISTING_RUN_MARKER_LINE - 1;
    if (snprintf(p, sizeof p, "%s/" EXISTING_RUN_MARKER, run) >= (int)sizeof p) return -1;
    int fd = open(p, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC | O_NOCTTY, 0600);
    if (fd < 0) return -1;
    int ok = fchmod(fd, 0600) == 0 && write(fd, EXISTING_RUN_MARKER_LINE, len) == (ssize_t)len;
    ok = close(fd) == 0 && ok;
    if (!ok) {
        (void)unlink(p);
        return -1;
    }
    return 0;
}

int existing_prepare(app *a, int lock_fd, char *why, size_t cap)
{
    static char cand[PATH_MAX], tmp[PATH_MAX], run[PATH_MAX];
    char lockp[PATH_MAX];
    struct stat lst, pst;
    if (!a->existing || lock_fd < 0) return fail(why, cap, "service lock is not held", NULL, NULL);
    if (existing_check(a, 0, why, cap) != 0) return -1;
    if (strlen(a->service) + 64 >= PATH_MAX) return fail(why, cap, "service directory path too long: %s", a->service, NULL);
    snprintf(lockp, sizeof lockp, "%s/service.lock", a->service);
    if (fstat(lock_fd, &lst) != 0 || lstat(lockp, &pst) != 0 || !S_ISREG(lst.st_mode) || lst.st_uid != geteuid() ||
        lst.st_dev != pst.st_dev || lst.st_ino != pst.st_ino)
        return fail(why, cap, "service lock %s changed before startup completed", lockp, NULL);
    snprintf(cand, sizeof cand, "%s/candidates", a->service);
    snprintf(tmp, sizeof tmp, "%s/tmp", a->service);
    if (snprintf(run, sizeof run, "%s/run.XXXXXX", tmp) >= (int)sizeof run) return -1;
    if (private_subdir(cand) != 0) return fail(why, cap, "cannot use %s (a private directory owned by this user)", cand, NULL);
    if (private_subdir(tmp) != 0) return fail(why, cap, "cannot use %s (a private directory owned by this user)", tmp, NULL);
    clean_stale_runs(tmp);
    if (!mkdtemp(run)) return fail(why, cap, "cannot create a staging directory in %s: %s", tmp, strerror(errno));
    if (write_run_marker(run) != 0) {
        int e = errno;
        (void)rmdir(run);
        return fail(why, cap, "cannot mark staging directory %s: %s", run, strerror(e));
    }
    a->candidates = cand;
    a->tmp = tmp;
    a->run_tmp = run;
    return 0;
}

/* ---- store paths ----------------------------------------------------------------------------- */

static int clear_of_service(const app *a, const char *p)
{
    return !existing_overlap(p, a->state) && !existing_overlap(p, a->service);
}

int existing_store_path_ok(const app *a, const char *p, size_t n)
{
    return n == strlen(p) && n > 1 && n < PATH_MAX && app_canonical_dir(p) && clear_of_service(a, p);
}

int existing_store_ok(const app *a, const char *p, size_t n)
{
    char prefix[PATH_MAX];
    struct stat st;
    if (n != strlen(p) || n < 2 || n >= PATH_MAX || p[0] != '/' || !clear_of_service(a, p)) return 0;
    int missing = 0;
    for (size_t i = 1, start = 0; i <= n; i++) {
        if (p[i] != '/' && p[i] != '\0') continue;
        size_t len = i - start - 1;
        if (len == 0 || (len == 1 && p[start + 1] == '.') || (len == 2 && p[start + 1] == '.' && p[start + 2] == '.'))
            return 0;
        start = i;
        if (missing) continue;
        memcpy(prefix, p, i);
        prefix[i] = '\0';
        if (lstat(prefix, &st) == 0) {
            if (!S_ISDIR(st.st_mode)) return 0;
        } else if (errno == ENOENT) {
            missing = 1;
        } else {
            return 0;
        }
    }
    return 1;
}
