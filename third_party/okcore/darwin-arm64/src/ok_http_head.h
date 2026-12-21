/* Private zero-allocation HTTP/1.x request-head parser shared by
 * src/ok_http.c, src/ok_web.c and src/ok_front.c.
 *
 * Pure C11 (<stddef.h>, <stdint.h>, <string.h> only): no OS headers, no
 * allocation, no threads, no global state, no exported symbols. All functions
 * are static inline so standalone vendored builds of src/ok_web.c or
 * src/ok_front.c compile a single translation unit with this header beside it.
 *
 * Scope:
 *  - strict-CRLF incremental head-end scanning (ok_hhead_scan_end)
 *  - request-line parsing and policy-parameterized validation (ok_hhead_begin)
 *  - pull-based header line iteration and validation (ok_hhead_next_header)
 *  - strict decimal Content-Length decoding (ok_hhead_parse_content_length)
 *
 * Each caller keeps its own buffer ownership/mutation, routing, framing,
 * admission/Host/Origin policy, error serialization, body handling and I/O.
 */
#ifndef OK_HTTP_HEAD_H
#define OK_HTTP_HEAD_H

#include <stddef.h>
#include <stdint.h>
#include <string.h>

/* Non-owning byte slice into the caller's request buffer. */
typedef struct ok_hhead_slice {
    const char *p;
    size_t len;
} ok_hhead_slice;

/* Maximum decimal digits accepted by ok_hhead_parse_content_length(). */
enum {
    OK_HHEAD_CL_MAX_DIGITS = 19, /* <= 9,999,999,999,999,999,999 (fits uint64_t) */
    OK_HHEAD_CL_I64_DIGITS = 18  /* <= 999,999,999,999,999,999 (fits int64_t) */
};

/* HTTP version acceptance policy for ok_hhead_begin(). */
enum {
    OK_HHEAD_VER_11_ONLY = 0, /* HTTP/1.1 only (ok_http.c) */
    OK_HHEAD_VER_10_11 = 1,   /* HTTP/1.0 and HTTP/1.1 only (ok_front.c) */
    OK_HHEAD_VER_1X = 2       /* any HTTP/1.0..1.9 (ok_web.c) */
};

/* Policy flags for ok_hhead_policy.flags. */
enum {
    OK_HHEAD_NO_FRAGMENT = 1u << 0,           /* reject '#' in request-target */
    OK_HHEAD_VERSION_BEFORE_TARGET = 1u << 1, /* check version (400/505) before target syntax */
    OK_HHEAD_PRESCAN_CRLF_NUL = 1u << 2       /* pre-scan entire head for NUL / bare CR / bare LF */
};

/* Header-count cap precedence in ok_hhead_next_header(). */
enum {
    OK_HHEAD_LIMIT_AFTER_SYNTAX = 0, /* validate name + value before 431 (ok_web.c) */
    OK_HHEAD_LIMIT_AFTER_NAME = 1,   /* validate name token before 431, before value (ok_http.c) */
    OK_HHEAD_LIMIT_BEFORE_SYNTAX = 2 /* return 431 on any non-empty CRLF line past cap (ok_front.c) */
};

typedef struct ok_hhead_policy {
    size_t max_method;     /* 0 = unlimited; else max method token length -> 400 */
    size_t max_target;     /* 0 = unlimited; else max target length -> 414 */
    unsigned max_headers;  /* 0 = unlimited; else header count cap -> OK_HHEAD_TOO_MANY */
    unsigned version_mode; /* OK_HHEAD_VER_* */
    unsigned limit_mode;   /* OK_HHEAD_LIMIT_* */
    unsigned flags;        /* OK_HHEAD_* */
} ok_hhead_policy;

/* Parsed request line. All slices point into the caller's buffer (query is
 * { "", 0 } with has_query == 0 when '?' is absent). */
