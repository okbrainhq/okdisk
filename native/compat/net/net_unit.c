/* net_unit.c - C side of the Go compatibility check (native/compat/net/run.sh).
 *
 *   net_unit golden < cases.txt         prints one line per case, the format of golden/main.go
 *   net_unit authorize SCRATCH_DIR PORT  share authorisation matrix on a real 127.0.0.1 listener
 *                                        (in-process peers via net_req_for_test; exit 1 on failure)
 */
#include "app.h"
#include "net_acl.h"
#include "net_config.h"
#include "net_json.h"
#include "net_service.h"

#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <unistd.h>

#define ADMIN_PORT 8770

static void out_buf(app_buf *b)
{
    if (b->failed) {
        puts("<buffer failed>");
        exit(2);
    }
    fwrite(b->p, 1, b->len, stdout);
}

static const char *lvl(net_access a)
{
    return a == NET_RW ? "rw" : a == NET_RO ? "ro" : "none";
}

static const char *tf(int v)
{
    return v ? "true" : "false";
}

static void ip_case(const app_jv *v, app_buf *b)
{
    net_ip ip;
    if (net_ip_parse(v->str, v->len, &ip) != 0) {
        app_buf_puts(b, "err");
        return;
    }
    net_ip u = net_ip_unmap(ip);
    char t[NET_IP_TEXT], ut[NET_IP_TEXT];
    net_ip_format(&ip, t);
    net_ip_format(&u, ut);
    app_buf_printf(b, "ok %s unmap=%s lo=%s unspec=%s 4in6=%s", t, ut, tf(net_ip_is_loopback(&u)), tf(net_ip_is_unspecified(&u)),
                   tf(net_ip_is_4in6(&ip)));
}

static void prefix_case(const app_jv *v, app_buf *b)
{
    net_prefix p;
    if (net_prefix_parse(v->str, v->len, &p) != 0) {
        app_buf_puts(b, "err");
        return;
    }
    int m = net_ip_is_4in6(&p.ip);
    net_prefix_mask(&p);
    char t[NET_IP_TEXT];
    net_ip_format(&p.ip, t);
    app_buf_printf(b, "ok %s/%d 4in6=%s", t, p.bits, tf(m));
}

