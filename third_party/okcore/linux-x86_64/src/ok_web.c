/* ok_web.c - OkCore embeddable HTTP: see include/ok/http.h and docs/http.md.
 *
 * Self-contained on purpose: only the C11 freestanding-ish headers below and
 * <string.h>, no OS headers, no allocation, no threads, no global state, so
 * this file and ok/http.h can be vendored as a pair. All text handling is
 * ASCII, whatever the locale.
 */
#include <ok/http.h>

#include <string.h>

/* ------------------------------------------------------------------------
 * Text
 * --------------------------------------------------------------------- */

static char lower(char c)
{
    return c >= 'A' && c <= 'Z' ? (char)(c - 'A' + 'a') : c;
}

static bool is_alnum(char c)
{
    return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9');
}

/* RFC 9110 tchar. */
static bool is_tchar(char c)
{
    if (is_alnum(c)) return true;
    switch (c) {
    case '!': case '#': case '$': case '%': case '&': case '\'': case '*': case '+':
    case '-': case '.': case '^': case '_': case '`': case '|': case '~':
        return true;
    default:
        return false;
    }
}

static bool is_token(ok_http_str s)
{
    if (s.len == 0) return false;
    for (size_t i = 0; i < s.len; i++)
        if (!is_tchar(s.s[i])) return false;
    return true;
}

static bool is_token_z(const char *s)
{
    return s && is_token((ok_http_str){ s, strlen(s) });
}

/* A response header value we are willing to write: visible ASCII, SP, HTAB. */
static bool is_value_z(const char *s)
{
    if (!s) return false;
    for (; *s; s++) {
        unsigned char c = (unsigned char)*s;
        if ((c < 0x20 && c != '\t') || c >= 0x7F) return false;
    }
    return true;
}

static ok_http_str trim(ok_http_str s)
{
    while (s.len && (s.s[0] == ' ' || s.s[0] == '\t')) s.s++, s.len--;
    while (s.len && (s.s[s.len - 1] == ' ' || s.s[s.len - 1] == '\t')) s.len--;
    return s;
}

bool ok_http_eq(ok_http_str s, const char *text)
{
    if (!text) return false;
    size_t n = strlen(text);
    return s.len == n && (n == 0 || memcmp(s.s, text, n) == 0);
}

bool ok_http_eq_nocase(ok_http_str s, const char *text)
{
    if (!text) return false;
    size_t n = strlen(text);
    if (s.len != n) return false;
    for (size_t i = 0; i < n; i++)
        if (lower(s.s[i]) != lower(text[i])) return false;
    return true;
}

bool ok_http_starts_with(ok_http_str s, const char *prefix)
{
    if (!prefix) return false;
    size_t n = strlen(prefix);
    return s.len >= n && (n == 0 || memcmp(s.s, prefix, n) == 0);
}

static bool eq_nocase_z(const char *a, const char *b)
{
    return ok_http_eq_nocase((ok_http_str){ a, strlen(a) }, b);
}

/* ------------------------------------------------------------------------
 * Request heads
 * --------------------------------------------------------------------- */

/* "GET /path?query HTTP/1.1". The order of the checks decides which status a
 * line with several faults gets; keep it. */
static int parse_request_line(ok_http_str line, ok_http_request *req)
{
    const char *end = line.s + line.len;
    const char *sp1 = memchr(line.s, ' ', line.len);
    if (!sp1) return -400;
    const char *target = sp1 + 1;
    const char *sp2 = memchr(target, ' ', (size_t)(end - target));
    if (!sp2) return -400;

    req->method = (ok_http_str){ line.s, (size_t)(sp1 - line.s) };
    if (!is_token(req->method)) return -400;

    ok_http_str t = { target, (size_t)(sp2 - target) };
    if (t.len == 0 || t.s[0] != '/') return -400;   /* origin-form only */
    for (size_t i = 0; i < t.len; i++)
        if ((unsigned char)t.s[i] <= 0x20 || (unsigned char)t.s[i] >= 0x7F) return -400;
    const char *q = memchr(t.s, '?', t.len);
    req->target = t;
    req->path = (ok_http_str){ t.s, q ? (size_t)(q - t.s) : t.len };
    req->query = q ? (ok_http_str){ q + 1, t.len - req->path.len - 1 } : (ok_http_str){ "", 0 };

    ok_http_str v = { sp2 + 1, (size_t)(end - sp2 - 1) };
    if (v.len != 8 || memcmp(v.s, "HTTP/", 5) != 0 || v.s[6] != '.') return -400;
    if (v.s[5] < '0' || v.s[5] > '9' || v.s[7] < '0' || v.s[7] > '9') return -400;
    if (v.s[5] != '1') return -505;
    req->minor = v.s[7] == '0' ? 0 : 1;
    return 0;
}