typedef struct ok_hhead_req_line {
    ok_hhead_slice method; /* RFC 9110 token */
    ok_hhead_slice target; /* origin-form target: path [ "?" query ] */
    ok_hhead_slice path;   /* target before first '?' */
    ok_hhead_slice query;  /* target after first '?' */
    unsigned major;        /* 0..9 */
    unsigned minor;        /* 0..9 */
    int has_query;         /* 1 iff '?' appeared in target */
} ok_hhead_req_line;

/* One validated header line returned by ok_hhead_next_header().
 * All pointers lie within the caller's buffer:
 *   colon    points to ':' immediately after name (name.p + name.len)
 *   value    is trimmed of leading and trailing SP/HTAB
 *   line_end points to the '\r' of the line's terminating CRLF. */
typedef struct ok_hhead_field {
    ok_hhead_slice name;
    ok_hhead_slice value;
    const char *colon;
    const char *line_end;
} ok_hhead_field;

/* Zero-allocation cursor over header lines inside a caller-owned head buffer. */
typedef struct ok_hhead_parser {
    const char *cur;      /* next unread byte (header line or terminating CRLF) */
    const char *buf_end;  /* end of the caller's head buffer */
    unsigned n_headers;   /* validated headers yielded so far */
    unsigned max_headers; /* 0 = unlimited */
    unsigned limit_mode;  /* OK_HHEAD_LIMIT_* */
    int done;             /* 1 once the empty line CRLF has been consumed */
} ok_hhead_parser;

/* Result codes for ok_hhead_next_header(). */
enum {
    OK_HHEAD_HEADER = 1,   /* *out populated; cursor advanced to the next line */
    OK_HHEAD_DONE = 0,     /* consumed empty line CRLF; hp->cur now points past head */
    OK_HHEAD_BAD = -1,     /* malformed line (bad CRLF, name token or value byte) */
    OK_HHEAD_TOO_MANY = -2 /* non-empty header line exceeds hp->max_headers */
};

/* ---- ASCII character and token predicates -------------------------------- */

static inline unsigned char ok_hhead_lower(unsigned char ch)
{
    return (ch >= 'A' && ch <= 'Z') ? (unsigned char)(ch + 32) : ch;
}

static inline int ok_hhead_is_alnum(unsigned char ch)
{
    return (ch >= '0' && ch <= '9') || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z');
}

/* RFC 9110 tchar. */
static inline int ok_hhead_is_tchar(unsigned char ch)
{
    if (ok_hhead_is_alnum(ch)) return 1;
    switch (ch) {
    case '!': case '#': case '$': case '%': case '&': case '\'': case '*': case '+':
    case '-': case '.': case '^': case '_': case '`': case '|': case '~':
        return 1;
    default:
        return 0;
    }
}

static inline int ok_hhead_is_token(const char *s, size_t len)
{
    size_t i;
    if (!s || len == 0) return 0;
    for (i = 0; i < len; i++)
        if (!ok_hhead_is_tchar((unsigned char)s[i])) return 0;
    return 1;
}

/* Visible ASCII only (0x21..0x7E): request-target, Location. */
static inline int ok_hhead_visible_ok(const char *s, size_t len)
{
    size_t i;
    if (len && !s) return 0;
    for (i = 0; i < len; i++) {
        unsigned char ch = (unsigned char)s[i];
        if (ch <= 0x20 || ch >= 0x7F) return 0;
    }
    return 1;
}

/* Header field-value bytes: HTAB, SP, visible ASCII, and (when !ascii_only)
 * obs-text (>= 0x80). Rejects NUL, CR, LF, other control bytes and DEL. */
static inline int ok_hhead_value_ok(const char *s, size_t len, int ascii_only)
{
    size_t i;
    if (len && !s) return 0;
    for (i = 0; i < len; i++) {
        unsigned char ch = (unsigned char)s[i];
        if (ch == '\t' || (ch >= 0x20 && ch < 0x7F) || (ch >= 0x80 && !ascii_only)) continue;
        return 0;
    }
    return 1;
}

