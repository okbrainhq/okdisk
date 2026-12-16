/* net_config.c - service.json (linux/server/config.go) and listener/share validation
 * (linux/server/listener.go, share.go) for okdisk-native. See net_config.h. */
#include "net_config.h"

#include "app.h"
#include "net_json.h"

#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <math.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

/* ---- values ------------------------------------------------------------------------------------ */

void net_listener_default(net_listener_cfg *c)
{
    memset(c, 0, sizeof *c);
    strcpy(c->host, "127.0.0.1");
    c->port = NET_USER_DEFAULT_PORT;
    c->max_upload_bytes = NET_DEFAULT_MAX_UPLOAD;
}

void net_share_default(net_share_cfg *c)
{
    memset(c, 0, sizeof *c);
    strcpy(c->host, "127.0.0.1");
    c->port = NET_SHARE_DEFAULT_PORT;
    strcpy(c->backend, "native");
}

void net_listener_cfg_free(net_listener_cfg *c)
{
    for (size_t i = 0; i < c->n_allowed; i++) free(c->allowed_hosts[i]);
    free(c->allowed_hosts);
    c->allowed_hosts = NULL;
    c->n_allowed = 0;
}

static void acl_inputs_free(net_acl_input *r, size_t n)
{
    for (size_t i = 0; i < n; i++) {
        free((char *)r[i].client);
        free((char *)r[i].dir);
        free((char *)r[i].access);
        free((char *)r[i].note);
    }
    free(r);
}

void net_share_cfg_free(net_share_cfg *c)
{
    acl_inputs_free(c->acl, c->n_acl);
    c->acl = NULL;
    c->n_acl = 0;
}

static char *dupn(const char *s, size_t n)
{
    char *d = malloc(n + 1);
    if (!d) return NULL;
    if (n) memcpy(d, s, n);
    d[n] = 0;
    return d;
}

int net_listener_cfg_copy(net_listener_cfg *dst, const net_listener_cfg *src)
{
    *dst = *src;
    dst->allowed_hosts = NULL;
    dst->n_allowed = 0;
    if (src->n_allowed && !(dst->allowed_hosts = calloc(src->n_allowed, sizeof(char *)))) return -1;
    for (size_t i = 0; i < src->n_allowed; i++) {
        if (!(dst->allowed_hosts[i] = strdup(src->allowed_hosts[i]))) {
            net_listener_cfg_free(dst);
            return -1;
        }
        dst->n_allowed++;
    }
    return 0;
}