static int parse_header(ok_http_str line, ok_http_request *req)
{
    /* A leading blank (obsolete line folding) makes the name no token. */
    const char *colon = memchr(line.s, ':', line.len);
    if (!colon) return -400;
    ok_http_str name = { line.s, (size_t)(colon - line.s) };
    if (!is_token(name)) return -400;
    ok_http_str value = trim((ok_http_str){ colon + 1, line.len - name.len - 1 });
    for (size_t i = 0; i < value.len; i++) {
        unsigned char c = (unsigned char)value.s[i];
        if ((c < 0x20 && c != '\t') || c == 0x7F) return -400;
    }
    if (req->n_headers >= OK_HTTP_MAX_HEADERS) return -431;
    req->headers[req->n_headers].name = name;
    req->headers[req->n_headers].value = value;
    req->n_headers++;
    return 0;
}

void ok_http_parser_init(ok_http_parser *p)
{
    if (p) p->scanned = 0;
}

int ok_http_parser_feed(ok_http_parser *p, const char *buf, size_t len, ok_http_request *req)
{
    if (!p || !req || (!buf && len)) return -400;
    /* Find the empty line first, so a head is looked at only once it is
     * complete. Lines end with CR LF; a bare CR or LF is malformed. Every
     * test at position i reads only buf[i-2..i], so a scan resumes exactly
     * where the previous call stopped. */
    const size_t limit = len < OK_HTTP_MAX_HEAD ? len : OK_HTTP_MAX_HEAD;
    size_t head = 0;
    size_t i = p->scanned <= limit ? p->scanned : 0;
    for (; i < limit; i++) {
        if (buf[i] != '\n') {
            if (i > 0 && buf[i - 1] == '\r') return -400;
            continue;
        }
        if (i == 0 || buf[i - 1] != '\r') return -400;
        if (i >= 3 && buf[i - 2] == '\n') {
            head = i + 1;
            break;
        }
        if (i == 1) return -400;   /* empty request line */
    }
    if (head == 0) {
        p->scanned = limit;
        return len >= OK_HTTP_MAX_HEAD ? -431 : 0;
    }
    p->scanned = 0;

    memset(req, 0, sizeof *req);
    const char *s = buf, *end = buf + head - 2;   /* without the empty line */
    bool first = true;
    while (s < end) {
        const char *nl = memchr(s, '\n', (size_t)(end - s));
        ok_http_str line = { s, (size_t)(nl - s) - 1 };
        int rc = first ? parse_request_line(line, req) : parse_header(line, req);
        if (rc != 0) return rc;
        first = false;
        s = nl + 1;
    }
    return (int)head;
}

int ok_http_parse(const char *buf, size_t len, ok_http_request *req)
{
    ok_http_parser p = { 0 };
    return ok_http_parser_feed(&p, buf, len, req);
}

unsigned ok_http_header(const ok_http_request *req, const char *name, ok_http_str *value)
{
    unsigned n = 0;
    if (value) *value = (ok_http_str){ "", 0 };
    if (!req || !name) return 0;
    for (unsigned i = 0; i < req->n_headers && i < OK_HTTP_MAX_HEADERS; i++) {
        if (!ok_http_eq_nocase(req->headers[i].name, name)) continue;
        if (n++ == 0 && value) *value = req->headers[i].value;
    }
    return n;
}

bool ok_http_has_token(const ok_http_request *req, const char *name, const char *token)
{
    if (!req || !name || !token) return false;
    for (unsigned i = 0; i < req->n_headers && i < OK_HTTP_MAX_HEADERS; i++) {
        if (!ok_http_eq_nocase(req->headers[i].name, name)) continue;
        ok_http_str rest = req->headers[i].value;
        for (;;) {
            const char *comma = rest.len ? memchr(rest.s, ',', rest.len) : NULL;
            ok_http_str item = { rest.s, comma ? (size_t)(comma - rest.s) : rest.len };
            if (ok_http_eq_nocase(trim(item), token)) return true;
            if (!comma) break;
            rest.len -= item.len + 1;
            rest.s = comma + 1;
        }
    }
    return false;
}