static net_acl_input *rules_of(const app_jv *arr, size_t *n)
{
    *n = arr && arr->type == 'a' ? arr->count : 0;
    net_acl_input *r = calloc(*n ? *n : 1, sizeof *r);
    size_t i = 0;
    for (const app_jv *it = arr ? arr->child : NULL; it; it = it->next, i++) {
        const app_jv *f;
#define S(name)                                                                                    \
    if ((f = app_json_get(it, #name)) && f->type == 's') r[i].name = f->str, r[i].name##_len = f->len; \
    else r[i].name = "", r[i].name##_len = 0;
        S(client) S(dir) S(access) S(note)
#undef S
    }
    return r;
}

static void acl_case(const app_jv *v, app_buf *b)
{
    size_t n;
    net_acl_input *in = rules_of(app_json_get(v, "rules"), &n);
    net_acl *acl;
    char err[1024];
    if (net_acl_parse(in, n, &acl, err, sizeof err) != 0) {
        app_buf_printf(b, "err %s", err);
        free(in);
        return;
    }
    free(in);
    app_buf_printf(b, "ok len=%zu write=%s rules=", net_acl_len(acl), tf(net_acl_has_any_write(acl)));
    if (!net_acl_len(acl)) app_buf_puts(b, "null");
    else {
        app_buf_puts(b, "[");
        for (size_t i = 0; i < net_acl_len(acl); i++) {
            const net_acl_rule *r = net_acl_rule_at(acl, i);
            app_buf_puts(b, i ? ",{\"client\":" : "{\"client\":");
            net_json_str(b, r->client, strlen(r->client));
            app_buf_puts(b, ",\"dir\":");
            net_json_str(b, r->dir, strlen(r->dir));
            app_buf_puts(b, ",\"access\":");
            net_json_str(b, r->access, strlen(r->access));
            if (r->note[0]) {
                app_buf_puts(b, ",\"note\":");
                net_json_str(b, r->note, strlen(r->note));
            }
            app_buf_puts(b, "}");
        }
        app_buf_puts(b, "]");
    }
    const app_jv *live = app_json_get(v, "live"), *qs = app_json_get(v, "queries");
    char(*ids)[33] = calloc(live->count ? live->count : 1, 33);
    size_t k = 0;
    for (const app_jv *it = live->child; it; it = it->next) snprintf(ids[k++], 33, "%s", it->str);
    for (const app_jv *q = qs->child; q; q = q->next) {
        const app_jv *ipv = q->child, *dv = ipv->next;
        net_ip ip;
        if (net_ip_parse(ipv->str, ipv->len, &ip) != 0) {
            app_buf_puts(b, " | bad query");
            continue;
        }
        int r, w;
        net_acl_root_summary(acl, &ip, (const char(*)[33])ids, k, &r, &w);
        app_buf_printf(b, " | %s %s=%s may=%s root=%s,%s", ipv->str, dv->str, lvl(net_acl_eval(acl, &ip, dv->str)),
                       tf(net_acl_may_access_any(acl, &ip)), tf(r), tf(w));
    }
    free(ids);
    net_acl_free(acl);
}

static void listener_case(const char *text, size_t len, app_buf *b)
{
    app_jv *o = app_json_parse_all(text, len);
    net_listener_cfg c;
    net_err e;
    if (net_validate_listener_map(o, ADMIN_PORT, &c, &e) != 0) app_buf_printf(b, "err %s %s", e.code, e.msg);
    else {
        app_buf_puts(b, "ok ");
        net_listener_cfg_json(b, &c);
        net_listener_cfg_free(&c);
    }
    app_json_free(o);
}

static void share_case(const char *text, size_t len, app_buf *b)
{
    app_jv *o = app_json_parse_all(text, len);
    net_share_cfg c;
    net_err e;
    if (net_validate_share_map(o, ADMIN_PORT, &c, &e) != 0) app_buf_printf(b, "err %s %s", e.code, e.msg);
    else {
        app_buf_puts(b, "ok ");
        net_share_cfg_json(b, &c);
        net_share_cfg_free(&c);
    }
    app_json_free(o);
}

static int write_file(const char *path, const char *data, size_t len)
{
    FILE *f = fopen(path, "w");
    if (!f) return -1;
    fwrite(data, 1, len, f);
    return fclose(f);
}

static void load_case(const char *scratch, int n, const app_jv *v, app_buf *b)
{
    char dir[4096], path[4200], tok[4200];
    snprintf(dir, sizeof dir, "%s/%d", scratch, n);
    mkdir(dir, 0700);
    snprintf(path, sizeof path, "%s/service.json", dir);
    snprintf(tok, sizeof tok, "%s/admin.token", dir);
    const app_jv *text = app_json_get(v, "text"), *miss = app_json_get(v, "missing"), *token = app_json_get(v, "token");
    if (!miss->boolean) write_file(path, text->str, text->len);
    if (token->boolean) write_file(tok, "t", 1);
    net_config_file f;
    char why[1024];
    fflush(stderr);
    if (net_config_open(&f, dir, why, sizeof why) != 0) {
        app_buf_puts(b, "err");
        return;
    }
    const app_jv *sl = app_json_get(v, "set_listener"), *ss = app_json_get(v, "set_share");
    app_buf_puts(b, "ok");
    net_err e;
    if (sl && sl->type == 'o') {
        net_listener_cfg c;
        if (net_validate_listener_map(sl, ADMIN_PORT, &c, &e) != 0 || net_config_set_listener(&f, &c, why, sizeof why) != 0) {
            app_buf_puts(b, " SET FAILED");
        }
        net_listener_cfg_free(&c);
        app_buf_puts(b, " set_listener");
    }
    if (ss && ss->type == 'o') {
        net_share_cfg c;
        if (net_validate_share_map(ss, ADMIN_PORT, &c, &e) != 0 || net_config_set_share(&f, &c, why, sizeof why) != 0)
            app_buf_puts(b, " SET FAILED");
        net_share_cfg_free(&c);
        app_buf_puts(b, " set_share");
    }
    struct stat st;
    app_buf_printf(b, " token=%s migration_error=%s notice=", tf(lstat(tok, &st) == 0), tf(f.migration_error != NULL));
    if (f.data.notice && f.data.notice[0]) net_json_str(b, f.data.notice, strlen(f.data.notice));
    else app_buf_puts(b, "\"\"");
    app_buf_puts(b, " listener=");
    net_listener_cfg_json(b, &f.data.user);
    app_buf_puts(b, " share=");
    net_share_cfg_json(b, &f.data.share);
    app_buf_puts(b, " file=");
    FILE *fp = fopen(path, "r");
    if (!fp) net_json_str(b, "<missing>", 9);
    else {
        char *data = malloc(1 << 20);
        size_t got = fread(data, 1, 1 << 20, fp);
        fclose(fp);
        net_json_str(b, data, got);
        free(data);
    }
    net_config_close(&f);
}

static int golden(void)
{
    char tmpl[] = "/tmp/net-unit-XXXXXX";
    char *scratch = mkdtemp(tmpl);
    if (!scratch) return 2;
    size_t cap = 1 << 20;
    char *line = malloc(cap);
    int n = 0;
    while (fgets(line, (int)cap, stdin)) {
        size_t l = strlen(line);
        if (l && line[l - 1] == '\n') line[--l] = 0;
        char *tab = strchr(line, '\t');
        if (!tab) continue;
        *tab = 0;
        const char *kind = line, *payload = tab + 1;
        app_jv *v = app_json_parse_all(payload, strlen(payload));
        if (!v) {
            fprintf(stderr, "bad case line %d\n", n + 1);
            return 2;
        }
        n++;
        app_buf b = {0};
        app_buf_printf(&b, "%d %s ", n, kind);
        if (!strcmp(kind, "ip")) ip_case(v, &b);
        else if (!strcmp(kind, "prefix")) prefix_case(v, &b);
        else if (!strcmp(kind, "acl")) acl_case(v, &b);
        else if (!strcmp(kind, "listener")) listener_case(payload, strlen(payload), &b);
        else if (!strcmp(kind, "listener_raw")) listener_case(v->str, v->len, &b);
        else if (!strcmp(kind, "share")) share_case(payload, strlen(payload), &b);
        else if (!strcmp(kind, "load")) load_case(scratch, n, v, &b);
        app_buf_puts(&b, "\n");
        out_buf(&b);
        app_buf_free(&b);
        app_json_free(v);
    }
    free(line);
    char cmd[256];
    snprintf(cmd, sizeof cmd, "rm -rf '%s'", scratch);
    return system(cmd) == 0 ? 0 : 2;
}

/* ---- authorisation matrix ---------------------------------------------------------------------- */

#define D1 "0123456789abcdef0123456789abcdef" /* "photos" */
#define D2 "fedcba9876543210fedcba9876543210" /* "music" */
#define P1 "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" /* shared directory "pool" */

static int fake_resolve(void *ctx, const char *top, net_top *out)
{
    (void)ctx;
    memset(out, 0, sizeof *out);
    if (!strcmp(top, "photos")) strcpy(out->id, D1);
    else if (!strcmp(top, "music")) strcpy(out->id, D2);
    else if (!strcmp(top, "pool")) out->is_pool = 1, strcpy(out->id, P1);
    else if (!strcmp(top, "broken-pool")) return out->is_pool = 1, 500;
    else if (!strcmp(top, "broken")) return 503;
    else return 404;
    return 0;
}

static int fake_root(void *ctx, char (**ids)[33], size_t *n)
{
    (void)ctx;
    *ids = calloc(3, 33);
    strcpy((*ids)[0], D1);
    strcpy((*ids)[1], D2);
    strcpy((*ids)[2], P1);
    *n = 3;
    return 0;
}

static int fails;
#define EXPECT(cond, ...)                                                                          \
    do {                                                                                           \
        if (!(cond)) {                                                                             \
            fails++;                                                                               \
            printf("FAIL %s:%d: ", __FILE__, __LINE__);                                            \
            printf(__VA_ARGS__);                                                                   \
            printf("\n");                                                                          \
        }                                                                                          \
    } while (0)

/* The admin handler needs a host request, so the matrix writes service.json and reopens instead. */
static net_service *open_with(const char *dir, const char *share_json, unsigned admin_port)
{
    char path[4200];
    snprintf(path, sizeof path, "%s/service.json", dir);
    if (write_file(path, share_json, strlen(share_json)) != 0) return NULL;
    net_hooks h = {.resolve_top = fake_resolve, .root_ids = fake_root};
    net_options o = {.service_dir = dir, .workers = 1};
    net_service *s;
    char why[1024];
    if (net_service_open(&s, &o, &h, why, sizeof why) != 0) {
        printf("open: %s\n", why);
        return NULL;
    }
    net_service_start(s, admin_port);
    return s;
}

static int az(net_service *s, const char *peer, int writes_ok, const char *top, int mutation, net_auth *a)
{
    net_req nr;
    net_ip ip;
    int has = peer && net_ip_parse(peer, strlen(peer), &ip) == 0;
    if (net_req_for_test(s, NET_SHARE, has ? &ip : NULL, writes_ok, &nr) != 0) return -1;
    int st = net_share_authorize(&nr, top, mutation, a);
    net_req_release(&nr);
    return st;
}

static net_access dl(net_service *s, const char *peer, int writes_ok, const char *id)
{
    net_req nr;
    net_ip ip;
    int has = peer && net_ip_parse(peer, strlen(peer), &ip) == 0;
    if (net_req_for_test(s, NET_SHARE, has ? &ip : NULL, writes_ok, &nr) != 0) return (net_access)-1;
    net_access l = net_dir_access(&nr, id);
    net_req_release(&nr);
    return l;
}

static int authorize(const char *dir, unsigned port)
{
    char cfg[4096];
    net_auth a;
    /* 1. no ACL, read-only */
    snprintf(cfg, sizeof cfg, "{\"version\":2,\"share\":{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":%u}}", port);
    net_service *s = open_with(dir, cfg, 1);
    if (!s) return 1;
    EXPECT(az(s, NULL, 1, NULL, 0, &a) == 0 && a.access == NET_RO && !a.root_rw, "ro root read");
    EXPECT(az(s, NULL, 1, "photos", 1, &a) == 405, "ro mutation 405");
    EXPECT(az(s, NULL, 1, "photos", 0, &a) == 0 && a.has_top && !strcmp(a.top.id, D1), "ro top resolved");
    EXPECT(az(s, NULL, 1, "nope", 0, &a) == 0 && !a.has_top, "ro unknown top passes (404 later)");
    EXPECT(az(s, NULL, 1, "broken", 0, &a) == 503, "ro engine error");
    EXPECT(dl(s, NULL, 1, D1) == NET_RO, "ro dir level");
    net_service_close(s);

    /* 2. no ACL, writable; read-only fallback when writes are not possible */
    snprintf(cfg, sizeof cfg, "{\"version\":2,\"share\":{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":%u,\"writable\":true}}", port);
    if (!(s = open_with(dir, cfg, 1))) return 1;
    EXPECT(az(s, NULL, 1, "photos", 1, &a) == 0 && a.access == NET_RW, "rw mutation");
    EXPECT(az(s, NULL, 0, "photos", 1, &a) == 405 && a.access == NET_RO, "rw share read-only fallback 405");
    EXPECT(dl(s, NULL, 0, D1) == NET_RO && dl(s, NULL, 1, D1) == NET_RW, "rw dir level clamp");
    {
        net_req nr;
        net_req_for_test(s, NET_SHARE, NULL, 1, &nr);
        EXPECT(net_share_writable(&nr) == 1, "isWritable");
        EXPECT(net_req_recheck(&nr) == 0, "recheck current");
        net_req_release(&nr);
        net_req_for_test(s, NET_SHARE, NULL, 0, &nr);
        EXPECT(net_share_writable(&nr) == 0, "isWritable fallback");
        net_req_release(&nr);
    }
    net_service_close(s);

    /* 3. ACL */
    snprintf(cfg, sizeof cfg,
             "{\"version\":2,\"share\":{\"enabled\":true,\"host\":\"127.0.0.1\",\"port\":%u,\"acl\":["
             "{\"client\":\"10.0.0.0/8\",\"dir\":\"*\",\"access\":\"ro\"},"
             "{\"client\":\"10.0.0.5\",\"dir\":\"" D1 "\",\"access\":\"rw\"},"
             "{\"client\":\"10.0.0.5\",\"dir\":\"" P1 "\",\"access\":\"rw\"},"
             "{\"client\":\"10.0.0.9\",\"dir\":\"*\",\"access\":\"none\"},"
             "{\"client\":\"192.168.1.0/24\",\"dir\":\"" D2 "\",\"access\":\"ro\"},"
             "{\"client\":\"172.16.0.1\",\"dir\":\"*\",\"access\":\"rw\"}]}}",
             port);
    if (!(s = open_with(dir, cfg, 1))) return 1;
    EXPECT(az(s, NULL, 1, NULL, 0, &a) == 403, "acl: unknown peer refused (fail closed)");
    EXPECT(az(s, NULL, 1, "photos", 0, &a) == 403, "acl: unknown peer refused on dir");
    EXPECT(dl(s, NULL, 1, D1) == NET_NONE, "acl: unknown peer level none");
    EXPECT(az(s, "8.8.8.8", 1, NULL, 0, &a) == 403, "acl: stranger 403 root");
    EXPECT(az(s, "10.0.0.9", 1, "photos", 0, &a) == 403, "acl: none rule wins (last match)");
    EXPECT(az(s, "10.0.0.7", 1, NULL, 0, &a) == 0 && a.access == NET_RO && !a.root_rw, "acl: ro root");
    EXPECT(az(s, "10.0.0.7", 1, NULL, 1, &a) == 403, "acl: ro root mutation");
    EXPECT(az(s, "10.0.0.7", 1, "photos", 1, &a) == 403, "acl: ro dir mutation");
    EXPECT(az(s, "10.0.0.5", 1, "photos", 1, &a) == 0 && a.access == NET_RW, "acl: rw dir mutation");
    EXPECT(az(s, "10.0.0.5", 0, "photos", 1, &a) == 403 && a.access == NET_RO, "acl: rw clamped by read-only fallback");
    EXPECT(az(s, "10.0.0.5", 1, NULL, 0, &a) == 0 && a.access == NET_RW && !a.root_rw, "acl: root summary rw, root not rw");
    EXPECT(az(s, "10.0.0.5", 1, "music", 1, &a) == 403, "acl: rw elsewhere does not leak");
    EXPECT(az(s, "10.0.0.5", 1, "pool", 1, &a) == 0 && a.top.is_pool && !strcmp(a.top.id, P1), "acl: pool by pool id");
    EXPECT(az(s, "10.0.0.7", 1, "pool", 1, &a) == 403, "acl: pool ro");
    EXPECT(az(s, "192.168.1.20", 1, "music", 0, &a) == 0 && a.access == NET_RO, "acl: specific dir only");
    EXPECT(az(s, "192.168.1.20", 1, "photos", 0, &a) == 403, "acl: other dir hidden");
    EXPECT(az(s, "192.168.1.20", 1, NULL, 0, &a) == 0, "acl: root readable via a specific dir");
    EXPECT(az(s, "192.168.1.20", 1, "nope", 0, &a) == 0, "acl: unknown top readable for a mounted client (404 later)");
    EXPECT(az(s, "192.168.1.20", 1, "nope", 1, &a) == 403, "acl: unknown top mutation needs default rw");
    EXPECT(az(s, "172.16.0.1", 1, "nope", 1, &a) == 0 && !a.root_rw, "acl: default rw new top (root_rw stays 0 as Go)");
    EXPECT(az(s, "172.16.0.1", 1, NULL, 1, &a) == 0 && a.root_rw, "acl: default rw root");
    EXPECT(az(s, "8.8.8.8", 1, "broken-pool", 0, &a) == 403, "acl: stranger, pool error hidden");
    EXPECT(az(s, "192.168.1.20", 1, "broken-pool", 0, &a) == 403, "acl: pool error hidden for a default-none client (Go)");
    EXPECT(az(s, "10.0.0.7", 1, "broken-pool", 0, &a) == 500, "acl: pool error passes for a reader");
    EXPECT(az(s, "10.0.0.7", 1, "broken", 0, &a) == 503, "acl: engine error passes");
    EXPECT(az(s, "::ffff:10.0.0.5", 1, "photos", 1, &a) == 0, "acl: v4-mapped peer unmapped");
    {
        net_req nr;
        net_ip ip;
        net_ip_parse("192.168.1.20", 12, &ip);
        net_req_for_test(s, NET_SHARE, &ip, 1, &nr);
        EXPECT(net_root_child_visible(&nr, D2) && !net_root_child_visible(&nr, D1) && !net_root_child_visible(&nr, P1),
               "acl: root listing filter");
        EXPECT(net_share_writable(&nr) == 1 && net_req_acl_rules(&nr) == 6, "acl: isWritable / rule count");
        net_req_release(&nr);
    }
    net_service_close(s);
    printf("authorize: %s (%d failures)\n", fails ? "FAIL" : "ok", fails);
    return fails ? 1 : 0;
}

int main(int argc, char **argv)
{
    if (argc == 2 && !strcmp(argv[1], "golden")) return golden();
    if (argc == 4 && !strcmp(argv[1], "authorize")) return authorize(argv[2], (unsigned)atoi(argv[3]));
    fprintf(stderr, "usage: net_unit golden < cases.txt | net_unit authorize DIR PORT\n");
    return 2;
}
