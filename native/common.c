/* native/common.c - replies, JSON, fixture checks and the okdiskctl runner shared by the modules.
 * See app.h. */
#include "app.h"
#include "existing.h"
#include "net_service.h"
#include "platform.h"

#include <arpa/inet.h>
#include <ctype.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <poll.h>
#include <signal.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#if !defined(__linux__) && !defined(NATIVE_HAVE_POOL)
/* Mach-O cannot leave an undefined weak symbol unresolved (e.g. net_unit/net_harness without pool_state.c). */
const int pool_uses_app_service = 0;
#endif

#define FIXTURE_MARKER "/.okdisk-insights-pilot"
#define FIXTURE_MAGIC "okdisk-insights-pilot-fixture 1\n"
#define ERR_DETAIL_MAX 500 /* stderr tail reported, as linux/server/cli.go */
#define HEADER_MAX 256

/* ---- replies ------------------------------------------------------------------------------- */

int app_json_n(ok_response *res, int status, const char *json, size_t len)
{
    return ok_res_bytes(res, status, "application/json", json, len);
}

int app_json(ok_response *res, int status, const char *json)
{
    return app_json_n(res, status, json, strlen(json));
}

int app_error(ok_response *res, int status, const char *code, const char *message)
{
    app_buf b = { 0 };
    if (!message || !message[0]) message = code;
    app_buf_puts(&b, "{\"error\":");
    app_buf_jstr(&b, code, strlen(code));
    app_buf_puts(&b, ",\"message\":");
    app_buf_jstr(&b, message, strlen(message));
    app_buf_puts(&b, "}");
    int rc = b.failed ? -1 : app_json_n(res, status, b.p, b.len);
    app_buf_free(&b);
    return rc;
}

int app_require_admin(const ok_request *req, ok_response *res)
{
    char v[HEADER_MAX];
    if (ok_req_header(req, "X-OKDisk-Admin", v, sizeof v) == OK_PARAM_OK && strcmp(v, "1") == 0) return 0;
    app_error(res, 403, "admin_header_required", "API requests must send the header 'X-OKDisk-Admin: 1'");
    return 1;
}

static int loopback_name(const char *raw)
{
    char n[300];
    size_t l = strlen(raw), s = 0;
    if (l >= sizeof n) return 0;
    while (s < l && (raw[s] == '[' || raw[s] == ']' || isspace((unsigned char)raw[s]))) s++;
    while (l > s && (raw[l - 1] == '[' || raw[l - 1] == ']' || isspace((unsigned char)raw[l - 1]))) l--;
    for (size_t i = s; i < l; i++) n[i - s] = (char)tolower((unsigned char)raw[i]);
    n[l - s] = 0;
    if (!strcmp(n, "localhost")) return 1;
    unsigned char a4[4], a6[16];
    if (inet_pton(AF_INET, n, a4) == 1) return a4[0] == 127;
    if (inet_pton(AF_INET6, n, a6) == 1) {
        static const unsigned char lo[16] = { 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1 };
        static const unsigned char mapped[12] = { 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff };
        return !memcmp(a6, lo, 16) || (!memcmp(a6, mapped, 12) && a6[12] == 127);
    }
    return 0;
}

/* The user listener's request on this thread (app.h app_user_listener_enter), or NULL. */
static _Thread_local const net_req *tl_user;

void app_user_listener_enter(const net_req *nr) { tl_user = nr && nr->kind == NET_USER ? nr : NULL; }
void app_user_listener_leave(void) { tl_user = NULL; }

int app_user_gate(const ok_request *req, ok_response *res)
{
    /* On the user listener net_service.c already applied okdiskd's UserAPIHandler gate (Host with
     * allowed_hosts, Origin, Sec-Fetch-Site); the loopback-only rule below is the admin port's. */
    if (tl_user) return 0;
    char h[300], v[256];
    if (ok_req_header(req, "Host", h, sizeof h) != OK_PARAM_OK) h[0] = 0;
    size_t l = strlen(h);
    while (l && isspace((unsigned char)h[l - 1])) h[--l] = 0;
    const char *hs = h;
    while (isspace((unsigned char)*hs)) hs++;
    if (!*hs) return app_error(res, 400, "bad_host", "Host header required") ? -1 : 1;
    char name[300];
    snprintf(name, sizeof name, "%s", hs);
    if (name[0] == '[') {
        char *rb = strchr(name, ']');
        if (rb) rb[1] = 0;
    } else {
        char *colon = strrchr(name, ':');
        if (colon) *colon = 0;
    }
    if (!loopback_name(name)) return app_error(res, 421, "bad_host", "Host not allowed") ? -1 : 1;
    if (ok_req_header(req, "Origin", v, sizeof v) != OK_PARAM_MISSING)
        return app_error(res, 403, "origin_not_allowed", "browser origins are not accepted") ? -1 : 1;
    int r = ok_req_header(req, "Sec-Fetch-Site", v, sizeof v);
    if (r == OK_PARAM_INVALID || r == OK_PARAM_TOO_LONG ||
        (r == OK_PARAM_OK && v[0] && strcmp(v, "none") && strcmp(v, "same-origin")))
        return app_error(res, 403, "cross_site_request", "cross-site browser requests are not accepted") ? -1 : 1;
    return 0;
}

int app_require_writes(const app *a, ok_response *res)
{
    if (app_writes_enabled(a)) return 0;
    return app_error(res, 403, "writes_disabled",
                     "writes through /v1 need the fixture write opt-in (ROOT/" APP_WRITABLE_MARKER ")") ? -1 : 1;
}

#define APP_DEFAULT_MAX_TRANSFERS 8LL
#define APP_DEFAULT_MAX_TEMP_BYTES (8LL << 30)
#define APP_DEFAULT_DISK_RESERVE (256LL << 20)

long long app_max_transfers(const app *a)
{
    return a && a->max_transfers > 0 ? a->max_transfers : APP_DEFAULT_MAX_TRANSFERS;
}

long long app_max_temp_bytes(const app *a)
{
    return a && a->max_temp_bytes > 0 ? a->max_temp_bytes : APP_DEFAULT_MAX_TEMP_BYTES;
}

long long app_disk_reserve(const app *a)
{
    if (!a || !a->has_disk_reserve) return APP_DEFAULT_DISK_RESERVE;
    return a->disk_reserve < 0 ? 0 : a->disk_reserve;
}