int ok_http_check_get(const ok_http_request *req)
{
    ok_http_str length;
    if (!req || !ok_http_eq(req->method, "GET")) return 405;
    /* No bodies: whatever followed the head could be taken for another
     * request (or for WebSocket frames). */
    if (ok_http_header(req, "Transfer-Encoding", NULL)) return 400;
    unsigned n = ok_http_header(req, "Content-Length", &length);
    if (n > 1 || (n == 1 && !ok_http_eq(length, "0"))) return 400;
    return 0;
}

bool ok_http_path_ok(ok_http_str path)
{
    if (path.len == 0 || path.s[0] != '/') return false;
    for (size_t i = 0; i < path.len; i++) {
        char c = path.s[i];
        if (c == '/') {
            /* what follows must be a segment, and not a hidden one */
            if (i + 1 == path.len || path.s[i + 1] == '/' || path.s[i + 1] == '.') return false;
        } else if (!is_alnum(c) && c != '.' && c != '_' && c != '-') {
            return false;
        }
    }
    return true;
}

/* ------------------------------------------------------------------------
 * Content types and reasons
 * --------------------------------------------------------------------- */

static const ok_http_type default_types[] = {
    { ".html", "text/html; charset=utf-8" },
    { ".css", "text/css; charset=utf-8" },
    { ".js", "text/javascript; charset=utf-8" },
    { ".json", "application/json" },
    { ".svg", "image/svg+xml" },
    { ".png", "image/png" },
    { ".ico", "image/x-icon" },
    { ".woff2", "font/woff2" },
    { ".txt", "text/plain; charset=utf-8" },
};

static const char *find_type(const char *ext, const ok_http_type *types, size_t n)
{
    for (size_t i = 0; types && i < n; i++)
        if (types[i].ext && types[i].type && eq_nocase_z(ext, types[i].ext)) return types[i].type;
    return NULL;
}

const char *ok_http_content_type_ex(const char *path, const ok_http_type *types, size_t n)
{
    if (path) {
        const char *slash = strrchr(path, '/');
        const char *dot = strrchr(slash ? slash : path, '.');
        if (dot) {
            const char *t = find_type(dot, types, n);
            if (!t) t = find_type(dot, default_types, sizeof default_types / sizeof default_types[0]);
            if (t) return t;
        }
    }
    return "application/octet-stream";
}

const char *ok_http_content_type(const char *path)
{
    return ok_http_content_type_ex(path, NULL, 0);
}

const char *ok_http_reason(int status)
{
    switch (status) {
    case 101: return "Switching Protocols";
    case 200: return "OK";
    case 201: return "Created";
    case 202: return "Accepted";
    case 204: return "No Content";
    case 206: return "Partial Content";
    case 301: return "Moved Permanently";
    case 302: return "Found";
    case 303: return "See Other";
    case 304: return "Not Modified";
    case 307: return "Temporary Redirect";
    case 308: return "Permanent Redirect";
    case 400: return "Bad Request";
    case 401: return "Unauthorized";
    case 403: return "Forbidden";
    case 404: return "Not Found";
    case 405: return "Method Not Allowed";
    case 406: return "Not Acceptable";
    case 408: return "Request Timeout";
    case 409: return "Conflict";
    case 410: return "Gone";
    case 411: return "Length Required";
    case 412: return "Precondition Failed";
    case 413: return "Content Too Large";
    case 414: return "URI Too Long";
    case 415: return "Unsupported Media Type";
    case 416: return "Range Not Satisfiable";
    case 417: return "Expectation Failed";
    case 421: return "Misdirected Request";
    case 422: return "Unprocessable Content";
    case 426: return "Upgrade Required";
    case 428: return "Precondition Required";
    case 429: return "Too Many Requests";
    case 431: return "Request Header Fields Too Large";
    case 500: return "Internal Server Error";
    case 501: return "Not Implemented";
    case 502: return "Bad Gateway";
    case 503: return "Service Unavailable";
    case 504: return "Gateway Timeout";
    case 505: return "HTTP Version Not Supported";
    default:  return "Error";
    }
}

/* ------------------------------------------------------------------------
 * Responses
 * --------------------------------------------------------------------- */