static int acl_input_copy(net_acl_input *d, const net_acl_input *s)
{
    memset(d, 0, sizeof *d);
#define C(f)                                                                                       \
    if (s->f) {                                                                                    \
        if (!(d->f = dupn(s->f, s->f##_len))) return -1;                                           \
        d->f##_len = s->f##_len;                                                                   \
    }
    C(client) C(dir) C(access) C(note)
#undef C
    return 0;
}

int net_share_cfg_copy(net_share_cfg *dst, const net_share_cfg *src)
{
    *dst = *src;
    dst->acl = NULL;
    dst->n_acl = 0;
    if (src->n_acl && !(dst->acl = calloc(src->n_acl, sizeof *dst->acl))) return -1;
    for (size_t i = 0; i < src->n_acl; i++) {
        dst->n_acl++;
        if (acl_input_copy(&dst->acl[i], &src->acl[i]) != 0) {
            net_share_cfg_free(dst);
            return -1;
        }
    }
    return 0;
}

void net_stored_free(net_stored *s)
{
    net_listener_cfg_free(&s->user);
    net_share_cfg_free(&s->share);
    free(s->notice);
    s->notice = NULL;
}

/* ---- reading (config.go load) ------------------------------------------------------------------- */

/* jsonInt on a value encoding/json decoded into map[string]any: a float64 that is an exact int64. */
static int float_int(const app_jv *v, long long *out)
{
    char tmp[400];
    if (!v || v->type != 'd' || v->raw_len >= sizeof tmp) return 0;
    memcpy(tmp, v->raw, v->raw_len);
    tmp[v->raw_len] = 0;
    double d = strtod(tmp, NULL);
    if (!(d >= -9223372036854775808.0 && d < 9223372036854775808.0)) return 0;
    long long i = (long long)d;
    if ((double)i != d) return 0;
    *out = i;
    return 1;
}

/* encoding/json refuses a number that overflows float64 anywhere in the document. */
static int numbers_ok(const app_jv *v)
{
    if (v->type == 'd') {
        char tmp[400];
        if (v->raw_len >= sizeof tmp) return 0;
        memcpy(tmp, v->raw, v->raw_len);
        tmp[v->raw_len] = 0;
        errno = 0;
        double d = strtod(tmp, NULL);
        return !(errno == ERANGE && isinf(d));
    }
    for (const app_jv *c = v->child; c; c = c->next)
        if (!numbers_ok(c)) return 0;
    return 1;
}

static int str_of(const app_jv *v, char *dst, size_t cap) /* 1 = copied (fits, no NUL) */
{
    if (!v || v->type != 's' || v->len >= cap || memchr(v->str, 0, v->len)) return 0;
    memcpy(dst, v->str, v->len);
    dst[v->len] = 0;
    return 1;
}

int net_stored_parse(const char *text, size_t len, net_stored *d, int *legacy, int *dropped_tls, char *why,
                     size_t cap)
{
    memset(d, 0, sizeof *d);
    d->version = NET_CONFIG_VERSION;
    net_listener_default(&d->user);
    net_share_default(&d->share);
    d->share.backend[0] = 0; /* storedShare starts without a backend (omitted when rewritten) */
    *legacy = 0;
    *dropped_tls = 0;
    app_jv *root = app_json_parse_all(text, len);
    if (!root || !numbers_ok(root)) {
        snprintf(why, cap, "not valid JSON");
        app_json_free(root);
        return -1;
    }
    if (root->type != 'o') {
        snprintf(why, cap, root->type == 'n' ? "expected a JSON object" : "not a JSON object");
        app_json_free(root);
        return -1;
    }
    long long n;
    const app_jv *ul = app_json_get(root, "user_listener"), *v;
    if (ul && ul->type == 'o') {
        if (app_json_get(ul, "tls_cert") || app_json_get(ul, "tls_key")) *dropped_tls = 1;
        if ((v = app_json_get(ul, "enabled")) && v->type == 'b') d->user.enabled = v->boolean;
        if ((v = app_json_get(ul, "host")) && v->type == 's' && !str_of(v, d->user.host, sizeof d->user.host))
            strcpy(d->user.host, "invalid"); /* longer than any IP literal: validation refuses it */
        if (float_int(app_json_get(ul, "port"), &n)) d->user.port = n;
        if (float_int(app_json_get(ul, "max_upload_bytes"), &n)) d->user.max_upload_bytes = n;
        if ((v = app_json_get(ul, "allowed_hosts")) && v->type == 'a') {
            if (v->count && !(d->user.allowed_hosts = calloc(v->count, sizeof(char *)))) goto oom;
            for (const app_jv *it = v->child; it; it = it->next) {
                if (it->type != 's') continue;
                if (!(d->user.allowed_hosts[d->user.n_allowed] = dupn(it->str, it->len))) goto oom;
                d->user.n_allowed++;
            }
        }
    }
    const app_jv *sh = app_json_get(root, "share");
    if (sh && sh->type == 'o') {
        if ((v = app_json_get(sh, "enabled")) && v->type == 'b') d->share.enabled = v->boolean;
        if ((v = app_json_get(sh, "host")) && v->type == 's' && !str_of(v, d->share.host, sizeof d->share.host))
            strcpy(d->share.host, "invalid");
        if (float_int(app_json_get(sh, "port"), &n)) d->share.port = n;
        if ((v = app_json_get(sh, "writable")) && v->type == 'b') d->share.writable = v->boolean;
        if ((v = app_json_get(sh, "backend")) && v->type == 's' && v->len) {
            if (v->len == 6 && !memcmp(v->str, "python", 6)) strcpy(d->share.backend, "native");
            else if (!str_of(v, d->share.backend, sizeof d->share.backend)) strcpy(d->share.backend, "unsupported");
        }
        if ((v = app_json_get(sh, "acl")) && v->type == 'a') {
            if (v->count && !(d->share.acl = calloc(v->count, sizeof *d->share.acl))) goto oom;
            for (const app_jv *it = v->child; it; it = it->next) {
                if (it->type != 'o') continue;
                net_acl_input *r = &d->share.acl[d->share.n_acl++];
                const app_jv *f;
#define S(name)                                                                                                    \
    if ((f = app_json_get(it, #name)) && f->type == 's') {                                                         \
        if (!(r->name = dupn(f->str, f->len))) goto oom;                                                           \
        r->name##_len = f->len;                                                                                    \
    }
                S(client) S(dir) S(access) S(note)
#undef S
            }
        }
    }
    if ((v = app_json_get(root, "notice")) && v->type == 's' && !(d->notice = dupn(v->str, v->len))) goto oom;
    int has_ver = float_int(app_json_get(root, "version"), &n);
    int current = has_ver && n == NET_CONFIG_VERSION && !app_json_get(root, "user_tokens");
    if (!current) {
        *legacy = 1;
        if (d->user.enabled) {
            d->user.enabled = 0;
            free(d->notice);
            if (!(d->notice = strdup(NET_LEGACY_NOTICE))) goto oom;
        }
    }
    app_json_free(root);
    return 0;
oom:
    app_json_free(root);
    net_stored_free(d);
    snprintf(why, cap, "out of memory");
    return -1;
}

/* ---- writing (MarshalIndent) ---------------------------------------------------------------------- */

static void acl_rules_json(app_buf *b, const net_acl_input *r, size_t n, const char *ind)
{
    app_buf_puts(b, "[");
    for (size_t i = 0; i < n; i++) {
        app_buf_printf(b, "%s\n%s  {\n%s    \"client\": ", i ? "," : "", ind, ind);
        net_json_str(b, r[i].client ? r[i].client : "", r[i].client ? r[i].client_len : 0);
        app_buf_printf(b, ",\n%s    \"dir\": ", ind);
        net_json_str(b, r[i].dir ? r[i].dir : "", r[i].dir ? r[i].dir_len : 0);
        app_buf_printf(b, ",\n%s    \"access\": ", ind);
        net_json_str(b, r[i].access ? r[i].access : "", r[i].access ? r[i].access_len : 0);
        if (r[i].note && r[i].note_len) {
            app_buf_printf(b, ",\n%s    \"note\": ", ind);
            net_json_str(b, r[i].note, r[i].note_len);
        }
        app_buf_printf(b, "\n%s  }", ind);
    }
    app_buf_printf(b, "%s]", n ? "\n    " : "");
}

char *net_stored_marshal(const net_stored *s, size_t *len)
{
    app_buf b = {0};
    const net_listener_cfg *u = &s->user;
    const net_share_cfg *h = &s->share;
    app_buf_printf(&b, "{\n  \"version\": %d,\n  \"user_listener\": {\n    \"enabled\": %s,\n    \"host\": ",
                   s->version, u->enabled ? "true" : "false");
    net_json_str(&b, u->host, strlen(u->host));
    app_buf_printf(&b, ",\n    \"port\": %lld,\n    \"max_upload_bytes\": %lld,\n    \"allowed_hosts\": [", u->port,
                   u->max_upload_bytes);
    for (size_t i = 0; i < u->n_allowed; i++) {
        app_buf_printf(&b, "%s\n      ", i ? "," : "");
        net_json_str(&b, u->allowed_hosts[i], strlen(u->allowed_hosts[i]));
    }
    app_buf_printf(&b, "%s]\n  },\n  \"share\": {\n    \"enabled\": %s,\n    \"host\": ", u->n_allowed ? "\n    " : "",
                   h->enabled ? "true" : "false");
    net_json_str(&b, h->host, strlen(h->host));
    app_buf_printf(&b, ",\n    \"port\": %lld,\n    \"writable\": %s", h->port, h->writable ? "true" : "false");
    if (h->backend[0]) {
        app_buf_puts(&b, ",\n    \"backend\": ");
        net_json_str(&b, h->backend, strlen(h->backend));
    }
    if (h->n_acl) {
        app_buf_puts(&b, ",\n    \"acl\": ");
        acl_rules_json(&b, h->acl, h->n_acl, "    ");
    }
    app_buf_puts(&b, "\n  }");
    if (s->notice && s->notice[0]) {
        app_buf_puts(&b, ",\n  \"notice\": ");
        net_json_str(&b, s->notice, strlen(s->notice));
    }
    app_buf_puts(&b, "\n}");
    app_buf_put(&b, "", 1);
    if (b.failed) {
        app_buf_free(&b);
        return NULL;
    }
    if (len) *len = b.len - 1;
    return b.p;
}

/* AtomicWrite: 0 ok, -1 nothing replaced, -2 replaced but the directory fsync failed. */
static int atomic_write(const char *dir, const char *path, const char *data, size_t len, char *why, size_t cap)
{
    char tmp[PATH_MAX];
    if (snprintf(tmp, sizeof tmp, "%s/.tmp-XXXXXX", dir) >= (int)sizeof tmp) {
        snprintf(why, cap, "path too long");
        return -1;
    }
    int fd = mkostemp(tmp, O_CLOEXEC);
    if (fd < 0) {
        snprintf(why, cap, "create temp file in %s: %s", dir, strerror(errno));
        return -1;
    }
    size_t off = 0;
    int ok = fchmod(fd, 0600) == 0;
    while (ok && off < len) {
        ssize_t w = write(fd, data + off, len - off);
        if (w < 0 && errno == EINTR) continue;
        if (w <= 0) ok = 0;
        else off += (size_t)w;
    }
    if (ok && fsync(fd) != 0) ok = 0;
    int e = errno;
    if (close(fd) != 0 && ok) ok = 0, e = errno;
    if (!ok || rename(tmp, path) != 0) {
        if (ok) e = errno;
        unlink(tmp);
        snprintf(why, cap, "write %s: %s", tmp, strerror(e));
        return -1;
    }
    int dfd = open(dir, O_RDONLY | O_DIRECTORY | O_CLOEXEC);
    if (dfd < 0 || fsync(dfd) != 0) {
        e = errno;
        if (dfd >= 0) close(dfd);
        snprintf(why, cap, "sync %s: %s", dir, strerror(e));
        return -2;
    }
    close(dfd);
    return 0;
}

static int write_stored(net_config_file *f, const net_stored *s, char *why, size_t cap)
{
    size_t len;
    char *text = net_stored_marshal(s, &len);
    if (!text) {
        snprintf(why, cap, "out of memory");
        return -1;
    }
    int rc = atomic_write(f->dir, f->path, text, len, why, cap);
    free(text);
    return rc;
}

static int read_file(const char *path, char **out, size_t *len, int *missing, char *why, size_t cap)
{
    *out = NULL;
    *missing = 0;
    int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW | O_NONBLOCK);
    if (fd < 0) {
        if (errno == ENOENT) {
            *missing = 1;
            return 0;
        }
        snprintf(why, cap, "%s: %s", path, errno == ELOOP ? "is a symlink" : strerror(errno));
        return -1;
    }
    struct stat st;
    if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode) || st.st_size > NET_CONFIG_FILE_MAX) {
        snprintf(why, cap, "%s: not a regular file of at most %u bytes", path, NET_CONFIG_FILE_MAX);
        close(fd);
        return -1;
    }
    char *b = malloc((size_t)st.st_size + 1);
    size_t got = 0;
    while (b && got < (size_t)st.st_size) {
        ssize_t r = read(fd, b + got, (size_t)st.st_size - got);
        if (r < 0 && errno == EINTR) continue;
        if (r <= 0) break;
        got += (size_t)r;
    }
    close(fd);
    if (!b || got != (size_t)st.st_size) {
        free(b);
        snprintf(why, cap, "%s: cannot read", path);
        return -1;
    }
    b[got] = 0;
    *out = b;
    *len = got;
    return 0;
}

int net_config_open(net_config_file *f, const char *service_dir, char *why, size_t cap)
{
    memset(f, 0, sizeof *f);
    struct stat st;
    if (!service_dir || service_dir[0] != '/' || lstat(service_dir, &st) != 0 || !S_ISDIR(st.st_mode)) {
        snprintf(why, cap, "service directory %s must be an existing absolute directory (not a symlink)",
                 service_dir ? service_dir : "(none)");
        return -1;
    }
    if ((st.st_mode & 07777) != 0700 && chmod(service_dir, 0700) != 0) {
        snprintf(why, cap, "chmod %s: %s", service_dir, strerror(errno));
        return -1;
    }
    size_t dl = strlen(service_dir);
    if (!(f->dir = strdup(service_dir)) || !(f->path = malloc(dl + sizeof "/" NET_CONFIG_FILE))) {
        net_config_close(f);
        snprintf(why, cap, "out of memory");
        return -1;
    }
    snprintf(f->path, dl + sizeof "/" NET_CONFIG_FILE, "%s/%s", service_dir, NET_CONFIG_FILE);
    char tok[PATH_MAX];
    snprintf(tok, sizeof tok, "%s/%s", service_dir, NET_LEGACY_TOKEN);
    int legacy_token = lstat(tok, &st) == 0;
    char *text;
    size_t len = 0;
    int missing, legacy = 0, rc;
    if (read_file(f->path, &text, &len, &missing, why, cap) != 0) {
        net_config_close(f);
        return -1;
    }
    if (missing) {
        char e[64];
        rc = net_stored_parse("{\"version\":2}", 13, &f->data, &legacy, &f->dropped_tls, e, sizeof e);
        legacy = 0;
    } else {
        char e[160];
        f->has_file = 1;
        rc = net_stored_parse(text, len, &f->data, &legacy, &f->dropped_tls, e, sizeof e);
        if (rc != 0) snprintf(why, cap, "%s: %s", f->path, e);
    }
    free(text);
    if (rc != 0) {
        net_config_close(f);
        return -1;
    }
    if (legacy || legacy_token) {
        char e[PATH_MAX + 128];
        if (write_stored(f, &f->data, e, sizeof e) != 0) {
            size_t ml = strlen(e) + 64;
            if ((f->migration_error = malloc(ml)))
                snprintf(f->migration_error, ml, "could not save migrated service config: %s", e);
            fprintf(stderr, "okdisk-native: ERROR config: %s (the user listener stays disabled)\n",
                    f->migration_error ? f->migration_error : e);
        } else {
            if (unlink(tok) != 0 && errno != ENOENT)
                fprintf(stderr, "okdisk-native: WARNING config: could not remove obsolete %s: %s (it is no longer used)\n",
                        tok, strerror(errno));
            else if (legacy_token)
                fprintf(stderr, "okdisk-native: INFO config: removed obsolete %s\n", tok);
            if (f->data.notice && f->data.notice[0])
                fprintf(stderr, "okdisk-native: WARNING config: user listener disabled by upgrade: token authentication "
                                "was removed; re-enable it explicitly in the admin site\n");
        }
    } else if (f->dropped_tls) {
        char e[PATH_MAX + 128];
        if (write_stored(f, &f->data, e, sizeof e) != 0)
            fprintf(stderr, "okdisk-native: WARNING config: could not rewrite %s without its TLS settings: %s (they are ignored)\n",
                    f->path, e);
        else
            fprintf(stderr, "okdisk-native: INFO config: removed obsolete TLS settings from %s; the user listener serves plain HTTP\n",
                    f->path);
    }
    return 0;
}

void net_config_close(net_config_file *f)
{
    net_stored_free(&f->data);
    free(f->dir);
    free(f->path);
    free(f->migration_error);
    memset(f, 0, sizeof *f);
}

/* Write next; adopt it on success. On a replaced-but-unsynced file, write the old data back. */
static int commit(net_config_file *f, net_stored *next, const char *what, char *why, size_t cap)
{
    char e[PATH_MAX + 128];
    int rc = write_stored(f, next, e, sizeof e);
    if (rc == 0) {
        net_stored_free(&f->data);
        f->data = *next;
        f->has_file = 1;
        return 0;
    }
    if (rc == -2) {
        char e2[PATH_MAX + 128];
        if (write_stored(f, &f->data, e2, sizeof e2) != 0) {
            snprintf(why, cap, "could not save %s config: %s; restoring saved %s settings failed: %s", what, e, what, e2);
            net_stored_free(next);
            return -1;
        }
    }
    snprintf(why, cap, "could not save %s config: %s", what, e);
    net_stored_free(next);
    return -1;
}

int net_config_set_listener(net_config_file *f, const net_listener_cfg *c, char *why, size_t cap)
{
    net_stored next = {0};
    next.version = NET_CONFIG_VERSION;
    if (net_listener_cfg_copy(&next.user, c) != 0 || net_share_cfg_copy(&next.share, &f->data.share) != 0) {
        net_stored_free(&next);
        snprintf(why, cap, "could not save listener config: out of memory");
        return -1;
    }
    /* notice cleared */
    return commit(f, &next, "listener", why, cap);
}

int net_config_set_share(net_config_file *f, const net_share_cfg *c, char *why, size_t cap)
{
    net_stored next = {0};
    next.version = NET_CONFIG_VERSION;
    if (net_listener_cfg_copy(&next.user, &f->data.user) != 0 || net_share_cfg_copy(&next.share, c) != 0 ||
        (f->data.notice && !(next.notice = strdup(f->data.notice)))) {
        net_stored_free(&next);
        snprintf(why, cap, "could not save share config: out of memory");
        return -1;
    }
    return commit(f, &next, "share", why, cap);
}

/* ---- validation ----------------------------------------------------------------------------------- */

static int seterr(net_err *e, const char *code, const char *msg)
{
    snprintf(e->code, sizeof e->code, "%s", code);
    snprintf(e->msg, sizeof e->msg, "%s", msg);
    return -1;
}
#define INVALID(msg) seterr(err, "invalid_argument", (msg))

static int canonical_host(char *host, net_ip *ip_out)
{
    net_ip ip;
    if (net_ip_parse(host, strlen(host), &ip) != 0) return -1;
    ip = net_ip_unmap(ip);
    net_ip_format(&ip, host);
    if (ip_out) *ip_out = ip;
    return 0;
}

int net_validate_listener(net_listener_cfg *c, unsigned admin_port, net_err *err)
{
    net_ip ip;
    if (canonical_host(c->host, &ip) != 0) return INVALID("host must be an IP address literal");
    if (c->port < 1 || c->port > 65535) return INVALID("port must be 1-65535");
    if (c->port == (long long)admin_port && (net_ip_is_loopback(&ip) || net_ip_is_unspecified(&ip)))
        return INVALID("port collides with the admin listener");
    if (c->max_upload_bytes < 1 || c->max_upload_bytes > NET_MAX_UPLOAD_CAP) return INVALID("max_upload_bytes out of range");
    for (size_t i = 0; i < c->n_allowed; i++) {
        size_t l = strlen(c->allowed_hosts[i]);
        if (l == 0 || l > NET_ALLOWED_HOST_MAX) return INVALID("allowed_hosts must be a list of hostnames");
        for (char *p = c->allowed_hosts[i]; *p; p++)
            if (*p >= 'A' && *p <= 'Z') *p = (char)(*p + 32);
    }
    return 0;
}

int net_validate_share(net_share_cfg *c, unsigned admin_port, net_acl **acl_out, net_err *err)
{
    net_ip ip;
    if (acl_out) *acl_out = NULL;
    if (net_ip_parse(c->host, strlen(c->host), &ip) != 0) return INVALID("host must be an IP address literal");
    ip = net_ip_unmap(ip);
    if (net_ip_is_unspecified(&ip))
        return INVALID("wildcard bind is not allowed for the network share; pick loopback or a specific LAN IP");
    net_ip_format(&ip, c->host);
    if (c->port < 1 || c->port > 65535) return INVALID("port must be 1-65535");
    if (c->port == (long long)admin_port && net_ip_is_loopback(&ip)) return INVALID("port collides with the admin listener");
    if (!c->backend[0] || !strcmp(c->backend, "python")) strcpy(c->backend, "native");
    if (strcmp(c->backend, "native")) return INVALID("backend must be 'native'");
    net_acl *acl;
    char e[640];
    if (net_acl_parse(c->acl, c->n_acl, &acl, e, sizeof e) != 0) return INVALID(e);
    /* cfg.ACL = compiled.Rules(): canonical text */
    net_acl_input *canon = NULL;
    size_t n = net_acl_len(acl);
    if (n && !(canon = calloc(n, sizeof *canon))) {
        net_acl_free(acl);
        return seterr(err, "invalid_argument", "out of memory");
    }
    for (size_t i = 0; i < n; i++) {
        const net_acl_rule *r = net_acl_rule_at(acl, i);
        net_acl_input *d = &canon[i];
        d->client_len = strlen(r->client);
        d->dir_len = strlen(r->dir);
        d->access_len = strlen(r->access);
        d->note_len = strlen(r->note);
        if (!(d->client = strdup(r->client)) || !(d->dir = strdup(r->dir)) || !(d->access = strdup(r->access)) ||
            !(d->note = strdup(r->note))) {
            acl_inputs_free(canon, n);
            net_acl_free(acl);
            return seterr(err, "invalid_argument", "out of memory");
        }
    }
    net_share_cfg_free(c);
    c->acl = canon;
    c->n_acl = n;
    if (acl_out) *acl_out = acl;
    else net_acl_free(acl);
    return 0;
}

static int host_member(const app_jv *v, char *host, size_t cap)
{
    if (v->type != 's') return -1;
    if (v->len >= cap || memchr(v->str, 0, v->len)) {
        snprintf(host, cap, "invalid"); /* not an IP literal: refused by validation with Go's message */
        return 0;
    }
    memcpy(host, v->str, v->len);
    host[v->len] = 0;
    return 0;
}

int net_validate_listener_map(const app_jv *obj, unsigned admin_port, net_listener_cfg *out, net_err *err)
{
    net_listener_default(out);
    for (const app_jv *m = obj->child; m; m = m->next) {
        static const char *const keys[] = {"enabled", "host", "port", "max_upload_bytes", "allowed_hosts", "tls_cert", "tls_key"};
        size_t k = 0;
        while (k < 7 && (strlen(keys[k]) != m->key_len || memcmp(keys[k], m->key, m->key_len))) k++;
        if (k == 7) {
            char msg[600];
            app_buf b = {0};
            app_buf_put(&b, m->key, m->key_len);
            app_buf_put(&b, "", 1);
            snprintf(msg, sizeof msg, "unknown field: %s", b.failed ? "?" : b.p);
            app_buf_free(&b);
            return INVALID(msg);
        }
        if (k >= 5 && !(m->type == 'n' || (m->type == 's' && m->len == 0)))
            return INVALID("TLS is not supported: the user API is plain HTTP");
    }
    const app_jv *v;
    long long n;
    if ((v = app_json_get(obj, "enabled"))) {
        if (v->type != 'b') return INVALID("enabled must be a boolean");
        out->enabled = v->boolean;
    }
    if ((v = app_json_get(obj, "host")) && host_member(v, out->host, sizeof out->host) != 0)
        return INVALID("host must be an IP address literal");
    if ((v = app_json_get(obj, "port"))) {
        if (!app_json_int(v, &n)) return INVALID("port must be 1-65535");
        out->port = n;
    }
    if ((v = app_json_get(obj, "max_upload_bytes"))) {
        if (!app_json_int(v, &n)) return INVALID("max_upload_bytes out of range");
        out->max_upload_bytes = n;
    }
    if ((v = app_json_get(obj, "allowed_hosts"))) {
        if (v->type != 'a') return INVALID("allowed_hosts must be a list of hostnames");
        if (v->count && !(out->allowed_hosts = calloc(v->count, sizeof(char *)))) return INVALID("out of memory");
        for (const app_jv *it = v->child; it; it = it->next) {
            if (it->type != 's' || it->len == 0 || it->len > NET_ALLOWED_HOST_MAX || memchr(it->str, 0, it->len)) {
                net_listener_cfg_free(out);
                return INVALID("allowed_hosts must be a list of hostnames");
            }
            if (!(out->allowed_hosts[out->n_allowed] = dupn(it->str, it->len))) {
                net_listener_cfg_free(out);
                return INVALID("out of memory");
            }
            out->n_allowed++;
        }
    }
    if (net_validate_listener(out, admin_port, err) != 0) {
        net_listener_cfg_free(out);
        return -1;
    }
    return 0;
}

int net_validate_share_map(const app_jv *obj, unsigned admin_port, net_share_cfg *out, net_err *err)
{
    net_share_default(out);
    for (const app_jv *m = obj->child; m; m = m->next) {
        static const char *const keys[] = {"enabled", "host", "port", "writable", "backend", "acl"};
        size_t k = 0;
        while (k < 6 && (strlen(keys[k]) != m->key_len || memcmp(keys[k], m->key, m->key_len))) k++;
        if (k == 6) {
            char msg[600];
            app_buf b = {0};
            app_buf_put(&b, m->key, m->key_len);
            app_buf_put(&b, "", 1);
            snprintf(msg, sizeof msg, "unknown field: %s", b.failed ? "?" : b.p);
            app_buf_free(&b);
            return INVALID(msg);
        }
    }
    const app_jv *v;
    long long n;
    if ((v = app_json_get(obj, "enabled"))) {
        if (v->type != 'b') return INVALID("enabled must be a boolean");
        out->enabled = v->boolean;
    }
    if ((v = app_json_get(obj, "writable"))) {
        if (v->type != 'b') return INVALID("writable must be a boolean");
        out->writable = v->boolean;
    }
    if ((v = app_json_get(obj, "host")) && host_member(v, out->host, sizeof out->host) != 0)
        return INVALID("host must be an IP address literal");
    if ((v = app_json_get(obj, "port"))) {
        if (!app_json_int(v, &n)) return INVALID("port must be 1-65535");
        out->port = n;
    }
    if ((v = app_json_get(obj, "backend"))) {
        if (v->type != 's' || !(v->len == 0 || (v->len == 6 && !memcmp(v->str, "native", 6))))
            return INVALID("backend must be 'native'");
        strcpy(out->backend, "native");
    }
    if ((v = app_json_get(obj, "acl")) && v->type != 'n') {
        if (v->type != 'a') return INVALID("acl must be a list of rules");
        if (v->count > 0 && !(out->acl = calloc(v->count, sizeof *out->acl))) return INVALID("out of memory");
        size_t i = 0;
        for (const app_jv *it = v->child; it; it = it->next, i++) {
            char msg[160];
            if (it->type != 'o') {
                snprintf(msg, sizeof msg, "ACL rule %zu must be an object", i + 1);
                net_share_cfg_free(out);
                return INVALID(msg);
            }
            for (const app_jv *f = it->child; f; f = f->next) {
                if ((f->key_len == 6 && !memcmp(f->key, "client", 6)) || (f->key_len == 3 && !memcmp(f->key, "dir", 3)) ||
                    (f->key_len == 6 && !memcmp(f->key, "access", 6)) || (f->key_len == 4 && !memcmp(f->key, "note", 4)))
                    continue;
                app_buf q = {0};
                net_go_quote(&q, f->key, f->key_len);
                app_buf_put(&q, "", 1);
                snprintf(msg, sizeof msg, "ACL rule %zu: unknown field %.100s", i + 1, q.failed ? "\"?\"" : q.p);
                app_buf_free(&q);
                net_share_cfg_free(out);
                return INVALID(msg);
            }
            const app_jv *c = app_json_get(it, "client"), *d = app_json_get(it, "dir"), *a = app_json_get(it, "access"),
                         *nt = app_json_get(it, "note");
            if (!c || c->type != 's' || !d || d->type != 's' || !a || a->type != 's') {
                snprintf(msg, sizeof msg, "ACL rule %zu: client, dir, and access must be strings", i + 1);
                net_share_cfg_free(out);
                return INVALID(msg);
            }
            if (nt && nt->type != 'n' && nt->type != 's') {
                snprintf(msg, sizeof msg, "ACL rule %zu: note must be a string", i + 1);
                net_share_cfg_free(out);
                return INVALID(msg);
            }
            net_acl_input *r = &out->acl[out->n_acl++];
            if (!(r->client = dupn(c->str, c->len)) || !(r->dir = dupn(d->str, d->len)) || !(r->access = dupn(a->str, a->len)) ||
                (nt && nt->type == 's' && !(r->note = dupn(nt->str, nt->len)))) {
                net_share_cfg_free(out);
                return INVALID("out of memory");
            }
            r->client_len = c->len;
            r->dir_len = d->len;
            r->access_len = a->len;
            r->note_len = nt && nt->type == 's' ? nt->len : 0;
        }
    }
    if (net_validate_share(out, admin_port, NULL, err) != 0) {
        net_share_cfg_free(out);
        return -1;
    }
    return 0;
}

/* ---- views ------------------------------------------------------------------------------------------ */

void net_listener_cfg_json(app_buf *b, const net_listener_cfg *c)
{
    app_buf_printf(b, "{\"enabled\":%s,\"host\":", c->enabled ? "true" : "false");
    net_json_str(b, c->host, strlen(c->host));
    app_buf_printf(b, ",\"port\":%lld,\"max_upload_bytes\":%lld,\"allowed_hosts\":[", c->port, c->max_upload_bytes);
    for (size_t i = 0; i < c->n_allowed; i++) {
        if (i) app_buf_puts(b, ",");
        net_json_str(b, c->allowed_hosts[i], strlen(c->allowed_hosts[i]));
    }
    app_buf_puts(b, "]}");
}

void net_share_cfg_json(app_buf *b, const net_share_cfg *c)
{
    app_buf_printf(b, "{\"enabled\":%s,\"host\":", c->enabled ? "true" : "false");
    net_json_str(b, c->host, strlen(c->host));
    app_buf_printf(b, ",\"port\":%lld,\"writable\":%s,\"backend\":", c->port, c->writable ? "true" : "false");
    net_json_str(b, c->backend[0] ? c->backend : "native", strlen(c->backend[0] ? c->backend : "native"));
    if (c->n_acl) {
        app_buf_puts(b, ",\"acl\":[");
        for (size_t i = 0; i < c->n_acl; i++) {
            const net_acl_input *r = &c->acl[i];
            app_buf_puts(b, i ? ",{\"client\":" : "{\"client\":");
            net_json_str(b, r->client ? r->client : "", r->client ? r->client_len : 0);
            app_buf_puts(b, ",\"dir\":");
            net_json_str(b, r->dir ? r->dir : "", r->dir ? r->dir_len : 0);
            app_buf_puts(b, ",\"access\":");
            net_json_str(b, r->access ? r->access : "", r->access ? r->access_len : 0);
            if (r->note && r->note_len) {
                app_buf_puts(b, ",\"note\":");
                net_json_str(b, r->note, r->note_len);
            }
            app_buf_puts(b, "}");
        }
        app_buf_puts(b, "]");
    }
    app_buf_puts(b, "}");
}
