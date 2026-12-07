#include "bridge.h"

#include <CoreFoundation/CoreFoundation.h>
#include <objc/message.h>
#include <objc/runtime.h>
#include <arpa/inet.h>
#include <curl/curl.h>
#include <inttypes.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

#define LIST_MAX (8 * 1024 * 1024)
#define ENTRY_MAX 32768

int upstream_init_http(void) { return curl_global_init(CURL_GLOBAL_DEFAULT) == CURLE_OK ? 0 : -1; }
void upstream_cleanup_http(void) { curl_global_cleanup(); }

bool valid_name(const char *s)
{
    size_t n = strlen(s);
    if (!n || n > NAME_MAX_NFS || !strcmp(s, ".") || !strcmp(s, "..")) return false;
    for (size_t i = 0; i < n; i++) {
        unsigned char c = (unsigned char)s[i];
        if (c < 32 || c == 127 || c == '/' || c == '\\') return false;
    }
    CFStringRef str = CFStringCreateWithBytes(NULL, (const UInt8 *)s, (CFIndex)n,
                                             kCFStringEncodingUTF8, false);
    if (!str) return false;
    CFRelease(str);
    return true;
}

bool upstream_init(struct upstream *u, const char *ip, const char *port,
                   const char *dir, const char *path)
{
    unsigned char addr[16];
    bool ipv6 = inet_pton(AF_INET6, ip, addr) == 1;
    if (!ipv6 && inet_pton(AF_INET, ip, addr) != 1) return false;
    if (!*port || strspn(port, "0123456789") != strlen(port) || strlen(port) > 5)
        return false;
    unsigned long p = strtoul(port, NULL, 10);
    if (!p || p > 65535 || strlen(dir) != 32 || strspn(dir, "0123456789abcdef") != 32)
        return false;
    int used = snprintf(u->base, sizeof(u->base), ipv6 ? "http://[%s]:%lu/v1/dirs/%s" :
                        "http://%s:%lu/v1/dirs/%s", ip, p, dir);
    if (used < 0 || (size_t)used >= sizeof(u->base)) return false;

    if (*path == '/') path++;
    size_t n = strlen(path);
    if (n && path[n - 1] == '/') n--;
    if (n > REMOTE_MAX || (n == 0 && *path) || *path == '-') return false;
    memcpy(u->root, path, n);
    u->root[n] = 0;
    if (!n) return true;
    char copy[REMOTE_MAX + 1];
    memcpy(copy, u->root, n + 1);
    char *tail = copy, *part;
    while ((part = strsep(&tail, "/"))) if (!valid_name(part)) return false;
    return true;
}

static void url_for(const struct upstream *u, const char *path, bool bytes, char *url)
{
    static const char hex[] = "0123456789ABCDEF";
    char *out = stpcpy(stpcpy(url, u->base), bytes ? "/files/" : "/browse?path=");
    for (const unsigned char *p = (const unsigned char *)path; *p; p++) {
        unsigned char c = *p;
        if ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
            (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' ||
            (bytes && c == '/')) *out++ = (char)c;
        else { *out++ = '%'; *out++ = hex[c >> 4]; *out++ = hex[c & 15]; }
    }
    *out = 0;
}

static CURL *request(const struct upstream *u, const char *path, bool bytes)
{
    char url[sizeof(u->base) + 16 + 3 * REMOTE_MAX];
    url_for(u, path, bytes, url);
    CURL *curl = curl_easy_init();
    if (!curl) return NULL;
    if (curl_easy_setopt(curl, CURLOPT_URL, url) ||
        curl_easy_setopt(curl, CURLOPT_PROXY, "") ||
        curl_easy_setopt(curl, CURLOPT_FOLLOWLOCATION, 0L) ||
        curl_easy_setopt(curl, CURLOPT_FAILONERROR, 1L) ||
        curl_easy_setopt(curl, CURLOPT_NOSIGNAL, 1L) ||
        curl_easy_setopt(curl, CURLOPT_CONNECTTIMEOUT_MS, 2000L) ||
        curl_easy_setopt(curl, CURLOPT_TIMEOUT_MS, 8000L)) {
        curl_easy_cleanup(curl);
        return NULL;
    }
    return curl;
}

static int http_error(long status)
{
    switch (status) {
    case 401: case 403: return ACCESS;
    case 404: case 410: return NOENT;
    default: return IO;
    }
}