typedef struct text {
    char *p;
    size_t cap, len;
    bool over;
} text;

static void put(text *t, const char *s, size_t n)
{
    if (t->over || n > t->cap - t->len) {
        t->over = true;
        return;
    }
    memcpy(t->p + t->len, s, n);
    t->len += n;
}

static void put_z(text *t, const char *s)
{
    put(t, s, strlen(s));
}

static void put_u64(text *t, uint64_t v)
{
    char digits[20];
    size_t n = 0;
    do {
        digits[sizeof digits - 1 - n++] = (char)('0' + v % 10);
        v /= 10;
    } while (v);
    put(t, digits + sizeof digits - n, n);
}

/* Headers OkCore writes itself; a caller's field may not repeat them. */
static const char *const head_owned[] = {
    "Content-Type", "Content-Length", "Cache-Control", "Connection", "X-Content-Type-Options",
    "X-Frame-Options", "Cross-Origin-Resource-Policy", "Transfer-Encoding",
};
static const char *const switch_owned[] = {
    "Upgrade", "Connection", "Content-Length", "Transfer-Encoding",
};

static bool fields_ok(const ok_http_field *fields, size_t n, const char *const *owned,
                      size_t n_owned)
{
    if (n && !fields) return false;
    for (size_t i = 0; i < n; i++) {
        if (!is_token_z(fields[i].name) || !is_value_z(fields[i].value)) return false;
        for (size_t k = 0; k < n_owned; k++)
            if (eq_nocase_z(fields[i].name, owned[k])) return false;
    }
    return true;
}

static void put_fields(text *t, const ok_http_field *fields, size_t n)
{
    for (size_t i = 0; i < n; i++) {
        put_z(t, fields[i].name);
        put(t, ": ", 2);
        put_z(t, fields[i].value);
        put(t, "\r\n", 2);
    }
}

static void put_status_line(text *t, int status)
{
    put_z(t, "HTTP/1.1 ");
    put_u64(t, (uint64_t)status);
    put(t, " ", 1);
    put_z(t, ok_http_reason(status));
    put(t, "\r\n", 2);
}

size_t ok_http_format_head(char *dst, size_t cap, int status, const char *type,
                           uint64_t length, const ok_http_field *fields, size_t n_fields)
{
    if (!dst || status < 200 || status > 599 || !type || !*type || !is_value_z(type) ||
        !fields_ok(fields, n_fields, head_owned, sizeof head_owned / sizeof head_owned[0]))
        return 0;
    text t = { dst, cap, 0, false };
    put_status_line(&t, status);
    put_z(&t, "Content-Type: ");
    put_z(&t, type);
    put_z(&t, "\r\nContent-Length: ");
    put_u64(&t, length);
    put_z(&t, "\r\n"
              "Cache-Control: no-cache\r\n"
              "Connection: close\r\n"
              /* not to be framed by, or loaded into, other sites */
              "X-Content-Type-Options: nosniff\r\n"
              "X-Frame-Options: DENY\r\n"
              "Cross-Origin-Resource-Policy: same-origin\r\n");
    put_fields(&t, fields, n_fields);
    put(&t, "\r\n", 2);
    return t.over ? 0 : t.len;
}

static int emit(ok_http_out *out, const void *data, size_t len)
{
    if (!out || !out->write || out->error) return -1;
    if (len == 0) return 0;
    if (out->write(out->ctx, data, len) != 0) {
        out->error = 1;
        return -1;
    }
    out->bytes += len;
    return 0;
}

int ok_http_respond_head(ok_http_out *out, int status, const char *type, uint64_t length,
                         const ok_http_field *fields, size_t n_fields)
{
    char head[OK_HTTP_MAX_RESPONSE_HEAD];
    size_t n = ok_http_format_head(head, sizeof head, status, type, length, fields, n_fields);
    return n ? emit(out, head, n) : -1;
}

int ok_http_respond(ok_http_out *out, int status, const char *type, const void *body,
                    size_t len, const ok_http_field *fields, size_t n_fields)
{
    if (len && !body) return -1;
    if (ok_http_respond_head(out, status, type, len, fields, n_fields) != 0) return -1;
    return emit(out, body, len);
}

