#include "bridge.h"

#include <CoreFoundation/CoreFoundation.h>
#include <CommonCrypto/CommonDigest.h>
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

static void url_for(const struct upstream *u, const char *route, const char *path, char *url)
{
    static const char hex[] = "0123456789ABCDEF";
    char *out = stpcpy(stpcpy(url, u->base), route);
    bool bytes = !strcmp(route, "/files/");
    for (const unsigned char *p = (const unsigned char *)path; *p; p++) {
        unsigned char c = *p;
        if ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
            (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' ||
            (bytes && c == '/')) *out++ = (char)c;
        else { *out++ = '%'; *out++ = hex[c >> 4]; *out++ = hex[c & 15]; }
    }
    *out = 0;
}

static CURL *request(const struct upstream *u, const char *route, const char *path)
{
    char url[sizeof(u->base) + 16 + 3 * REMOTE_MAX];
    url_for(u, route, path, url);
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

static bool parse_attr_time(CFTypeRef obj, uint32_t *sec, uint32_t *ns)
{
    int64_t t, n;
    if (!is_type(obj, CFDictionaryGetTypeID()) ||
        !nonnegative_int(CFDictionaryGetValue(obj, CFSTR("seconds")), &t) || t > UINT32_MAX ||
        !nonnegative_int(CFDictionaryGetValue(obj, CFSTR("nanoseconds")), &n) || n >= 1000000000)
        return false;
    *sec = (uint32_t)t;
    *ns = (uint32_t)n;
    return true;
}

static uint32_t modified(CFTypeRef obj, uint32_t *ns)
{
    int64_t n;
    if (nonnegative_int(obj, &n) && n <= UINT32_MAX)
        return (uint32_t)n;
    char iso[64];
    if (string(obj, iso, sizeof(iso))) {
        struct tm tm = {0};
        const char *p = strptime(iso, "%Y-%m-%dT%H:%M:%S", &tm);
        uint32_t fraction = 0;
        if (p && *p == '.') {
            const char *digits = ++p;
            uint32_t place = 100000000;
            while (*p >= '0' && *p <= '9') {
                fraction += (uint32_t)(*p++ - '0') * place;
                place /= 10;
            }
            if (p == digits) return 0;
        }
        if (p && (!strcmp(p, "Z") || !strcmp(p, "+00:00"))) {
            time_t t = timegm(&tm);
            if (t >= 0 && t <= UINT32_MAX) { *ns = fraction; return (uint32_t)t; }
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
    CFTypeRef latest = CFDictionaryGetValue(doc, CFSTR("latest_unknown"));
    CFTypeRef head = CFDictionaryGetValue(doc, CFSTR("head_proven"));
    CFTypeRef index = CFDictionaryGetValue(doc, CFSTR("index_verified"));
    l->unverified = (latest && latest != kCFBooleanFalse) ||
                    (head && head != kCFBooleanTrue) || (index && index != kCFBooleanTrue);
    int64_t guarded_limit = 0;
    (void)nonnegative_int(CFDictionaryGetValue(doc, CFSTR("guarded_write_limit")), &guarded_limit);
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
        m.mode = m.dir ? 0700 : 0600;
        int64_t generation;
        CFTypeRef revision = CFDictionaryGetValue(item, CFSTR("generation"));
        if (nonnegative_int(revision, &generation)) {
            m.has_generation = true;
            m.generation = (uint64_t)generation;
        }
        m.mtime = modified(CFDictionaryGetValue(item, CFSTR("modified")), &m.mtime_ns);
        if (!m.dir) {
            int64_t size;
            if (strcmp(kind, "file") || !nonnegative_int(CFDictionaryGetValue(item, CFSTR("size")), &size))
                goto done;
            m.size = (uint64_t)size;
            if (!l->unverified && guarded_limit > 0) m.guarded_write_limit = (uint64_t)guarded_limit;
            /* Proof-aware servers must give the per-file revision in both
             * browse and the download. Legacy servers may only send the SHA. */
            m.require_generation = latest || head || index;
            if (m.has_generation) {
                /* v2 browse has a per-file revision, not a wall-clock mtime.
                 * Give VFS a stable change marker even on same-size replacement. */
                if (!m.mtime) {
                    m.mtime = (uint32_t)generation;
                    m.mtime_ns = (uint32_t)(((uint64_t)generation >> 32) % 1000000000);
                } else if (!m.mtime_ns) {
                    m.mtime_ns = (uint32_t)(generation % 1000000000);
                }
            } else if (revision || m.require_generation) m.unverified = true;
            if (!string(CFDictionaryGetValue(item, CFSTR("sha256")), m.sha, sizeof(m.sha)) ||
                strlen(m.sha) != 64 || strspn(m.sha, "0123456789abcdefABCDEF") != 64) m.sha[0] = 0;
        }
        m.ctime = m.mtime;
        m.ctime_ns = m.mtime_ns;
        CFTypeRef attrs = CFDictionaryGetValue(item, CFSTR("attrs"));
        if (attrs) {
            if (!is_type(attrs, CFDictionaryGetTypeID())) goto done;
            CFTypeRef mode = CFDictionaryGetValue(attrs, CFSTR("mode"));
            CFTypeRef atime = CFDictionaryGetValue(attrs, CFSTR("atime"));
            int64_t nmode;
            if (mode) {
                if (!nonnegative_int(mode, &nmode) || nmode > 0777) goto done;
                m.mode = (uint32_t)nmode & 0700U; /* no group/other access on the local export */
            }
            if (atime && !parse_attr_time(atime, &m.atime, &m.atime_ns)) goto done;
            if (!parse_attr_time(CFDictionaryGetValue(attrs, CFSTR("mtime")), &m.mtime, &m.mtime_ns) ||
                !parse_attr_time(CFDictionaryGetValue(attrs, CFSTR("ctime")), &m.ctime, &m.ctime_ns)) goto done;
            m.stored_times = true;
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
    CURL *curl = request(u, "/browse?path=", path);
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
    char expected[96], expected_len[24], expected_generation[24];
    bool range, length, digest, generation, require_generation, accepted;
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
        t->range = t->length = t->digest = t->generation = t->accepted = false;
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
            else if (t->require_generation && !t->generation) t->problem = "missing X-OKDisk-Generation";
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
    if (key == sizeof("X-OKDisk-Latest-Unknown") - 1 &&
        !strncasecmp(src, "X-OKDisk-Latest-Unknown", key)) {
        t->problem = "upstream could not prove the latest file version";
        return 0;
    }
    if (*t->expected_generation && key == sizeof("X-OKDisk-Generation") - 1 &&
        !strncasecmp(src, "X-OKDisk-Generation", key)) {
        if (t->generation || value != strlen(t->expected_generation) ||
            memcmp(p, t->expected_generation, value)) {
            t->problem = "unexpected X-OKDisk-Generation (file version may have changed)";
            return 0;
        }
        t->generation = true;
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
    CURL *curl = request(u, "/files/", path);
    if (!curl) return IO;
    struct transfer t = {.dst = dst, .count = count, .offset = offset, .size = m->size,
                         .sha = m->sha, .require_generation = m->require_generation};
    uint64_t end = offset + count - 1;
    char range[64];
    snprintf(range, sizeof(range), "%" PRIu64 "-%" PRIu64, offset, end);
    snprintf(t.expected, sizeof(t.expected), "bytes %s/%" PRIu64, range, m->size);
    snprintf(t.expected_len, sizeof(t.expected_len), "%zu", count);
    if (m->has_generation)
        snprintf(t.expected_generation, sizeof(t.expected_generation), "%" PRIu64, m->generation);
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

/* Decode only structured API errors, never infer destructive behavior from
 * a legacy route or arbitrary text. */
static bool mutation_json(const struct buffer *b, char code[48], bool *replayed, uint64_t *gen)
{
    if (!b->len) return false;
    typedef id (*id_call)(id, SEL);
    typedef void (*void_call)(id, SEL);
    typedef CFTypeRef (*json_call)(id, SEL, CFDataRef, unsigned long, void *);
    id pool = ((id_call)objc_msgSend)((id)objc_getClass("NSAutoreleasePool"), sel_registerName("new"));
    CFDataRef data = CFDataCreateWithBytesNoCopy(NULL, b->p, (CFIndex)b->len, kCFAllocatorNull);
    CFTypeRef doc = data ? ((json_call)objc_msgSend)((id)objc_getClass("NSJSONSerialization"),
        sel_registerName("JSONObjectWithData:options:error:"), data, 0, NULL) : NULL;
    bool valid = is_type(doc, CFDictionaryGetTypeID());
    if (valid) {
        CFTypeRef err = CFDictionaryGetValue(doc, CFSTR("error"));
        if (err && !string(err, code, 48)) valid = false;
        if (replayed) *replayed = CFDictionaryGetValue(doc, CFSTR("replayed")) == kCFBooleanTrue;
        int64_t n;
        if (gen && nonnegative_int(CFDictionaryGetValue(doc, CFSTR("generation")), &n)) *gen = (uint64_t)n;
    }
    ((void_call)objc_msgSend)(pool, sel_registerName("drain"));
    if (data) CFRelease(data);
    return valid;
}

static size_t collect_capacity(char *src, size_t unit, size_t count, void *arg)
{
    struct buffer *b = arg;
    if (unit != 1 || count > 1024 - b->len) return 0;
    return collect(src, unit, count, arg);
}

static bool parse_capacity(const struct buffer *b, struct capacity *cap)
{
    if (!b->len) return false;
    typedef id (*id_call)(id, SEL);
    typedef void (*void_call)(id, SEL);
    typedef CFTypeRef (*json_call)(id, SEL, CFDataRef, unsigned long, void *);
    id pool = ((id_call)objc_msgSend)((id)objc_getClass("NSAutoreleasePool"), sel_registerName("new"));
    CFDataRef data = CFDataCreateWithBytesNoCopy(NULL, b->p, (CFIndex)b->len, kCFAllocatorNull);
    CFTypeRef doc = data ? ((json_call)objc_msgSend)((id)objc_getClass("NSJSONSerialization"),
        sel_registerName("JSONObjectWithData:options:error:"), data, 0, NULL) : NULL;
    int64_t v[6];
    const CFStringRef keys[] = {CFSTR("total_bytes"), CFSTR("free_bytes"), CFSTR("available_bytes"),
                                CFSTR("total_files"), CFSTR("free_files"), CFSTR("available_files")};
    bool ok = is_type(doc, CFDictionaryGetTypeID()) && CFDictionaryGetCount(doc) == 6;
    for (size_t i = 0; ok && i < 6; i++) ok = nonnegative_int(CFDictionaryGetValue(doc, keys[i]), &v[i]);
    if (ok) ok = v[2] <= v[1] && v[1] <= v[0] && v[5] <= v[4] && v[4] <= v[3];
    if (ok) *cap = (struct capacity){v[0], v[1], v[2], v[3], v[4], v[5]};
    ((void_call)objc_msgSend)(pool, sel_registerName("drain"));
    if (data) CFRelease(data);
    return ok;
}

int upstream_capacity(const struct upstream *u, struct capacity *cap)
{
    *cap = (struct capacity){0};
    CURL *curl = request(u, "/capacity", "");
    if (!curl) return IO;
    struct buffer b = {0};
    int err = IO;
    long status = 0;
    if (!curl_easy_setopt(curl, CURLOPT_FAILONERROR, 0L) &&
        !curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, collect_capacity) &&
        !curl_easy_setopt(curl, CURLOPT_WRITEDATA, &b)) {
        CURLcode rc = curl_easy_perform(curl);
        curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status);
        if (rc == CURLE_OK) {
            if (status == 200 && parse_capacity(&b, cap)) err = OK;
            else if (status == 404) {
                char code[48] = {0};
                err = mutation_json(&b, code, NULL, NULL) && !strcmp(code, "dir_not_found") ? STALE : OK;
            } else if (status == 405 || status == 501) err = OK; /* legacy upstream: unknown, not invented */
            else if (status == 401 || status == 403) err = ACCESS;
        }
    }
    curl_easy_cleanup(curl);
    free(b.p);
    return err;
}

static int mutation_error(long status, const char *code)
{
    if (status == 401 || status == 403) return ACCESS;
    if (!strcmp(code, "not_empty") || !strcmp(code, "notempty")) return NOTEMPTY;
    if (!strcmp(code, "not_dir") || !strcmp(code, "not_directory")) return NOTDIR;
    if (!strcmp(code, "is_dir") || !strcmp(code, "is_directory")) return ISDIR;
    if (!strcmp(code, "read_only")) return ROFS;
    if (!strcmp(code, "exists") || !strcmp(code, "idempotency_conflict")) return EXIST;
    if (status == 400) return INVAL;
    if (status == 405 || status == 501) return NOTSUPP;
    if (status == 404 || status == 410) return NOENT;
    if (status == 412) return !strcmp(code, "not_sync") ? NOTSYNC : EXIST;
    if (status == 413) return FBIG;
    if (status == 507) return NOSPC;
    return IO;
}

static size_t zero_body(char *data, size_t unit, size_t count, void *unused)
{
    (void)unused;
    memset(data, 0, unit * count);
    return unit * count;
}

/* Mutations require a complete synchronous JSON response, not just a 2xx. */
static int mutate_http(const struct upstream *u, const char *route, const char *path,
                       const char *method, const char *type, const void *body, uint64_t length,
                       const char *extra, const char *idem, long expected, bool *replayed, uint64_t *gen)
{
    CURL *curl = request(u, route, path);
    if (!curl) return IO;
    struct curl_slist *list = NULL;
    struct buffer b = {0};
    char errcode[48] = "";
    int result = IO;
    long status = 0;
    const char *fields[] = {type, extra, idem, "Expect:"};
    for (size_t j = 0; j < sizeof(fields) / sizeof(*fields); j++) {
        if (!fields[j]) continue;
        struct curl_slist *next = curl_slist_append(list, fields[j]);
        if (!next) goto done;
        list = next;
    }
    if (curl_easy_setopt(curl, CURLOPT_FAILONERROR, 0L) ||
        curl_easy_setopt(curl, CURLOPT_HTTPHEADER, list) ||
        curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, collect) ||
        curl_easy_setopt(curl, CURLOPT_WRITEDATA, &b)) goto done;
    if (type) {
        if (body) {
            if (curl_easy_setopt(curl, CURLOPT_POSTFIELDSIZE_LARGE, (curl_off_t)length) ||
                curl_easy_setopt(curl, CURLOPT_POSTFIELDS, body)) goto done;
        } else if (curl_easy_setopt(curl, CURLOPT_UPLOAD, 1L) ||
                   curl_easy_setopt(curl, CURLOPT_INFILESIZE_LARGE, (curl_off_t)length) ||
                   curl_easy_setopt(curl, CURLOPT_READFUNCTION, zero_body)) goto done;
    }
    if (curl_easy_setopt(curl, CURLOPT_CUSTOMREQUEST, method)) goto done;
    CURLcode rc = curl_easy_perform(curl);
    curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status);
    if (rc != CURLE_OK) goto done;
    bool valid = mutation_json(&b, errcode, replayed, gen);
    if (!strcmp(method, "GET")) {
        result = status == 405 && valid && !strcmp(errcode, "method_not_allowed") ? OK :
                 status == 404 ? NOTSUPP : mutation_error(status, errcode);
    } else if (valid && !*errcode && (!gen || *gen) && (status == expected || (replayed && status == 200 && *replayed))) {
        result = OK;
    } else {
        result = mutation_error(status, errcode);
        /* The supplied verifier key is well formed. A server that implements
         * conditional PUT but rejects the key cannot support EXCLUSIVE. */
        if (status == 400 && idem && !strcmp(errcode, "invalid_argument")) result = NOTSUPP;
    }
done:
    if (result == IO) fprintf(stderr, "okdisk-mount: upstream %s %s failed (HTTP %ld)\n", method, route, status);
    curl_easy_cleanup(curl);
    curl_slist_free_all(list);
    free(b.p);
    return result;
}

static char *hex_bytes(char *out, const unsigned char *bytes, size_t len)
{
    static const char hex[] = "0123456789abcdef";
    for (size_t j = 0; j < len; j++) {
        *out++ = hex[bytes[j] >> 4];
        *out++ = hex[bytes[j] & 15];
    }
    *out = 0;
    return out;
}

static const char binary_type[] = "Content-Type: application/octet-stream";
static const char json_type[] = "Content-Type: application/json";

int create_file(const struct upstream *u, const char *path, uint64_t size,
                const unsigned char *exclusive, const char *attrs, bool *replayed, uint64_t *gen)
{
    *replayed = false;
    *gen = 0;
    /* Legacy PUT ignored If-None-Match; require the write API generation
     * before sending a PUT that is only safe when that condition is honored. */
    int rc = mutate_http(u, attrs[0] ? "/attrs" : "/move", "", "GET", NULL, NULL, 0, NULL, NULL, 405, NULL, NULL);
    if (rc) return rc;
    char field[80], idem[128];
    if (attrs[0]) snprintf(field, sizeof(field), "X-OKDisk-Attrs: %s", attrs);
    if (exclusive) {
        unsigned char digest[CC_SHA256_DIGEST_LENGTH];
        CC_SHA256(path, (CC_LONG)strlen(path), digest);
        char *end = hex_bytes(stpcpy(idem, "Idempotency-Key: nfs3-"), digest, sizeof(digest));
        *end++ = '-';
        hex_bytes(end, exclusive, 8);
    }
    return mutate_http(u, "/files/", path, "PUT", binary_type, size ? NULL : "", size,
                       "If-None-Match: *", exclusive ? idem : attrs[0] ? field : NULL, 201, replayed, gen);
}

int patch_file(const struct upstream *u, const char *path, uint64_t value,
               const unsigned char *bytes, size_t count)
{
    char field[64];
    snprintf(field, sizeof(field), "X-OKDisk-%s: %" PRIu64, bytes ? "Offset" : "Size", value);
    return mutate_http(u, "/files/", path, "PATCH", binary_type, bytes ? (const void *)bytes : "",
                       count, field, NULL, 200, NULL, NULL);
}

int patch_guarded(const struct upstream *u, const char *path, uint64_t offset,
                  const unsigned char *bytes, size_t count, uint64_t generation)
{
    char field[80];
    snprintf(field, sizeof(field), "X-OKDisk-Offset-If-Generation: %" PRIu64 ":%" PRIu64,
             offset, generation);
    uint64_t result = 0;
    int rc = mutate_http(u, "/files/", path, "PATCH", binary_type, bytes, count,
                         field, NULL, 200, NULL, &result);
    return !rc && result <= generation ? IO : rc;
}

int delete_file(const struct upstream *u, const char *path)
{
    return mutate_http(u, "/files/", path, "DELETE", NULL, NULL, 0, NULL, NULL, 200, NULL, NULL);
}

static char *quote_path(char *out, const char *path)
{
    *out++ = '"';
    for (; *path; path++) {
        /* Already validated UTF-8; controls never reach here. */
        if (*path == '"' || *path == '\\') *out++ = '\\';
        *out++ = *path;
    }
    *out++ = '"';
    *out = 0;
    return out;
}

int set_attrs(const struct upstream *u, const char *path, bool dir, const char *attrs,
              bool resize, uint64_t size, uint64_t guard)
{
    char json[2 * REMOTE_MAX + 176];
    char *end = quote_path(stpcpy(json, "{\"path\":"), path);
    end += sprintf(end, ",\"kind\":\"%s\"", dir ? "folder" : "file");
    if (attrs[0]) end += sprintf(end, ",\"attrs\":\"%s\"", attrs);
    if (resize) end += sprintf(end, ",\"size\":%" PRIu64, size);
    if (guard) end += sprintf(end, ",\"generation\":%" PRIu64, guard);
    *end++ = '}';
    int rc = mutate_http(u, "/attrs", "", "POST", json_type, json,
                         (size_t)(end - json), NULL, NULL, 200, NULL, NULL);
    if (rc == NOENT) {
        int probe = mutate_http(u, "/attrs", "", "GET", NULL, NULL, 0, NULL, NULL, 405, NULL, NULL);
        if (probe) return probe;
    }
    return rc;
}

int change_folder(const struct upstream *u, const char *path, bool create, const char *attrs)
{
    if (create && attrs[0]) {
        int rc = mutate_http(u, "/attrs", "", "GET", NULL, NULL, 0, NULL, NULL, 405, NULL, NULL);
        if (rc) return rc;
    }
    char json[2 * REMOTE_MAX + 88];
    char *end = quote_path(stpcpy(json, "{\"path\":"), path);
    if (create && attrs[0]) end += sprintf(end, ",\"attrs\":\"%s\"", attrs);
    *end++ = '}';
    /* The legacy folder DELETE is recursive (trash_folder); never use it for RMDIR. */
    int rc = mutate_http(u, create ? "/folders" : "/rmdir", "", "POST", json_type, json,
                         (size_t)(end - json), NULL, NULL, create ? 201 : 200, NULL, NULL);
    if (!create && rc == NOENT) {
        /* A missing folder and a legacy daemon with no RMDIR route both give
         * 404. Probe the route without mutating anything or retrying the POST. */
        int probe = mutate_http(u, "/rmdir", "", "GET", NULL, NULL, 0, NULL, NULL, 405, NULL, NULL);
        if (probe) return probe;
    }
    return rc;
}

int move_path(const struct upstream *u, const char *path, const char *new_path)
{
    char json[4 * REMOTE_MAX + 32];
    char *end = quote_path(stpcpy(json, "{\"path\":"), path);
    end = quote_path(stpcpy(end, ",\"new_path\":"), new_path);
    *end++ = '}';
    return mutate_http(u, "/move", "", "POST", json_type, json,
                       (size_t)(end - json), NULL, NULL, 200, NULL, NULL);
}
