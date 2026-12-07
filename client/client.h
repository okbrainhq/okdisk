#ifndef OKDISK_CLIENT_H
#define OKDISK_CLIENT_H

#include <arpa/inet.h>
#include <limits.h>
#include <signal.h>
#include <stdbool.h>
#include <stdatomic.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <sys/socket.h>

enum { DEFAULT_PORT = 8772, REMOTE_MAX = 1024, DIR_LEN = 32 };
struct endpoint {
    char ip[INET6_ADDRSTRLEN];
    unsigned port;
    struct sockaddr_storage address;
    socklen_t length;
};
extern unsigned local_port;
extern atomic_bool stopping;
extern char mutation_token[65];

uint64_t now_ms(void);
int wait_fd(int fd, short events, uint64_t deadline);
int nonblocking(int fd);
bool number(const char *s, uint64_t max, uint64_t *result);
bool valid_utf8(const char *s);
bool dir_id(const char *s);
bool remote_path(char *s, bool browse);
bool decode(char *out, size_t cap, const char *s, bool form, bool no_encoded_slash);
void encode(char *out, const char *s, bool keep_slash);
void json_string(FILE *f, const char *s);
bool endpoint_parse(struct endpoint *out, const char *host, const char *port);
struct endpoint endpoint_get(void);
bool endpoint_save(const struct endpoint *ep);
int stage_open(void);

void serve(int fd);
void mounts_init(const char *worker);
void mounts_tick(void);
int mounts_shutdown(void);
void mounts_json(FILE *f);
int mount_start(const struct endpoint *ep, const char *dir, const char *path,
                const char *point, unsigned *id, const char **error);
int mount_stop(unsigned id, const char **error);

#endif