int ok_http_respond_error(ok_http_out *out, int status, const ok_http_field *fields,
                          size_t n_fields, bool with_body)
{
    char body[64];
    text t = { body, sizeof body, 0, false };
    put_u64(&t, (uint64_t)(status < 0 ? 0 : status));
    put(&t, " ", 1);
    put_z(&t, ok_http_reason(status));
    put(&t, "\n", 1);
    if (t.over) return -1;
    if (ok_http_respond_head(out, status, "text/plain; charset=utf-8", t.len, fields, n_fields))
        return -1;
    return with_body ? emit(out, body, t.len) : 0;
}

int ok_http_respond_switch(ok_http_out *out, const char *protocol, const ok_http_field *fields,
                           size_t n_fields)
{
    char head[OK_HTTP_MAX_RESPONSE_HEAD];
    if (!is_token_z(protocol) ||
        !fields_ok(fields, n_fields, switch_owned, sizeof switch_owned / sizeof switch_owned[0]))
        return -1;
    text t = { head, sizeof head, 0, false };
    put_status_line(&t, 101);
    put_z(&t, "Upgrade: ");
    put_z(&t, protocol);
    put_z(&t, "\r\nConnection: Upgrade\r\n");
    put_fields(&t, fields, n_fields);
    put(&t, "\r\n", 2);
    return t.over ? -1 : emit(out, head, t.len);
}

/* ------------------------------------------------------------------------
 * WebSocket upgrade
 * --------------------------------------------------------------------- */

static bool is_b64(char c)
{
    return is_alnum(c) || c == '+' || c == '/';
}

/* The canonical base64 of 16 bytes: 22 characters, the last carrying only
 * two data bits (A, Q, g or w), then "==". */
static bool ws_key_ok(ok_http_str k)
{
    if (k.len != 24 || k.s[22] != '=' || k.s[23] != '=') return false;
    for (size_t i = 0; i < 22; i++)
        if (!is_b64(k.s[i])) return false;
    return k.s[21] == 'A' || k.s[21] == 'Q' || k.s[21] == 'g' || k.s[21] == 'w';
}

int ok_http_ws_check(const ok_http_request *req, ok_http_str *key)
{
    ok_http_str version, k;
    if (key) *key = (ok_http_str){ "", 0 };
    if (!req) return 400;
    if (req->minor < 1 || !ok_http_has_token(req, "Upgrade", "websocket") ||
        !ok_http_has_token(req, "Connection", "Upgrade"))
        return 426;
    if (ok_http_header(req, "Sec-WebSocket-Version", &version) != 1 || !ok_http_eq(version, "13"))
        return 426;
    if (ok_http_header(req, "Sec-WebSocket-Key", &k) != 1 || !ws_key_ok(k)) return 400;
    if (key) *key = k;
    return 0;
}

int ok_http_ws_respond(ok_http_out *out, const char *accept)
{
    /* SHA-1 (20 bytes) in base64: 27 characters and one '='. */
    if (!accept || strlen(accept) != 28 || accept[27] != '=') return -1;
    for (size_t i = 0; i < 27; i++)
        if (!is_b64(accept[i])) return -1;
    const ok_http_field f = { "Sec-WebSocket-Accept", accept };
    return ok_http_respond_switch(out, "websocket", &f, 1);
}

int ok_http_ws_refuse(ok_http_out *out, int status)
{
    static const ok_http_field upgrade[] = {
        { "Upgrade", "websocket" },
        { "Sec-WebSocket-Version", "13" },
    };
    if (status == 426) return ok_http_respond_error(out, status, upgrade, 2, true);
    return ok_http_respond_error(out, status, NULL, 0, true);
}

/* ------------------------------------------------------------------------
 * Dispatch
 * --------------------------------------------------------------------- */

static bool route_matches(const ok_http_route *r, ok_http_str path)
{
    if (!r->path) return false;
    return (r->flags & OK_HTTP_PREFIX) ? ok_http_starts_with(path, r->path)
                                       : ok_http_eq(path, r->path);
}

const ok_http_route *ok_http_route_match(const ok_http_route *routes, size_t n,
                                         ok_http_str path)
{
    for (size_t i = 0; routes && i < n; i++)
        if (route_matches(&routes[i], path)) return &routes[i];
    return NULL;
}

static int answer_error(ok_http_out *out, int status, bool with_body)
{
    return ok_http_respond_error(out, status, NULL, 0, with_body) == 0 ? OK_HTTP_DONE
                                                                       : OK_HTTP_FAILED;
}

