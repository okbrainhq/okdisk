/* net_config.h - SERVICE_DIR/service.json of linux/server/config.go (version 2) and the listener /
 * share validation of linux/server/listener.go and share.go, for okdisk-native.
 *
 * File format, defaults, legacy migration (admin.token, version, user_tokens, TLS keys), the
 * lenient typed reader (wrong-typed members are ignored, numbers are float64 as encoding/json
 * reads them into map[string]any) and the MarshalIndent output are Go's; see native/LISTENERS.md
 * for the few deliberate differences. No globals: every function works on caller-owned values. */
#ifndef OKDISK_NATIVE_NET_CONFIG_H
#define OKDISK_NATIVE_NET_CONFIG_H

#include "net_acl.h"

#include <stddef.h>

#define NET_CONFIG_VERSION 2
#define NET_CONFIG_FILE "service.json"
#define NET_LEGACY_TOKEN "admin.token"
#define NET_LEGACY_NOTICE                                                                                          \
    "The user API listener was disabled during the upgrade: earlier versions required bearer tokens, which no "  \
    "longer exist. Re-enable it here when you are ready."
#define NET_DEFAULT_MAX_UPLOAD (1024LL * 1024 * 1024) /* 1 GiB (DefaultMaxUpload) */
#define NET_MAX_UPLOAD_CAP (1LL << 40)                /* 1 TiB (MaxUploadCap) */
#define NET_USER_DEFAULT_PORT 8771
#define NET_SHARE_DEFAULT_PORT 8773
#define NET_HOST_MAX 254       /* Go strings are unbounded; longer hosts are not IP literals anyway */
#define NET_ALLOWED_HOST_MAX 253
#define NET_CONFIG_FILE_MAX (4u << 20) /* service.json larger than this is refused (Go: no limit) */

typedef struct net_listener_cfg {
    int enabled;
    char host[NET_HOST_MAX + 1]; /* as stored; canonical after validation */
    long long port;
    long long max_upload_bytes;
    char **allowed_hosts; /* owned; never NULL after init (Go marshals [] , never null) */
    size_t n_allowed;
} net_listener_cfg;

typedef struct net_share_cfg {
    int enabled;
    char host[NET_HOST_MAX + 1];
    long long port;
    int writable;
    char backend[16]; /* "" (not stored: omitted from the file) or "native" (also any other stored string up to 15 bytes) */
    net_acl_input *acl; /* owned strings; rules as stored (n_acl == 0: omitted) */
    size_t n_acl;
} net_share_cfg;

typedef struct net_stored {
    int version;
    net_listener_cfg user;
    net_share_cfg share;
    char *notice; /* NULL or "" = omitted */
} net_stored;

/* An error of the listener/share API (Go ListenerError): code + message. */
typedef struct net_err {
    char code[32];
    char msg[1024];
} net_err;

void net_listener_default(net_listener_cfg *c); /* disabled, 127.0.0.1:8771, 1 GiB, [] */
void net_share_default(net_share_cfg *c);       /* disabled, 127.0.0.1:8773, read-only, "native" */
void net_listener_cfg_free(net_listener_cfg *c);
void net_share_cfg_free(net_share_cfg *c);
int net_listener_cfg_copy(net_listener_cfg *dst, const net_listener_cfg *src); /* 0 / -1 ENOMEM */
int net_share_cfg_copy(net_share_cfg *dst, const net_share_cfg *src);
void net_stored_free(net_stored *s);

/* The loaded service config (ServiceConfig): data + the migration facts of NewServiceConfig. */
typedef struct net_config_file {
    char *dir;  /* SERVICE_DIR (absolute; not created here: the caller owns and locks it) */
    char *path; /* SERVICE_DIR/service.json */
    net_stored data;
    char *migration_error; /* NULL or "could not save migrated service config: ..." */
    int dropped_tls;
    int has_file; /* 1 when service.json existed at open or was written */
} net_config_file;

/* NewServiceConfig: read SERVICE_DIR/service.json (missing = defaults), migrate a legacy file or
 * an admin.token (rewrite, user listener disabled with NET_LEGACY_NOTICE, admin.token removed),
 * drop tls_cert/tls_key (rewrite). service_dir must be an absolute, existing directory (not a
 * symlink); it is chmod 0700 as Go does. 0 = ok; -1 = refused (unreadable, not JSON, not an
 * object: Go exits 2) with the reason in why. Messages go to stderr with the okdisk-native prefix. */
int net_config_open(net_config_file *f, const char *service_dir, char *why, size_t cap);
void net_config_close(net_config_file *f);
/* SetListener / SetShare: write the whole file (temp + fchmod 0600 + fsync + rename + dir fsync)
 * and adopt it. SetListener clears the notice. On failure memory keeps the old data; when the
 * rename happened but the directory fsync failed, the old content is written back (as Go's
 * SetShare; Go's SetListener does not, see LISTENERS.md). 0, or -1 with "could not save ...". */
int net_config_set_listener(net_config_file *f, const net_listener_cfg *c, char *why, size_t cap);
int net_config_set_share(net_config_file *f, const net_share_cfg *c, char *why, size_t cap);
/* MarshalIndent(storedConfig, "", "  ") (no trailing newline). Malloc'd, NUL-terminated; NULL on ENOMEM. */
char *net_stored_marshal(const net_stored *s, size_t *len);
/* Parse a service.json text with Go's lenient rules (exposed for tests). 0 = ok, -1 = error (why).
 * *legacy = the file is not current (Go's `!current`, before the admin.token check). */
int net_stored_parse(const char *text, size_t len, net_stored *out, int *legacy, int *dropped_tls, char *why,
                     size_t cap);

/* ---- validation (listener.go / share.go) ---------------------------------------------------------- */

struct app_jv;
/* ValidateListenerMap / ValidateShareMap on a parsed JSON object (admin PUT body; numbers with
 * UseNumber semantics: integer literals only). 0 = ok (out filled and canonical), -1 = err set. */
int net_validate_listener_map(const struct app_jv *obj, unsigned admin_port, net_listener_cfg *out, net_err *err);
int net_validate_share_map(const struct app_jv *obj, unsigned admin_port, net_share_cfg *out, net_err *err);
/* ValidateListenerConfig / ValidateShareConfig in place (canonical host, lower-case hosts, parsed
 * ACL rules replaced by their canonical form). *acl_out (optional) gets the compiled ACL. */
int net_validate_listener(net_listener_cfg *c, unsigned admin_port, net_err *err);
int net_validate_share(net_share_cfg *c, unsigned admin_port, net_acl **acl_out, net_err *err);

/* JSON of the public views (keys as Go marshals them). */
struct app_buf;
void net_listener_cfg_json(struct app_buf *b, const net_listener_cfg *c); /* ListenerConfig */
void net_share_cfg_json(struct app_buf *b, const net_share_cfg *c);       /* ShareConfig (backend "" shown as "native") */

#endif