long long app_transfer_limit(const app *a)
{
    long long lim = NET_DEFAULT_MAX_UPLOAD;
    if (tl_user && tl_user->max_upload_bytes > 0) {
        lim = tl_user->max_upload_bytes;
    } else if (a && a->existing) {
        lim = a->net ? net_service_user_max_upload(a->net) : NET_DEFAULT_MAX_UPLOAD;
    } else if (a) {
        /* Fixture mode: explicit service.json / PUT /api/listener wins; else explicit --max-upload;
         * else default 1 GiB (Go parity). */
        if (a->net && net_service_has_user_config(a->net))
            lim = net_service_user_max_upload(a->net);
        else if (a->explicit_max_upload && a->host_max_upload > 0)
            lim = (long long)a->host_max_upload;
    }
    unsigned long long ulim = lim > 0 ? (unsigned long long)lim : (unsigned long long)NET_DEFAULT_MAX_UPLOAD;
    unsigned long long ok_cap = (unsigned long long)OK_MAX_UPLOAD;
    if (ulim > ok_cap) ulim = ok_cap;
    unsigned long long tmp_cap = (unsigned long long)app_max_temp_bytes(a);
    if (ulim > tmp_cap) ulim = tmp_cap;
    if (a && !a->existing && a->explicit_max_upload && a->host_max_upload > 0 &&
        ulim > (unsigned long long)a->host_max_upload)
        ulim = (unsigned long long)a->host_max_upload;
    if (ulim > (unsigned long long)LLONG_MAX) ulim = (unsigned long long)LLONG_MAX;
    return ulim ? (long long)ulim : 1;
}

long long app_guarded_write_limit(const app *a)
{
    long long eff = app_transfer_limit(a);
    /* A full-file guarded PATCH reserves both request body and scratch file (2x) in --max-temp-bytes,
     * and okd_capacity subtracts writeScratch from the transfer budget. */
    long long patch_budget = app_max_temp_bytes(a) / 2;
    if (eff > patch_budget) eff = patch_budget;
    return eff;
}

long long app_share_max_bytes(const app *a)
{
    unsigned long long cap = (unsigned long long)OK_MAX_UPLOAD;
    unsigned long long lim =
        a && a->share_max_bytes > 0 ? (unsigned long long)a->share_max_bytes : (unsigned long long)app_max_temp_bytes(a);
    if (lim > cap) lim = cap;
    if (lim > (unsigned long long)LLONG_MAX) lim = (unsigned long long)LLONG_MAX;
    return lim ? (long long)lim : 1;
}

static long long transfer_fs_free(const char *dir)
{
    struct statvfs sv;
    if (!dir || statvfs(dir, &sv) != 0) return -1;
    unsigned long long bs = sv.f_frsize ? sv.f_frsize : sv.f_bsize;
    if (bs && sv.f_bavail > (unsigned long long)LLONG_MAX / bs) return LLONG_MAX;
    return (long long)(sv.f_bavail * bs);
}

static int transfer_check_locked(app *a, const char *dir, long long n, int check_slot, int *status, char *code,
                                 size_t ccap, char *msg, size_t mcap)
{
    long long max_tr = app_max_transfers(a);
    long long max_tmp = app_max_temp_bytes(a);
    long long disk_res = app_disk_reserve(a);
    if (check_slot && a->transfer_active >= max_tr) {
        if (status) *status = 503;
        if (code && ccap) snprintf(code, ccap, "busy");
        if (msg && mcap) snprintf(msg, mcap, "too many concurrent transfers");
        return -1;
    }
    if (n < 0 || a->transfer_reserved > max_tmp || n > max_tmp - a->transfer_reserved) {
        if (status) *status = 503;
        if (code && ccap) snprintf(code, ccap, "busy");
        if (msg && mcap) snprintf(msg, mcap, "temporary space budget exhausted");
        return -1;
    }
    long long fr = transfer_fs_free(dir);
    if (fr >= 0 && (a->transfer_reserved > fr || n > fr - a->transfer_reserved ||
                    fr - a->transfer_reserved - n < disk_res)) {
        if (status) *status = 507;
        if (code && ccap) snprintf(code, ccap, "insufficient_storage");
        if (msg && mcap) snprintf(msg, mcap, "not enough local temp space");
        return -1;
    }
    return 0;
}

int app_transfer_check(app *a, const char *dir, long long bytes, int check_slot, int *status, char *code, size_t ccap,
                       char *msg, size_t mcap)
{
    if (!a) return -1;
    pthread_mutex_lock(&a->mu);
    int rc = transfer_check_locked(a, dir, bytes, check_slot, status, code, ccap, msg, mcap);
    pthread_mutex_unlock(&a->mu);
    return rc;
}

int app_transfer_acquire(app *a, const char *dir, long long bytes, int take_slot, int *status, char *code, size_t ccap,
                         char *msg, size_t mcap)
{
    if (!a) return -1;
    pthread_mutex_lock(&a->mu);
    int rc = transfer_check_locked(a, dir, bytes, take_slot, status, code, ccap, msg, mcap);
    if (rc == 0) {
        if (take_slot) a->transfer_active++;
        a->transfer_reserved += bytes;
    }
    pthread_mutex_unlock(&a->mu);
    return rc;
}

void app_transfer_release(app *a, long long bytes, int release_slot)
{
    if (!a) return;
    pthread_mutex_lock(&a->mu);
    if (release_slot && a->transfer_active > 0) a->transfer_active--;
    if (bytes > 0) {
        a->transfer_reserved -= bytes;
        if (a->transfer_reserved < 0) a->transfer_reserved = 0;
    }
    pthread_mutex_unlock(&a->mu);
}

void app_transfer_capacity_budget(app *a, long long *reserve_out, long long *remaining_out)
{
    long long max_tr = app_max_transfers(a);
    long long max_tmp = app_max_temp_bytes(a);
    long long disk_res = app_disk_reserve(a);
    long long reserve = disk_res, remaining = max_tmp;
    if (a) {
        pthread_mutex_lock(&a->mu);
        reserve = a->transfer_reserved > LLONG_MAX - disk_res ? LLONG_MAX : disk_res + a->transfer_reserved;
        remaining = 0;
        if (a->transfer_active < max_tr) {
            remaining = max_tmp - a->transfer_reserved;
            if (remaining < 0) remaining = 0;
        }
        pthread_mutex_unlock(&a->mu);
    }
    if (reserve_out) *reserve_out = reserve;
    if (remaining_out) *remaining_out = remaining;
}

/* ---- buffer -------------------------------------------------------------------------------- */

static int buf_grow(app_buf *b, size_t extra)
{
    if (b->failed) return -1;
    if (extra > APP_BUF_MAX - b->len) {
        b->failed = 1;
        return -1;
    }
    size_t need = b->len + extra + 1;
    if (need <= b->cap) return 0;
    size_t cap = b->cap ? b->cap : 256;
    while (cap < need) cap = cap > APP_BUF_MAX / 2 ? APP_BUF_MAX + 1 : cap * 2;
    char *p = realloc(b->p, cap);
    if (!p) {
        b->failed = 1;
        return -1;
    }
    b->p = p;
    b->cap = cap;
    return 0;
}

void app_buf_put(app_buf *b, const void *data, size_t n)
{
    if (buf_grow(b, n) != 0) return;
    if (n) memcpy(b->p + b->len, data, n);
    b->len += n;
    b->p[b->len] = '\0';
}

void app_buf_puts(app_buf *b, const char *s)
{
    app_buf_put(b, s, strlen(s));
}