/* What a handler's return value means, given whether it wrote anything. */
static int settle(ok_http_out *out, uint64_t before, int rc)
{
    const bool wrote = out->bytes != before;
    if (out->error) return OK_HTTP_FAILED;
    switch (rc) {
    case OK_HTTP_DONE:
    case OK_HTTP_UPGRADED:
        if (wrote) return rc;
        break;
    case OK_HTTP_DEFERRED:
        return wrote ? OK_HTTP_FAILED : rc;
    default:
        if (wrote) return OK_HTTP_FAILED;   /* a partial answer cannot be taken back */
        if (rc >= 400 && rc <= 599) return answer_error(out, rc, true);
        break;
    }
    return answer_error(out, 500, true);
}

/* web root + "/" + path, as a file name; false if it does not fit. A
 * trailing '/' on root is dropped (except for "/" itself). */
static bool join_root(char *dst, size_t cap, const char *root, ok_http_str rel)
{
    size_t rl = strlen(root);
    while (rl > 1 && root[rl - 1] == '/') rl--;
    const bool slash = !(rl == 1 && root[0] == '/');
    while (rel.len && rel.s[0] == '/') rel.s++, rel.len--;
    if (rl + (slash ? 1u : 0u) + rel.len >= cap) return false;
    memcpy(dst, root, rl);
    size_t n = rl;
    if (slash) dst[n++] = '/';
    memcpy(dst + n, rel.s, rel.len);
    dst[n + rel.len] = '\0';
    return true;
}

static int serve_file(const ok_http_site *site, ok_http_out *out, const ok_http_request *req)
{
    char file[OK_HTTP_MAX_FILE_PATH];
    const char *index = site->index ? site->index : "/index.html";
    ok_http_str rel = ok_http_eq(req->path, "/") ? (ok_http_str){ index, strlen(index) }
                                                 : req->path;
    if (!site->root || !*site->root || !site->file || !ok_http_path_ok(rel) ||
        !join_root(file, sizeof file, site->root, rel))
        return answer_error(out, 404, true);
    /* The last segment of `file` is the last segment of rel. */
    const char *type = ok_http_content_type_ex(file, site->types, site->n_types);
    const uint64_t before = out->bytes;
    int rc = site->file(out, req, file, type, site->user);
    if (rc == OK_HTTP_NEXT && !out->error && out->bytes == before) rc = 404;
    return settle(out, before, rc);
}

int ok_http_dispatch(const ok_http_site *site, ok_http_out *out, const ok_http_request *req)
{
    if (!site || !out || !req) return OK_HTTP_FAILED;
    /* After parsing the method is known: an answer to HEAD has no body. */
    const bool body = !ok_http_eq(req->method, "HEAD");
    if (site->admit) {
        int st = site->admit(req, site->user);
        if (st) return answer_error(out, st >= 400 && st <= 599 ? st : 500, body);
    }
    switch (ok_http_check_get(req)) {
    case 0:
        break;
    case 405: {
        static const ok_http_field allow = { "Allow", "GET" };
        return ok_http_respond_error(out, 405, &allow, 1, body) == 0 ? OK_HTTP_DONE
                                                                     : OK_HTTP_FAILED;
    }
    default:
        return answer_error(out, 400, true);
    }

    for (size_t i = 0; site->routes && i < site->n_routes; i++) {
        const ok_http_route *r = &site->routes[i];
        if (!route_matches(r, req->path)) continue;
        if (!r->handler) return answer_error(out, 404, true);   /* reserved */
        const uint64_t before = out->bytes;
        int rc = r->handler(out, req, r->user);
        if (rc == OK_HTTP_NEXT && !out->error && out->bytes == before) continue;
        return settle(out, before, rc);
    }
    return serve_file(site, out, req);
}

int ok_http_serve(const ok_http_site *site, ok_http_parser *p, ok_http_out *out,
                  const char *buf, size_t len, size_t *head_len)
{
    ok_http_request req;
    if (head_len) *head_len = 0;
    int rc = p ? ok_http_parser_feed(p, buf, len, &req) : ok_http_parse(buf, len, &req);
    if (rc == 0) return OK_HTTP_NEED_MORE;
    if (rc < 0) return answer_error(out, -rc, true);
    if (head_len) *head_len = (size_t)rc;
    return ok_http_dispatch(site, out, &req);
}