struct buffer { unsigned char *p; size_t len, cap; };

static size_t collect(char *src, size_t unit, size_t count, void *arg)
{
    struct buffer *b = arg;
    size_t n = unit * count;
    if (n > LIST_MAX - b->len) return 0;
    if (b->len + n > b->cap) {
        size_t cap = b->cap ? b->cap : 4096;
        while (cap < b->len + n) cap *= 2;
        void *p = realloc(b->p, cap);
        if (!p) return 0;
        b->p = p;
        b->cap = cap;
    }
    if (n) memcpy(b->p + b->len, src, n);
    b->len += n;
    return n;
}

/* Foundation's JSON parser via the Objective-C runtime, keeping this file C.
 * NSData and the returned collection/scalar types are toll-free bridged. */
static bool is_type(CFTypeRef obj, CFTypeID type) { return obj && CFGetTypeID(obj) == type; }

static bool string(CFTypeRef obj, char *dst, size_t cap)
{
    if (!is_type(obj, CFStringGetTypeID())) return false;
    CFIndex chars = CFStringGetLength(obj), n = 0;
    if (CFStringGetBytes(obj, CFRangeMake(0, chars), kCFStringEncodingUTF8, 0,
                         false, (UInt8 *)dst, (CFIndex)cap - 1, &n) != chars ||
        memchr(dst, 0, (size_t)n)) return false;
    dst[n] = 0;
    return true;
}

static bool nonnegative_int(CFTypeRef obj, int64_t *n)
{
    return is_type(obj, CFNumberGetTypeID()) && !CFNumberIsFloatType(obj) &&
           CFNumberGetValue(obj, kCFNumberSInt64Type, n) && *n >= 0;
}

static uint32_t modified(CFTypeRef obj)
{
    int64_t n;
    if (nonnegative_int(obj, &n) && n <= UINT32_MAX)
        return (uint32_t)n;
    char iso[64];
    if (string(obj, iso, sizeof(iso))) {
        struct tm tm = {0};
        const char *p = strptime(iso, "%Y-%m-%dT%H:%M:%S", &tm);
        if (p && *p == '.') p += 1 + strspn(p + 1, "0123456789");
        if (p && (!strcmp(p, "Z") || !strcmp(p, "+00:00"))) {
            time_t t = timegm(&tm);
            if (t >= 0 && t <= UINT32_MAX) return (uint32_t)t;
        }
    }
    return 0;
}

static int compare_entries(const void *a, const void *b)
{
    return strcmp(((const struct entry *)a)->name, ((const struct entry *)b)->name);
}

void listing_free(struct listing *l)
{
    for (size_t i = 0; i < l->n; i++) free(l->v[i].name);
    free(l->v);
    *l = (struct listing){0};
}