void app_buf_printf(app_buf *b, const char *fmt, ...)
{
    char small[256];
    va_list ap;
    va_start(ap, fmt);
    int n = vsnprintf(small, sizeof small, fmt, ap);
    va_end(ap);
    if (n < 0) {
        b->failed = 1;
        return;
    }
    if ((size_t)n < sizeof small) {
        app_buf_put(b, small, (size_t)n);
        return;
    }
    if (buf_grow(b, (size_t)n) != 0) return;
    va_start(ap, fmt);
    vsnprintf(b->p + b->len, (size_t)n + 1, fmt, ap);
    va_end(ap);
    b->len += (size_t)n;
}

void app_buf_jstr(app_buf *b, const char *s, size_t n)
{
    char *clean = malloc(n + 1);
    if (!clean || n > (APP_BUF_MAX - 3) / 6) {
        free(clean);
        b->failed = 1;
        return;
    }
    if (n) memcpy(clean, s, n);
    clean[n] = '\0';
    app_utf8_sanitize(clean, n);
    char probe[1];
    size_t need = ok_json_escape(probe, sizeof probe, clean, n);
    if (need == (size_t)-1 || buf_grow(b, need + 2) != 0) {
        free(clean);
        b->failed = 1;
        return;
    }
    b->p[b->len++] = '"';
    ok_json_escape(b->p + b->len, need + 1, clean, n);
    b->len += need;
    b->p[b->len++] = '"';
    b->p[b->len] = '\0';
    free(clean);
}

void app_buf_free(app_buf *b)
{
    free(b->p);
    memset(b, 0, sizeof *b);
}

/* ---- UTF-8 ----------------------------------------------------------------------------------- */

/* Length of the valid UTF-8 sequence at s (strict: no overlongs, surrogates or > U+10FFFF), or 0. */
static size_t utf8_seq(const unsigned char *s, size_t n)
{
    unsigned c = s[0];
    if (c < 0x80) return 1;
    size_t len;
    unsigned min;
    if (c >= 0xc2 && c <= 0xdf) len = 2, min = 0x80;
    else if (c >= 0xe0 && c <= 0xef) len = 3, min = 0x800;
    else if (c >= 0xf0 && c <= 0xf4) len = 4, min = 0x10000;
    else return 0;
    if (n < len) return 0;
    unsigned cp = c & (len == 2 ? 0x1f : len == 3 ? 0x0f : 0x07);
    for (size_t i = 1; i < len; i++) {
        if ((s[i] & 0xc0) != 0x80) return 0;
        cp = (cp << 6) | (s[i] & 0x3f);
    }
    if (cp < min || cp > 0x10ffff || (cp >= 0xd800 && cp <= 0xdfff)) return 0;
    return len;
}

void app_utf8_sanitize(char *s, size_t len)
{
    size_t i = 0;
    while (i < len) {
        size_t k = utf8_seq((const unsigned char *)s + i, len - i);
        if (!k) {
            s[i++] = '?';
        } else {
            i += k;
        }
    }
}

int app_utf8_valid(const char *s, size_t len)
{
    for (size_t i = 0, k; i < len; i += k)
        if (!(k = utf8_seq((const unsigned char *)s + i, len - i))) return 0;
    return 1;
}

double app_now(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_REALTIME, &ts);
    return (double)ts.tv_sec + (double)ts.tv_nsec / 1e9;
}

/* ---- JSON reader ----------------------------------------------------------------------------- */

typedef struct jp {
    const char *s;
    size_t n, i;
    int depth;
} jp;

static void jp_ws(jp *p)
{
    while (p->i < p->n && (p->s[p->i] == ' ' || p->s[p->i] == '\t' || p->s[p->i] == '\n' || p->s[p->i] == '\r'))
        p->i++;
}