static inline int ok_hhead_ieqn(const char *a, size_t n, const char *b)
{
    size_t i;
    if (!b || (n && !a)) return 0;
    for (i = 0; i < n; i++)
        if (!b[i] || ok_hhead_lower((unsigned char)a[i]) != ok_hhead_lower((unsigned char)b[i]))
            return 0;
    return b[n] == '\0';
}

/* ---- Line framing, request line, header iteration, Content-Length -------- */

/* Returns a pointer to the '\r' of the CRLF ending the line at p[0..stop-p),
 * rejecting missing CRLF and bare LF. Any bare CR inside a line is rejected by
 * token/target/version/value validation (or earlier by ok_hhead_scan_end /
 * OK_HHEAD_PRESCAN_CRLF_NUL). */
static inline const char *ok_hhead_line_end(const char *p, const char *stop)
{
    const char *nl;
    if (!p || !stop || p >= stop) return NULL;
    nl = (const char *)memchr(p, '\n', (size_t)(stop - p));
    if (!nl || nl == p || nl[-1] != '\r') return NULL;
    return nl - 1;
}

/* Incremental strict-CRLF end-of-head scanner (read-only, zero-allocation).
 * Resumes from *scanned (resetting to 0 if *scanned > min(len, max_head)).
 * Every check at index i reads only buf[i-2..i]. Rejects bare CR, bare LF and
 * an empty request line ("\r\n" at offset 0).
 *
 * Returns:
 *   1: complete head found; *head_len set through "\r\n\r\n", *scanned = 0
 *   0: incomplete (< max_head bytes); *scanned updated
 *  -400: bare CR, bare LF, empty request line, or invalid arguments
 *  -431: no end-of-head within max_head bytes (len >= max_head). */
static inline int ok_hhead_scan_end(const char *buf, size_t len, size_t max_head,
                                    size_t *scanned, size_t *head_len)
{
    size_t lim, i;
    if (!scanned || !head_len || (!buf && len)) return -400;
    lim = len < max_head ? len : max_head;
    i = *scanned <= lim ? *scanned : 0;
    for (; i < lim; i++) {
        if (buf[i] != '\n') {
            if (i > 0 && buf[i - 1] == '\r') return -400;
            continue;
        }
        if (i == 0 || buf[i - 1] != '\r') return -400;
        if (i >= 3 && buf[i - 2] == '\n') {
            *head_len = i + 1;
            *scanned = 0;
            return 1;
        }
        if (i == 1) return -400; /* empty request line */
    }
    *scanned = lim;
    return len >= max_head ? -431 : 0;
}

static inline int ok_hhead_target_ok(ok_hhead_slice tgt, unsigned flags)
{
    if (!tgt.p || tgt.len == 0 || tgt.p[0] != '/') return 0;
    if (!ok_hhead_visible_ok(tgt.p, tgt.len)) return 0;
    if ((flags & OK_HHEAD_NO_FRAGMENT) && memchr(tgt.p, '#', tgt.len) != NULL) return 0;
    return 1;
}

static inline int ok_hhead_parse_version(ok_hhead_slice ver, unsigned ver_mode,
                                         unsigned *maj, unsigned *min_v)
{
    if (!ver.p || ver.len != 8 || memcmp(ver.p, "HTTP/", 5) != 0 || ver.p[6] != '.' ||
        ver.p[5] < '0' || ver.p[5] > '9' || ver.p[7] < '0' || ver.p[7] > '9')
        return 400;
    *maj = (unsigned)(ver.p[5] - '0');
    *min_v = (unsigned)(ver.p[7] - '0');
    switch (ver_mode) {
    case OK_HHEAD_VER_11_ONLY:
        if (*maj != 1 || *min_v != 1) return 505;
        break;
    case OK_HHEAD_VER_10_11:
        if (*maj != 1 || *min_v > 1) return 505;
        break;
    case OK_HHEAD_VER_1X:
        if (*maj != 1) return 505;
        break;
    default:
        return 400;
    }
    return 0;
}