static bool parse_listing(const struct buffer *b, const char *path, struct listing *l)
{
    bool ok = false;
    typedef id (*id_call)(id, SEL);
    typedef void (*void_call)(id, SEL);
    id pool = ((id_call)objc_msgSend)((id)objc_getClass("NSAutoreleasePool"), sel_registerName("new"));
    CFDataRef data = CFDataCreateWithBytesNoCopy(NULL, b->p, (CFIndex)b->len, kCFAllocatorNull);
    if (!data) goto done;
    typedef CFTypeRef (*json_call)(id, SEL, CFDataRef, unsigned long, void *);
    CFTypeRef doc = ((json_call)objc_msgSend)((id)objc_getClass("NSJSONSerialization"),
        sel_registerName("JSONObjectWithData:options:error:"), data, 0, NULL);
    if (!is_type(doc, CFDictionaryGetTypeID())) goto done;
    CFTypeRef values = CFDictionaryGetValue(doc, CFSTR("entries"));
    if (!is_type(values, CFArrayGetTypeID())) goto done;
    CFIndex n = CFArrayGetCount(values);
    if (n > ENTRY_MAX) goto done;
    if (!n) { ok = true; goto done; }
    l->v = calloc((size_t)n, sizeof(*l->v));
    if (!l->v) goto done;
    size_t len = strlen(path);
    for (CFIndex i = 0; i < n; i++) {
        CFTypeRef item = CFArrayGetValueAtIndex(values, i);
        char name[NAME_MAX_NFS + 1], kind[16], reported[REMOTE_MAX + 1];
        if (!is_type(item, CFDictionaryGetTypeID()) ||
            !string(CFDictionaryGetValue(item, CFSTR("name")), name, sizeof(name)) ||
            !valid_name(name) || (!len && *name == '-') ||
            !string(CFDictionaryGetValue(item, CFSTR("kind")), kind, sizeof(kind)) ||
            !string(CFDictionaryGetValue(item, CFSTR("path")), reported, sizeof(reported))) goto done;
        if (len ? (strncmp(reported, path, len) || reported[len] != '/' ||
                   strcmp(reported + len + 1, name)) : strcmp(reported, name)) goto done;
        struct meta m = {0};
        m.dir = !strcmp(kind, "folder");
        m.mtime = modified(CFDictionaryGetValue(item, CFSTR("modified")));
        if (!m.dir) {
            int64_t size, generation;
            if (strcmp(kind, "file") || !nonnegative_int(CFDictionaryGetValue(item, CFSTR("size")), &size))
                goto done;
            m.size = (uint64_t)size;
            if (nonnegative_int(CFDictionaryGetValue(item, CFSTR("generation")), &generation)) {
                /* v2 browse has a per-file revision, not a wall-clock mtime.
                 * Give VFS a stable change marker even on same-size replacement. */
                if (!m.mtime) {
                    m.mtime = (uint32_t)generation;
                    m.mtime_ns = (uint32_t)(((uint64_t)generation >> 32) % 1000000000);
                } else {
                    m.mtime_ns = (uint32_t)(generation % 1000000000);
                }
            }
            if (!string(CFDictionaryGetValue(item, CFSTR("sha256")), m.sha, sizeof(m.sha)) ||
                strlen(m.sha) != 64 || strspn(m.sha, "0123456789abcdefABCDEF") != 64) m.sha[0] = 0;
        }
        char *name_copy = strdup(name);
        if (!name_copy) goto done;
        l->v[l->n++] = (struct entry){name_copy, m};
    }
    qsort(l->v, l->n, sizeof(*l->v), compare_entries);
    for (size_t i = 1; i < l->n; i++) if (!strcmp(l->v[i - 1].name, l->v[i].name)) goto done;
    ok = true;
done:
    ((void_call)objc_msgSend)(pool, sel_registerName("drain"));
    if (data) CFRelease(data);
    if (!ok) listing_free(l);
    return ok;
}

int browse(const struct upstream *u, const char *path, struct listing *l)
{
    *l = (struct listing){0};
    CURL *curl = request(u, path, false);
    if (!curl) return IO;
    struct buffer b = {0};
    curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, collect);
    curl_easy_setopt(curl, CURLOPT_WRITEDATA, &b);
    CURLcode rc = curl_easy_perform(curl);
    long status = 0;
    curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status);
    curl_easy_cleanup(curl);
    int err = http_error(status);
    if (rc == CURLE_OK && status == 200 && b.len && parse_listing(&b, path, l)) err = OK;
    if (err == IO) fprintf(stderr, "okdisk-mount: browse failed (HTTP %ld; %s)\n", status,
                           rc == CURLE_OK ? "unexpected response or invalid metadata" : curl_easy_strerror(rc));
    free(b.p);
    return err;
}

struct transfer {
    unsigned char *dst;
    size_t len, count;
    uint64_t offset, size;
    long status;
    const char *sha;
    char expected[96], expected_len[24];
    bool range, length, digest, accepted;
    const char *problem;
};