static int hexv(char c)
{
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

static int jp_hex4(jp *p, unsigned *out)
{
    if (p->n - p->i < 4) return -1;
    unsigned v = 0;
    for (int k = 0; k < 4; k++) {
        int h = hexv(p->s[p->i + (size_t)k]);
        if (h < 0) return -1;
        v = (v << 4) | (unsigned)h;
    }
    p->i += 4;
    *out = v;
    return 0;
}

static size_t put_utf8(char *d, unsigned cp)
{
    if (cp < 0x80) {
        d[0] = (char)cp;
        return 1;
    }
    if (cp < 0x800) {
        d[0] = (char)(0xc0 | (cp >> 6));
        d[1] = (char)(0x80 | (cp & 0x3f));
        return 2;
    }
    if (cp < 0x10000) {
        d[0] = (char)(0xe0 | (cp >> 12));
        d[1] = (char)(0x80 | ((cp >> 6) & 0x3f));
        d[2] = (char)(0x80 | (cp & 0x3f));
        return 3;
    }
    d[0] = (char)(0xf0 | (cp >> 18));
    d[1] = (char)(0x80 | ((cp >> 12) & 0x3f));
    d[2] = (char)(0x80 | ((cp >> 6) & 0x3f));
    d[3] = (char)(0x80 | (cp & 0x3f));
    return 4;
}

/* A string at p->i (the opening quote); decoded into a new buffer. */
static int jp_string(jp *p, char **out, size_t *out_len)
{
    size_t start = ++p->i, j = start;
    /* First pass: find the end and validate; decoded length <= raw length. */
    while (j < p->n && p->s[j] != '"') {
        unsigned char c = (unsigned char)p->s[j];
        if (c < 0x20) return -1;
        if (c == '\\') {
            j += 2;
            continue;
        }
        size_t k = utf8_seq((const unsigned char *)p->s + j, p->n - j);
        if (!k) return -1;
        j += k;
    }
    if (j >= p->n) return -1;
    char *d = malloc(j - start + 1);
    if (!d) return -1;
    size_t o = 0;
    while (p->i < j) {
        char c = p->s[p->i];
        if (c != '\\') {
            d[o++] = c;
            p->i++;
            continue;
        }
        if (++p->i >= j) goto bad;
        c = p->s[p->i++];
        switch (c) {
        case '"': d[o++] = '"'; break;
        case '\\': d[o++] = '\\'; break;
        case '/': d[o++] = '/'; break;
        case 'b': d[o++] = '\b'; break;
        case 'f': d[o++] = '\f'; break;
        case 'n': d[o++] = '\n'; break;
        case 'r': d[o++] = '\r'; break;
        case 't': d[o++] = '\t'; break;
        case 'u': {
            unsigned cp, lo;
            if (jp_hex4(p, &cp) != 0) goto bad;
            if (cp >= 0xd800 && cp <= 0xdbff) {
                if (p->i + 6 > j || p->s[p->i] != '\\' || p->s[p->i + 1] != 'u') goto bad;
                p->i += 2;
                if (jp_hex4(p, &lo) != 0 || lo < 0xdc00 || lo > 0xdfff) goto bad;
                cp = 0x10000 + ((cp - 0xd800) << 10) + (lo - 0xdc00);
            } else if (cp >= 0xdc00 && cp <= 0xdfff) {
                goto bad;
            }
            o += put_utf8(d + o, cp);
            break;
        }
        default: goto bad;
        }
    }
    if (p->i != j) goto bad; /* an escape ran past the closing quote */
    p->i = j + 1;
    d[o] = '\0';
    *out = d;
    *out_len = o;
    return 0;
bad:
    free(d);
    return -1;
}

static int jp_number(jp *p)
{
    size_t i = p->i;
    if (i < p->n && p->s[i] == '-') i++;
    if (i >= p->n) return -1;
    if (p->s[i] == '0') {
        i++;
    } else if (p->s[i] >= '1' && p->s[i] <= '9') {
        while (i < p->n && p->s[i] >= '0' && p->s[i] <= '9') i++;
    } else {
        return -1;
    }
    if (i < p->n && p->s[i] == '.') {
        size_t d = ++i;
        while (i < p->n && p->s[i] >= '0' && p->s[i] <= '9') i++;
        if (i == d) return -1;
    }
    if (i < p->n && (p->s[i] == 'e' || p->s[i] == 'E')) {
        i++;
        if (i < p->n && (p->s[i] == '+' || p->s[i] == '-')) i++;
        size_t d = i;
        while (i < p->n && p->s[i] >= '0' && p->s[i] <= '9') i++;
        if (i == d) return -1;
    }
    p->i = i;
    return 0;
}

static int jp_lit(jp *p, const char *w)
{
    size_t k = strlen(w);
    if (p->n - p->i < k || memcmp(p->s + p->i, w, k) != 0) return -1;
    p->i += k;
    return 0;
}

static app_jv *jp_value(jp *p)
{
    jp_ws(p);
    if (p->i >= p->n) return NULL;
    app_jv *v = calloc(1, sizeof *v);
    if (!v) return NULL;
    v->raw = p->s + p->i;
    size_t start = p->i;
    char c = p->s[p->i];
    if (c == '{' || c == '[') {
        int obj = c == '{';
        app_jv **tail = &v->child;
        v->type = obj ? 'o' : 'a';
        if (++p->depth > APP_JSON_MAX_DEPTH) goto bad;
        p->i++;
        jp_ws(p);
        if (p->i < p->n && p->s[p->i] == (obj ? '}' : ']')) {
            p->i++;
        } else {
            for (;;) {
                char *key = NULL;
                size_t key_len = 0;
                if (obj) {
                    jp_ws(p);
                    if (p->i >= p->n || p->s[p->i] != '"' || jp_string(p, &key, &key_len) != 0) goto bad;
                    jp_ws(p);
                    if (p->i >= p->n || p->s[p->i] != ':') {
                        free(key);
                        goto bad;
                    }
                    p->i++;
                }
                app_jv *kid = jp_value(p);
                if (!kid) {
                    free(key);
                    goto bad;
                }
                kid->key = key;
                kid->key_len = key_len;
                *tail = kid;
                tail = &kid->next;
                v->count++;
                jp_ws(p);
                if (p->i < p->n && p->s[p->i] == ',') {
                    p->i++;
                    continue;
                }
                if (p->i < p->n && p->s[p->i] == (obj ? '}' : ']')) {
                    p->i++;
                    break;
                }
                goto bad;
            }
        }
        p->depth--;
    } else if (c == '"') {
        v->type = 's';
        if (jp_string(p, &v->str, &v->len) != 0) goto bad;
    } else if (c == 't' || c == 'f') {
        v->type = 'b';
        v->boolean = c == 't';
        if (jp_lit(p, c == 't' ? "true" : "false") != 0) goto bad;
    } else if (c == 'n') {
        v->type = 'n';
        if (jp_lit(p, "null") != 0) goto bad;
    } else {
        v->type = 'd';
        if (jp_number(p) != 0) goto bad;
    }
    v->raw_len = p->i - start;
    return v;
bad:
    app_json_free(v);
    return NULL;
}

static app_jv *parse_copy(const char *s, size_t len, size_t *end, int all)
{
    char *text = malloc(len + 1);
    if (!text) return NULL;
    if (len) memcpy(text, s, len);
    text[len] = '\0';
    jp p = { text, len, 0, 0 };
    app_jv *v = jp_value(&p);
    if (v && all) {
        jp_ws(&p);
        if (p.i != len) {
            app_json_free(v);
            v = NULL;
        }
    }
    if (!v) {
        free(text);
        return NULL;
    }
    v->text_ = text;
    if (end) *end = p.i;
    return v;
}

app_jv *app_json_parse(const char *s, size_t len, size_t *end)
{
    return parse_copy(s, len, end, 0);
}

app_jv *app_json_parse_all(const char *s, size_t len)
{
    return parse_copy(s, len, NULL, 1);
}

void app_json_free(app_jv *v)
{
    while (v) {
        app_jv *next = v->next;
        app_json_free(v->child);
        free(v->str);
        free(v->key);
        free(v->text_);
        free(v);
        v = next;
    }
}

const app_jv *app_json_get(const app_jv *obj, const char *key)
{
    const app_jv *found = NULL;
    size_t k = strlen(key);
    if (!obj || obj->type != 'o') return NULL;
    for (const app_jv *m = obj->child; m; m = m->next)
        if (m->key_len == k && memcmp(m->key, key, k) == 0) found = m;
    return found;
}

int app_json_int(const app_jv *v, long long *out)
{
    char tmp[32];
    if (!v || v->type != 'd' || v->raw_len >= sizeof tmp) return 0;
    for (size_t i = 0; i < v->raw_len; i++)
        if (v->raw[i] == '.' || v->raw[i] == 'e' || v->raw[i] == 'E') return 0;
    memcpy(tmp, v->raw, v->raw_len);
    tmp[v->raw_len] = '\0';
    errno = 0;
    char *end;
    long long n = strtoll(tmp, &end, 10);
    if (errno || *end) return 0;
    *out = n;
    return 1;
}

/* ---- fixture and paths ----------------------------------------------------------------------- */

int app_canonical_dir(const char *path)
{
    char prefix[PATH_MAX];
    struct stat st;
    size_t n = strlen(path);
    if (path[0] != '/' || n < 2 || n >= sizeof prefix) return 0;
    for (size_t i = 1; i <= n; i++) {
        if (path[i] != '/' && path[i] != '\0') continue;
        size_t start = i - 1;
        while (start > 0 && path[start] != '/') start--;
        size_t len = i - start - 1;
        if (len == 0 || (len == 1 && path[start + 1] == '.') ||
            (len == 2 && path[start + 1] == '.' && path[start + 2] == '.'))
            return 0;
        memcpy(prefix, path, i);
        prefix[i] = '\0';
        if (lstat(prefix, &st) != 0 || !S_ISDIR(st.st_mode)) return 0;
    }
    return 1;
}

int app_store_path_ok(const app *a, const char *p, size_t n)
{
    if (a->existing) return existing_store_path_ok(a, p, n);
    size_t sl = strlen(a->stores);
    if (n != strlen(p) || n <= sl + 1 || n >= PATH_MAX) return 0;
    if (memcmp(p, a->stores, sl) != 0 || p[sl] != '/') return 0;
    return app_canonical_dir(p);
}

/* A store path the catalog may hold: canonical form strictly below ROOT/stores, and every
 * component that exists is a real directory (a store may be offline: missing components are fine). */
static int confined_store(const app *a, const char *p, size_t n)
{
    char prefix[PATH_MAX];
    struct stat st;
    if (a->existing) return existing_store_ok(a, p, n);
    size_t sl = strlen(a->stores);
    if (n != strlen(p) || n <= sl + 1 || n >= PATH_MAX || memcmp(p, a->stores, sl) != 0 || p[sl] != '/') return 0;
    int missing = 0;
    for (size_t i = sl + 1, start = sl; i <= n; i++) {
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

int app_catalog_check(app *a, app_cli_res *r, char *why, size_t cap)
{
    app_cli_opts o = { .timeout_ms = a->cli_timeout_ms, .out_max = OK_MAX_BYTES, .cancel_fd = -1 };
    why[0] = '\0';
    if (app_cli(a, &o, "status", NULL, 0, r) != 0) {
        snprintf(why, cap, "cannot read the catalog (%s): %s", r->code, r->msg);
        return -1;
    }
    const app_jv *stores = app_json_get(r->doc, "stores");
    if (!stores || stores->type != 'a') {
        snprintf(why, cap, "okdiskctl status did not list the stores");
        return 1;
    }
    for (const app_jv *s = stores->child; s; s = s->next) {
        const app_jv *path = app_json_get(s, "path");
        if (!path || path->type != 's' || !confined_store(a, path->str, path->len)) {
            if (a->existing)
                snprintf(why, cap,
                         "the catalog references a store this daemon does not accept (not canonical, a symlink "
                         "component, or overlapping the state or service directory): %s",
                         path && path->type == 's' ? path->str : "(no path)");
            else
                snprintf(why, cap, "the catalog references a store outside %s: %s", a->stores,
                         path && path->type == 's' ? path->str : "(no path)");
            return 1;
        }
    }
    return 0;
}

static int private_dir(const char *path, struct stat *st)
{
    return lstat(path, st) == 0 && S_ISDIR(st->st_mode) && st->st_uid == geteuid() &&
           (st->st_mode & (S_IWGRP | S_IWOTH)) == 0;
}

static int why_fail(char *why, size_t cap, const char *what, const char *path)
{
    snprintf(why, cap, "%s: %s", what, path);
    return -1;
}

/* One marker file: regular, owned by this user (and not group/other-writable when strict),
 * opened without following a symlink, whose whole content is `line`. */
static int marker_is(const char *root, const char *name, const char *line, int strict)
{
    char p[PATH_MAX], buf[128];
    int n = snprintf(p, sizeof p, "%s/%s", root, name);
    if (n < 0 || (size_t)n >= sizeof p) return 0;
    int fd = open(p, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC | O_NOCTTY);
    if (fd < 0) return 0;
    struct stat st;
    size_t want = strlen(line);
    int ok = fstat(fd, &st) == 0 && S_ISREG(st.st_mode) && st.st_uid == geteuid() &&
             (!strict || !(st.st_mode & 022)) && (size_t)st.st_size == want && want <= sizeof buf;
    if (ok) {
        ssize_t r = pread(fd, buf, sizeof buf, 0);
        ok = r == (ssize_t)want && !memcmp(buf, line, want);
    }
    close(fd);
    return ok;
}

int app_writes_enabled(const app *a)
{
    /* On the user listener: its policy (net_dir_access: rw unless the daemon is read-only now). */
    if (tl_user) return net_dir_access(tl_user, NULL) == NET_RW;
    /* Existing mode: no fixture opt-in exists; the share and the user listener bring their own
     * policy (service.json through net_service). */
    if (!a || a->existing) return 0;
    if (!a->root || !a->state || a->root[0] != '/') return 0;
    size_t n = strlen(a->root);
    if (strncmp(a->state, a->root, n) || strcmp(a->state + n, "/state")) return 0;
    char *real = realpath(a->root, NULL);
    int canon = real && !strcmp(real, a->root);
    free(real);
    if (!canon) return 0;
    struct stat st;
    if (lstat(a->root, &st) != 0 || !S_ISDIR(st.st_mode) || st.st_uid != geteuid() || (st.st_mode & 022)) return 0;
    if (lstat(a->state, &st) != 0 || !S_ISDIR(st.st_mode) || st.st_uid != geteuid()) return 0;
    return marker_is(a->root, &FIXTURE_MARKER[1], FIXTURE_MAGIC, 0) &&
           marker_is(a->root, APP_WRITABLE_MARKER, APP_WRITABLE_LINE, 1);
}

int app_check_fixture(app *a, int first, char *why, size_t cap)
{
    struct stat rs, ss, ws, ms;
    char marker[PATH_MAX], magic[sizeof FIXTURE_MAGIC];
    if (a->existing) return existing_check(a, first, why, cap);
    if (!app_canonical_dir(a->root))
        return why_fail(why, cap, "fixture root is not a canonical path without symlinks", a->root);
    if (!private_dir(a->root, &rs))
        return why_fail(why, cap, "fixture root is not a private directory owned by this user", a->root);
    if (!private_dir(a->state, &ss))
        return why_fail(why, cap, "fixture state is not a private directory owned by this user", a->state);
    if (a->work && !private_dir(a->work, &ws))
        return why_fail(why, cap, "daemon directory is not a private directory owned by this user", a->work);
    if (snprintf(marker, sizeof marker, "%s" FIXTURE_MARKER, a->root) >= (int)sizeof marker)
        return why_fail(why, cap, "fixture path too long", a->root);
    int fd = open(marker, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC);
    if (fd < 0) return why_fail(why, cap, "not a pilot fixture (missing marker)", marker);
    ssize_t n = -1;
    if (fstat(fd, &ms) == 0 && S_ISREG(ms.st_mode) && ms.st_size == (off_t)(sizeof magic - 1))
        n = read(fd, magic, sizeof magic);
    close(fd);
    if (n != (ssize_t)(sizeof magic - 1) || memcmp(magic, FIXTURE_MAGIC, sizeof magic - 1) != 0)
        return why_fail(why, cap, "not a pilot fixture (bad marker)", marker);
    if (first) {
        a->root_dev = rs.st_dev, a->root_ino = rs.st_ino;
        a->state_dev = ss.st_dev, a->state_ino = ss.st_ino;
        if (a->work) a->work_dev = ws.st_dev, a->work_ino = ws.st_ino;
    } else if (rs.st_dev != a->root_dev || rs.st_ino != a->root_ino || ss.st_dev != a->state_dev ||
               ss.st_ino != a->state_ino ||
               (a->work && (ws.st_dev != a->work_dev || ws.st_ino != a->work_ino))) {
        return why_fail(why, cap, "fixture was replaced after startup", a->root);
    }
    return 0;
}

/* ---- okdiskctl runner ------------------------------------------------------------------------ */

typedef enum {
    RUN_EXITED,
    RUN_SPAWN_FAILED,
    RUN_TIMEOUT,
    RUN_TOO_LARGE,
    RUN_IO_ERROR,
    RUN_CANCELLED
} run_status;

typedef struct run {
    run_status status;
    int exit_code, err;
    char *out;
    size_t out_len;
    char tail[APP_CLI_ERR_TAIL + 1];
    size_t tail_len;
    char line[APP_CLI_ERR_TAIL + 1]; /* pending stderr line (progress mode) */
    size_t line_len;
} run;

static char *const env_plain[] = { "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "LC_ALL=C.UTF-8", NULL };
static char *const env_progress[] = { "PATH=/usr/bin:/bin", "LANG=C.UTF-8", "LC_ALL=C.UTF-8", "OKDISK_PROGRESS=1",
                                      NULL };

static long long mono_ms(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (long long)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

#if defined(__APPLE__)
static int spawn(char *const argv[], char *const envp[], pid_t *pid, int *out_r, int *err_r)
{
    return nat_spawn_darwin(argv, envp, pid, out_r, err_r);
}
#else
/* Close-on-exec pipe with both ends above 2 (the child's dup2 onto 1 and 2 never hits one). */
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

/* Forked child: async-signal-safe calls only, all signals blocked until execve. */
static _Noreturn void child_exec(char *const argv[], char *const envp[], int out_w, int err_w, int errw,
                                 pid_t parent)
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
    execve(argv[0], argv, envp);
fail:
    e = errno ? errno : EINVAL;
    while (write(errw, &e, sizeof e) < 0 && errno == EINTR) {
    }
    _exit(127);
}

static int spawn(char *const argv[], char *const envp[], pid_t *pid, int *out_r, int *err_r)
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
    if (c == 0) child_exec(argv, envp, out[1], err[1], ep[1], parent);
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

static void keep_tail(run *r, const char *buf, size_t n)
{
    if (n >= APP_CLI_ERR_TAIL) {
        memcpy(r->tail, buf + n - APP_CLI_ERR_TAIL, APP_CLI_ERR_TAIL);
        r->tail_len = APP_CLI_ERR_TAIL;
    } else {
        if (r->tail_len + n > APP_CLI_ERR_TAIL) {
            size_t drop = r->tail_len + n - APP_CLI_ERR_TAIL;
            memmove(r->tail, r->tail + drop, r->tail_len - drop);
            r->tail_len -= drop;
        }
        memcpy(r->tail + r->tail_len, buf, n);
        r->tail_len += n;
    }
    r->tail[r->tail_len] = '\0';
}

#define PROGRESS_PREFIX "@OKD_PROGRESS "

/* One complete stderr line (without '\n') in progress mode: progress lines go to the callback
 * (Go: consumed, never part of stderr), others to the tail with their newline. */
static void stderr_line(run *r, const app_cli_opts *o, const char *s, size_t n, int newline)
{
    size_t k = n;
    if (k && s[k - 1] == '\r') k--;
    if (k >= sizeof PROGRESS_PREFIX - 1 && memcmp(s, PROGRESS_PREFIX, sizeof PROGRESS_PREFIX - 1) == 0) {
        o->on_progress(o->ctx, s + sizeof PROGRESS_PREFIX - 1, k - (sizeof PROGRESS_PREFIX - 1));
        return;
    }
    keep_tail(r, s, n);
    if (newline) keep_tail(r, "\n", 1);
}

static void stderr_bytes(run *r, const app_cli_opts *o, const char *buf, size_t n)
{
    if (!o->on_progress) {
        keep_tail(r, buf, n);
        return;
    }
    for (size_t i = 0; i < n; i++) {
        if (buf[i] == '\n') {
            stderr_line(r, o, r->line, r->line_len, 1);
            r->line_len = 0;
        } else if (r->line_len == APP_CLI_ERR_TAIL) { /* overlong line: plain stderr (Go: same) */
            keep_tail(r, r->line, r->line_len);
            r->line[0] = buf[i];
            r->line_len = 1;
        } else {
            r->line[r->line_len++] = buf[i];
        }
    }
}

/* 1 once the child has exited (not reaped, so its pid and group id stay reserved), *code set. */
static int child_exited(pid_t pid, int *code)
{
    siginfo_t si;
    memset(&si, 0, sizeof si);
    if (waitid(P_PID, (id_t)pid, &si, WEXITED | WNOHANG | WNOWAIT) != 0 || si.si_pid != pid) return 0;
    *code = si.si_code == CLD_EXITED ? si.si_status : -si.si_status;
    return 1;
}

/* Wait for the exit until deadline (-1 = none) or cancel_fd turns readable. 1 = exited,
 * 0 = deadline, 2 = cancelled. Sleeps on a pidfd; falls back to a short backoff. */
static int wait_exit(pid_t pid, long long deadline, int cancel_fd, int *code)
{
    int pfd = nat_pidfd_open(pid);
    for (long us = 100;; us = us < 5000 ? us * 2 : 5000) {
        if (child_exited(pid, code)) {
            if (pfd >= 0) close(pfd);
            return 1;
        }
        long long left = deadline < 0 ? 60000 : deadline - mono_ms();
        if (left <= 0) break;
        struct pollfd p[2];
        nfds_t np = 0;
        if (pfd >= 0) p[np++] = (struct pollfd){ .fd = pfd, .events = POLLIN };
        if (cancel_fd >= 0) p[np++] = (struct pollfd){ .fd = cancel_fd, .events = POLLIN };
        int ms = pfd >= 0 ? (left > 60000 ? 60000 : (int)left) : (int)(us / 1000 + 1);
        if (ms > left) ms = (int)left;
        int pr = poll(p, np, ms);
        if (pr > 0 && cancel_fd >= 0 && (p[np - 1].revents & (POLLIN | POLLHUP))) {
            if (pfd >= 0) close(pfd);
            return 2;
        }
    }
    if (pfd >= 0) close(pfd);
    return child_exited(pid, code);
}

/* Read whatever is ready on the CLI's stdout (fds[0]) and stderr (fds[1]) among pfd[0..n). */
static void pump(struct pollfd *pfd, nfds_t n, int fds[2], int *open_n, run *r, const app_cli_opts *o,
                 size_t out_max)
{
    char ebuf[4096];
    for (nfds_t k = 0; k < n && r->status == RUN_EXITED; k++) {
        if (!pfd[k].revents) continue;
        int is_out = pfd[k].fd == fds[0];
        ssize_t got = is_out ? read(pfd[k].fd, r->out + r->out_len, out_max + 1 - r->out_len)
                             : read(pfd[k].fd, ebuf, sizeof ebuf);
        if (got < 0) {
            if (errno == EINTR || errno == EAGAIN) continue;
            r->status = RUN_IO_ERROR;
            r->err = errno;
        } else if (got == 0) {
            close(pfd[k].fd);
            fds[is_out ? 0 : 1] = -1;
            (*open_n)--;
            if (!is_out && o->on_progress && r->line_len) {
                stderr_line(r, o, r->line, r->line_len, 0);
                r->line_len = 0;
            }
        } else if (is_out) {
            r->out_len += (size_t)got;
            if (r->out_len > out_max) r->status = RUN_TOO_LARGE;
        } else {
            stderr_bytes(r, o, ebuf, (size_t)got);
        }
    }
}

static int run_cli(char *const argv[], const app_cli_opts *o, run *r)
{
    struct pollfd pfd[3];
    int fds[2] = { -1, -1 }, open_n = 2, code = 0;
    long long deadline = o->timeout_ms ? mono_ms() + o->timeout_ms : -1;
    size_t out_max = o->out_max ? o->out_max : OK_MAX_BYTES;
    pid_t pid = -1;

    if (!(r->out = malloc(out_max + 1))) {
        r->status = RUN_SPAWN_FAILED;
        r->err = ENOMEM;
        return -1;
    }
    r->out[0] = '\0';
    if ((r->err = spawn(argv, o->on_progress ? env_progress : env_plain, &pid, &fds[0], &fds[1])) != 0) {
        r->status = RUN_SPAWN_FAILED;
        return -1;
    }
    r->status = RUN_EXITED;

    for (;;) {
        long long left = deadline < 0 ? 60000 : deadline - mono_ms();
        if (left <= 0) {
            r->status = RUN_TIMEOUT;
            break;
        }
        if (open_n == 0) {
            int w = wait_exit(pid, deadline, o->cancel_fd, &code);
            if (w == 0) r->status = RUN_TIMEOUT;
            if (w == 2) r->status = RUN_CANCELLED;
            break;
        }
        nfds_t n = 0;
        for (int i = 0; i < 2; i++)
            if (fds[i] >= 0) pfd[n++] = (struct pollfd){ .fd = fds[i], .events = POLLIN };
        nfds_t cancel_at = n;
        if (o->cancel_fd >= 0) pfd[n++] = (struct pollfd){ .fd = o->cancel_fd, .events = POLLIN };
        int pr = poll(pfd, n, left > 60000 ? 60000 : (int)left);
        if (pr < 0) {
            if (errno == EINTR) continue;
            r->status = RUN_IO_ERROR;
            r->err = errno;
            break;
        }
        if (o->cancel_fd >= 0 && (pfd[cancel_at].revents & (POLLIN | POLLHUP))) {
            r->status = RUN_CANCELLED;
            break;
        }
        pump(pfd, cancel_at, fds, &open_n, r, o, out_max);
        if (r->status != RUN_EXITED) break;
    }

    if (r->status == RUN_CANCELLED) { /* graceful: SIGTERM, then SIGKILL after 2 s */
        kill(-pid, SIGTERM);
        /* Keep reading while the CLI stops: one that had already committed its change exits 0
         * with its result, and that outcome must win over the cancel (the change happened). */
        long long grace = mono_ms() + 2000;
        r->status = RUN_EXITED;
        while (open_n > 0 && r->status == RUN_EXITED) {
            long long left = grace - mono_ms();
            if (left <= 0) break;
            nfds_t n = 0;
            for (int i = 0; i < 2; i++)
                if (fds[i] >= 0) pfd[n++] = (struct pollfd){ .fd = fds[i], .events = POLLIN };
            int pr = poll(pfd, n, (int)left);
            if (pr < 0 && errno != EINTR) break;
            if (pr > 0) pump(pfd, n, fds, &open_n, r, o, out_max);
        }
        int drained = open_n == 0 && r->status == RUN_EXITED;
        for (int i = 0; i < 2; i++)
            if (fds[i] >= 0) {
                close(fds[i]);
                fds[i] = -1;
            }
        int exited = wait_exit(pid, grace, -1, &code) == 1;
        r->status = drained && exited && code == 0 ? RUN_EXITED : RUN_CANCELLED;
    }
    kill(-pid, SIGKILL);
    while (waitpid(pid, NULL, 0) < 0 && errno == EINTR) {
    }
    for (int i = 0; i < 2; i++)
        if (fds[i] >= 0) close(fds[i]);
    if (r->status != RUN_EXITED) {
        r->out_len = 0;
        r->out[0] = '\0';
        return -1;
    }
    r->exit_code = code;
    r->out[r->out_len] = '\0';
    return 0;
}

static int is_ws(char c)
{
    return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f';
}

/* Go parseCLIOutput: the first JSON value of the trimmed text if it is an object, else the last
 * line starting with '{' whose first value is an object. Sets *obj and *len and returns the parse. */
static app_jv *parse_cli_output(const char *s, size_t n, const char **obj, size_t *len)
{
    while (n && is_ws(*s)) s++, n--;
    while (n && is_ws(s[n - 1])) n--;
    if (!n) return NULL;
    app_jv *v = app_json_parse(s, n, NULL);
    if (v && v->type == 'o') {
        *obj = v->raw;
        *len = v->raw_len;
        return v;
    }
    app_json_free(v);
    size_t end = n;
    for (;;) {
        size_t start = end;
        while (start > 0 && s[start - 1] != '\n') start--;
        const char *l = s + start;
        size_t ln = end - start;
        while (ln && is_ws(*l)) l++, ln--;
        if (ln && *l == '{') {
            v = app_json_parse(l, ln, NULL);
            if (v && v->type == 'o') {
                *obj = v->raw;
                *len = v->raw_len;
                return v;
            }
            app_json_free(v);
        }
        if (start == 0) return NULL;
        end = start - 1;
    }
}

static void set_code(app_cli_res *r, const char *code, const char *msg)
{
    snprintf(r->code, sizeof r->code, "%s", code);
    free(r->msg);
    r->msg = strdup(msg);
}

/* The CLI's own error object: code from "error", message per CliError.Error(). */
static void set_payload_error(app_cli_res *r, const app_jv *err)
{
    const app_jv *m = app_json_get(r->doc, "message");
    snprintf(r->code, sizeof r->code, "%.*s", (int)err->len, err->str);
    if (strlen(r->code) != err->len) snprintf(r->code, sizeof r->code, "cli_failed"); /* NUL or too long */
    free(r->msg);
    r->msg = strdup(m && m->type == 's' && m->len ? m->str : r->code);
}

int app_cli(const app *a, const app_cli_opts *o, const char *cmd, const char *const *args, size_t nargs,
            app_cli_res *r)
{
    struct stat st;
    char **argv = NULL;
    char detail[ERR_DETAIL_MAX + 1];
    run *rr = NULL;
    int rc = -1;

    memset(r, 0, sizeof *r);
    if (stat(a->cli, &st) != 0 || !S_ISREG(st.st_mode) || !(st.st_mode & 0111)) {
        char m[600];
        snprintf(m, sizeof m, "okdiskctl not found at %s", a->cli);
        set_code(r, "cli_unavailable", m);
        return -1;
    }
    if (!(argv = calloc(nargs + 5, sizeof *argv)) || !(rr = calloc(1, sizeof *rr))) {
        set_code(r, "cli_unavailable", strerror(ENOMEM));
        goto done;
    }
    argv[0] = (char *)a->cli;
    argv[1] = "--state";
    argv[2] = (char *)a->state;
    argv[3] = (char *)cmd;
    for (size_t i = 0; i < nargs; i++) argv[4 + i] = (char *)args[i];

    if (run_cli(argv, o, rr) != 0) {
        char m[160];
        switch (rr->status) {
        case RUN_TIMEOUT:
            snprintf(m, sizeof m, "okdiskctl %s timed out", cmd);
            set_code(r, "timeout", m);
            break;
        case RUN_CANCELLED:
            snprintf(m, sizeof m, "okdiskctl %s cancelled", cmd);
            set_code(r, "cancelled", m);
            break;
        case RUN_TOO_LARGE: set_code(r, "cli_output_too_large", "CLI output exceeded the limit"); break;
        default: set_code(r, "cli_unavailable", strerror(rr->err)); break;
        }
        goto done;
    }
    r->exit_code = rr->exit_code;
    r->out_ = rr->out;
    rr->out = NULL;
    r->doc = parse_cli_output(r->out_, rr->out_len, &r->obj, &r->obj_len);
    const app_jv *err = app_json_get(r->doc, "error");
    int has_error = err && err->type == 's' && err->len;
    if (rr->exit_code != 0) {
        if (has_error) {
            set_payload_error(r, err);
            goto done;
        }
        /* cli_failed: the trimmed stderr tail, last 500 bytes */
        size_t e = rr->tail_len;
        const char *t = rr->tail;
        while (e && is_ws(t[e - 1])) e--;
        while (e && is_ws(*t)) t++, e--;
        if (e > ERR_DETAIL_MAX) t += e - ERR_DETAIL_MAX, e = ERR_DETAIL_MAX;
        memcpy(detail, t, e);
        detail[e] = '\0';
        app_utf8_sanitize(detail, e);
        app_json_free(r->doc);
        r->doc = NULL;
        app_buf b = { 0 };
        app_buf_printf(&b, "{\"error\":\"cli_failed\",\"exit_code\":%d,\"message\":", rr->exit_code);
        app_buf_jstr(&b, detail, e);
        app_buf_puts(&b, "}");
        if (b.failed) {
            app_buf_free(&b);
            set_code(r, "cli_failed", detail);
            r->obj = NULL;
            goto done;
        }
        r->payload_ = b.p;
        r->obj = b.p;
        r->obj_len = b.len;
        r->doc = app_json_parse_all(b.p, b.len);
        set_code(r, "cli_failed", detail);
        goto done;
    }
    if (!r->doc) {
        static const char bad[] = "{\"error\":\"cli_bad_output\",\"message\":\"CLI did not print a JSON object\"}";
        r->obj = bad;
        r->obj_len = sizeof bad - 1;
        r->doc = app_json_parse_all(bad, sizeof bad - 1);
        set_code(r, "cli_bad_output", "CLI did not print a JSON object");
        goto done;
    }
    if (has_error) {
        set_payload_error(r, err);
        goto done;
    }
    r->ok = 1;
    rc = 0;
done:
    if (!r->ok && !r->code[0]) set_code(r, "cli_unavailable", "cannot run okdiskctl");
    if (!r->ok && !r->msg) r->msg = strdup(r->code);
    if (rr) free(rr->out);
    free(rr);
    free(argv);
    return rc;
}

void app_cli_free(app_cli_res *r)
{
    app_json_free(r->doc);
    free(r->out_);
    free(r->payload_);
    free(r->msg);
    memset(r, 0, sizeof *r);
}

/* ---- error mapping (linux/server/cli.go) ------------------------------------------------------ */

static int in_list(const char *code, const char *const *list)
{
    for (; *list; list++)
        if (!strcmp(code, *list)) return 1;
    return 0;
}

int app_status_for_code(const char *code)
{
    static const char *const unavailable[] = { "replica_unavailable", "replica_stale", "insufficient_stores",
                                               "locked", "in_doubt", "frozen", "read_only", "not_initialized",
                                               "timeout", "cli_unavailable", "busy", "staging_unenforceable",
                                               NULL };
    static const char *const storage[] = { "no_space", "staging_limit", NULL };
    static const char *const conflict[] = { "exists", "not_empty", "is_directory", "not_directory", "conflict",
                                            "idempotency_conflict", "plan_invalid", "plan_stale",
                                            "candidate_invalid", "regression_refused", "unprovable", NULL };
    static const char *const bad[] = { "usage", "invalid_argument", "invalid_path", "unsafe_path", NULL };
    if (in_list(code, unavailable)) return 503;
    if (in_list(code, storage)) return 507;
    if (!strcmp(code, "not_found")) return 404;
    if (in_list(code, conflict)) return 409;
    if (!strcmp(code, "precondition_failed") || !strcmp(code, "not_sync")) return 412;
    if (!strcmp(code, "too_large")) return 413;
    if (in_list(code, bad)) return 400;
    return 500;
}

int app_cli_http_error(ok_response *res, const app_cli_res *r)
{
    /* Go's map is encoded with sorted keys: cause, error, generation, message, purged, txid. */
    static const char *const order[] = { "cause", "error", "generation", "message", "purged", "txid" };
    app_buf b = { 0 };
    int first = 1;
    app_buf_puts(&b, "{");
    for (size_t i = 0; i < sizeof order / sizeof order[0]; i++) {
        const char *k = order[i];
        if (!strcmp(k, "error") || !strcmp(k, "message")) {
            const char *v = !strcmp(k, "error") ? r->code : (r->msg && r->msg[0] ? r->msg : r->code);
            app_buf_printf(&b, "%s\"%s\":", first ? "" : ",", k);
            app_buf_jstr(&b, v, strlen(v));
            first = 0;
            continue;
        }
        const app_jv *v = app_json_get(r->doc, k);
        if (!v || (v->type != 's' && v->type != 'd')) continue;
        app_buf_printf(&b, "%s\"%s\":", first ? "" : ",", k);
        app_buf_put(&b, v->raw, v->raw_len);
        first = 0;
    }
    app_buf_puts(&b, "}");
    int status = app_status_for_code(r->code);
    int rc = b.failed ? -1 : app_json_n(res, status, b.p, b.len);
    app_buf_free(&b);
    if (rc == 0 && status == 503 && strcmp(r->code, "read_only") && strcmp(r->code, "not_initialized") &&
        strcmp(r->code, "staging_unenforceable"))
        rc = ok_res_header(res, "Retry-After", "30") ? -1 : 0; /* Go noRetryCodes */
    return rc;
}