/* Parse the request line at the start of buf[0..len) under *pol and position
 * *hp at the first header line. Returns 0 on success, or an HTTP error status:
 * 400 (malformed), 414 (target > pol->max_target), 505 (unsupported version). */
static inline int ok_hhead_begin(ok_hhead_parser *hp, const char *buf, size_t len,
                                 const ok_hhead_policy *pol, ok_hhead_req_line *out)
{
    const char *stop, *le, *sp1, *tstart, *sp2, *qmark;
    ok_hhead_slice meth, tgt, ver;
    unsigned maj = 0, min_v = 0;
    int vst;

    if (!hp || !pol || !out || (!buf && len)) return 400;
    memset(hp, 0, sizeof *hp);
    memset(out, 0, sizeof *out);
    if (len == 0) return 400;

    if (pol->flags & OK_HHEAD_PRESCAN_CRLF_NUL) {
        size_t i;
        for (i = 0; i < len; i++) {
            if (buf[i] == '\0') return 400;
            if (buf[i] == '\r' && (i + 1 >= len || buf[i + 1] != '\n')) return 400;
            if (buf[i] == '\n' && (i == 0 || buf[i - 1] != '\r')) return 400;
        }
    }

    stop = buf + len;
    le = ok_hhead_line_end(buf, stop);
    if (!le) return 400;

    sp1 = (const char *)memchr(buf, ' ', (size_t)(le - buf));
    if (!sp1) return 400;
    meth.p = buf;
    meth.len = (size_t)(sp1 - buf);
    if ((pol->max_method && meth.len > pol->max_method) || !ok_hhead_is_token(meth.p, meth.len))
        return 400;

    tstart = sp1 + 1;
    if (pol->flags & OK_HHEAD_VERSION_BEFORE_TARGET) {
        sp2 = (const char *)memchr(tstart, ' ', (size_t)(le - tstart));
        if (!sp2) return 400;
        tgt.p = tstart;
        tgt.len = (size_t)(sp2 - tstart);
        if (pol->max_target && tgt.len > pol->max_target) return 414;
        ver.p = sp2 + 1;
        ver.len = (size_t)(le - ver.p);
        vst = ok_hhead_parse_version(ver, pol->version_mode, &maj, &min_v);
        if (vst) return vst;
        if (!ok_hhead_target_ok(tgt, pol->flags)) return 400;
    } else {
        for (sp2 = tstart; sp2 < le && (unsigned char)*sp2 > 0x20 && (unsigned char)*sp2 < 0x7F;
             sp2++) {}
        tgt.p = tstart;
        tgt.len = (size_t)(sp2 - tstart);
        if (pol->max_target && tgt.len > pol->max_target) return 414;
        if (sp2 >= le || *sp2 != ' ' || tgt.len == 0 || tgt.p[0] != '/' ||
            ((pol->flags & OK_HHEAD_NO_FRAGMENT) && memchr(tgt.p, '#', tgt.len) != NULL))
            return 400;
        ver.p = sp2 + 1;
        ver.len = (size_t)(le - ver.p);
        vst = ok_hhead_parse_version(ver, pol->version_mode, &maj, &min_v);
        if (vst) return vst;
    }

    qmark = (const char *)memchr(tgt.p, '?', tgt.len);
    out->method = meth;
    out->target = tgt;
    if (qmark) {
        out->path.p = tgt.p;
        out->path.len = (size_t)(qmark - tgt.p);
        out->query.p = qmark + 1;
        out->query.len = tgt.len - out->path.len - 1;
        out->has_query = 1;
    } else {
        out->path = tgt;
        out->query.p = "";
        out->query.len = 0;
        out->has_query = 0;
    }
    out->major = maj;
    out->minor = min_v;

    hp->cur = le + 2;
    hp->buf_end = stop;
    hp->n_headers = 0;
    hp->max_headers = pol->max_headers;
    hp->limit_mode = pol->limit_mode;
    hp->done = 0;
    return 0;
}