static size_t headers(char *src, size_t unit, size_t count, void *arg)
{
    struct transfer *t = arg;
    size_t n = unit * count;
    if (n >= 5 && !memcmp(src, "HTTP/", 5)) {
        const char *sp = memchr(src, ' ', n);
        t->status = (sp && src + n - sp >= 4 && sp[1] >= '0' && sp[1] <= '9' &&
                     sp[2] >= '0' && sp[2] <= '9' && sp[3] >= '0' && sp[3] <= '9') ?
                    (sp[1] - '0') * 100 + (sp[2] - '0') * 10 + sp[3] - '0' : 0;
        t->range = t->length = t->digest = t->accepted = false;
        return n;
    }
    if (t->accepted) return n; /* Ignore chunk trailers. */
    if ((n == 2 && !memcmp(src, "\r\n", 2)) || (n == 1 && *src == '\n')) {
        if (t->status == 200 && (t->offset || t->count != t->size))
            t->problem = "upstream ignored Range; refusing bytes outside this read";
        else if (t->status == 200 || t->status == 206) {
            if (!t->length) t->problem = "missing Content-Length";
            else if (t->status == 206 && !t->range) t->problem = "missing Content-Range";
            else if (!t->digest) t->problem = "missing whole-file X-Content-SHA256";
            else t->accepted = true;
        }
        return t->problem ? 0 : n;
    }
    const char *sep = memchr(src, ':', n);
    if (!sep) return n;
    const char *p = sep + 1, *end = src + n;
    while (p < end && (*p == ' ' || *p == '\t')) p++;
    while (end > p && strchr("\r\n \t", end[-1]) && end[-1]) end--;
    size_t key = (size_t)(sep - src), value = (size_t)(end - p);
    if (t->status != 200 && t->status != 206) return n;
    if (key == 14 && !strncasecmp(src, "Content-Length", key) &&
        (t->status == 206 || (!t->offset && t->count == t->size))) {
        if (t->length || value != strlen(t->expected_len) || memcmp(p, t->expected_len, value)) {
            t->problem = "unexpected Content-Length";
            return 0;
        }
        t->length = true;
    }
    if (key == 16 && !strncasecmp(src, "Content-Encoding", key) &&
        (value != 8 || strncasecmp(p, "identity", 8))) {
        t->problem = "unexpected Content-Encoding";
        return 0;
    }
    if (key == 13 && !strncasecmp(src, "Content-Range", key)) {
        if (t->range || value != strlen(t->expected) || strncasecmp(p, t->expected, value)) {
            t->problem = "unexpected Content-Range";
            return 0;
        }
        t->range = true;
    }
    if (key == 16 && !strncasecmp(src, "X-Content-SHA256", key)) {
        if (t->digest || value != 64 || strncasecmp(p, t->sha, 64)) {
            t->problem = "unexpected whole-file X-Content-SHA256 (file version may have changed)";
            return 0;
        }
        t->digest = true;
    }
    return n;
}

static size_t consume(char *src, size_t unit, size_t count, void *arg)
{
    struct transfer *t = arg;
    size_t n = unit * count;
    if (!t->accepted || n > t->count - t->len) return 0;
    memcpy(t->dst + t->len, src, n);
    t->len += n;
    return n;
}

int read_bytes(const struct upstream *u, const char *path, const struct meta *m,
               uint64_t offset, size_t count, unsigned char *dst)
{
    if (!count) return OK;
    if (!*m->sha) {
        fputs("okdisk-mount: browse metadata has no valid whole-file SHA-256\n", stderr);
        return IO;
    }
    CURL *curl = request(u, path, true);
    if (!curl) return IO;
    struct transfer t = {.dst = dst, .count = count, .offset = offset, .size = m->size,
                         .sha = m->sha};
    uint64_t end = offset + count - 1;
    char range[64];
    snprintf(range, sizeof(range), "%" PRIu64 "-%" PRIu64, offset, end);
    snprintf(t.expected, sizeof(t.expected), "bytes %s/%" PRIu64, range, m->size);
    snprintf(t.expected_len, sizeof(t.expected_len), "%zu", count);
    if (curl_easy_setopt(curl, CURLOPT_RANGE, range) ||
        curl_easy_setopt(curl, CURLOPT_HEADERFUNCTION, headers) ||
        curl_easy_setopt(curl, CURLOPT_HEADERDATA, &t) ||
        curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, consume) ||
        curl_easy_setopt(curl, CURLOPT_WRITEDATA, &t)) {
        curl_easy_cleanup(curl);
        return IO;
    }
    CURLcode rc = curl_easy_perform(curl);
    long status = 0;
    curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status);
    curl_easy_cleanup(curl);
    if (rc == CURLE_OK && t.accepted && t.len == count) return OK;
    int err = http_error(status);
    if (err == IO) fprintf(stderr, "okdisk-mount: read failed (HTTP %ld; %s)\n", status,
        t.problem ? t.problem : (rc == CURLE_OK ? "unexpected response or short body" : curl_easy_strerror(rc)));
    return err;
}