/* Position *hp directly at the start of a header section (e.g. after a status
 * line when parsing an HTTP response head). */
static inline void ok_hhead_init_headers(ok_hhead_parser *hp, const char *buf, size_t len,
                                         unsigned max_headers, unsigned limit_mode)
{
    hp->cur = buf;
    hp->buf_end = len ? buf + len : buf;
    hp->n_headers = 0;
    hp->max_headers = max_headers;
    hp->limit_mode = limit_mode;
    hp->done = 0;
}

/* Parse and validate the next header line:
 *   field-name ":" OWS field-value OWS CRLF
 * Rejects missing/bare CR/LF, missing ':', non-token names (including empty
 * names, obs-fold and whitespace before ':') and control/DEL bytes in values.
 * Enforces hp->max_headers according to hp->limit_mode. */
static inline int ok_hhead_next_header(ok_hhead_parser *hp, ok_hhead_field *out)
{
    const char *le, *col, *val, *ve;
    size_t nlen, vlen;
    int over;

    if (!hp || !out || hp->done) return OK_HHEAD_BAD;
    le = ok_hhead_line_end(hp->cur, hp->buf_end);
    if (!le) return OK_HHEAD_BAD;
    if (le == hp->cur) {
        hp->cur = le + 2;
        hp->done = 1;
        return OK_HHEAD_DONE;
    }
    over = hp->max_headers && hp->n_headers >= hp->max_headers;
    if (over && hp->limit_mode == OK_HHEAD_LIMIT_BEFORE_SYNTAX) return OK_HHEAD_TOO_MANY;

    col = (const char *)memchr(hp->cur, ':', (size_t)(le - hp->cur));
    if (!col) return OK_HHEAD_BAD;
    nlen = (size_t)(col - hp->cur);
    if (!ok_hhead_is_token(hp->cur, nlen)) return OK_HHEAD_BAD;
    if (over && hp->limit_mode == OK_HHEAD_LIMIT_AFTER_NAME) return OK_HHEAD_TOO_MANY;

    val = col + 1;
    ve = le;
    while (val < ve && (*val == ' ' || *val == '\t')) val++;
    while (ve > val && (ve[-1] == ' ' || ve[-1] == '\t')) ve--;
    vlen = (size_t)(ve - val);
    if (!ok_hhead_value_ok(val, vlen, 0)) return OK_HHEAD_BAD;
    if (over) return OK_HHEAD_TOO_MANY;

    out->name.p = hp->cur;
    out->name.len = nlen;
    out->value.p = val;
    out->value.len = vlen;
    out->colon = col;
    out->line_end = le;
    hp->cur = le + 2;
    hp->n_headers++;
    return OK_HHEAD_HEADER;
}

/* Strict Content-Length decoding: 1..max_dig ASCII digits only (no sign,
 * whitespace, comma or hex prefix), with max_dig in 1..OK_HHEAD_CL_MAX_DIGITS
 * (19, so uint64_t cannot overflow). Returns 0 on success or -1 on error. */
static inline int ok_hhead_parse_content_length(ok_hhead_slice s, size_t max_dig, uint64_t *out)
{
    uint64_t acc = 0;
    size_t i;
    if (!out || max_dig == 0 || max_dig > OK_HHEAD_CL_MAX_DIGITS) return -1;
    if (!s.p || s.len == 0 || s.len > max_dig) return -1;
    for (i = 0; i < s.len; i++) {
        unsigned char ch = (unsigned char)s.p[i];
        if (ch < '0' || ch > '9') return -1;
        acc = acc * 10u + (uint64_t)(ch - '0');
    }
    *out = acc;
    return 0;
}

#endif /* OK_HTTP_HEAD_H */
