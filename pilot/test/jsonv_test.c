/* Focused checks for pilot/insights/jsonv.c: what may be embedded verbatim in a response. */
#include "jsonv.h"

#include <stdio.h>
#include <string.h>

static int failures;

static void expect(const char *s, int valid, int has_error)
{
    int err = -1, rc = jsonv_object(s, strlen(s), &err);
    if ((rc == 0) != valid || (valid && err != has_error)) {
        printf("FAIL: %s -> rc=%d has_error=%d (want valid=%d has_error=%d)\n", s, rc, err, valid, has_error);
        failures++;
    }
}

int main(void)
{
    char deep[200], bad_utf8[] = "{\"a\":\"\xC0\xAF\"}", ctl[] = "{\"a\":\"x\x01y\"}";
    char nul[] = "{\"a\":1}\0{}", san[] = "ok\xFF\xE2\x82";

    expect("{\"ok\":true,\"stores\":[],\"warnings\":[]}", 1, 0);
    expect("  {\"a\":[1,-2.5e+3,0.0,true,false,null,{\"b\":\"\\u00e9\\n\"}]}\n", 1, 0);
    expect("{\"ok\":false,\"error\":\"locked\",\"message\":\"m\"}", 1, 1);
    expect("{\"error\":\"\"}", 1, 0);                    /* empty code is not an error */
    expect("{\"error\":false}", 1, 0);                   /* non-string code is not an error */
    expect("{\"\\u0065rror\":\"x\"}", 1, 1);             /* escaped key still names "error" */
    expect("{\"error\":\"x\",\"error\":\"\"}", 1, 0);    /* last member wins */
    expect("{\"x\":{\"error\":\"nested\"}}", 1, 0);      /* only the top level counts */
    expect("{\"errors\":\"x\"}", 1, 0);
    expect("[]", 0, 0);
    expect("\"s\"", 0, 0);
    expect("", 0, 0);
    expect("{", 0, 0);
    expect("{}{}", 0, 0);
    expect("{} x", 0, 0);
    expect("{\"a\":1,}", 0, 0);
    expect("{\"a\":01}", 0, 0);
    expect("{\"a\":1.}", 0, 0);
    expect("{\"a\":+1}", 0, 0);
    expect("{\"a\":tru}", 0, 0);
    expect("{\"a\":\"\\x\"}", 0, 0);
    expect("{\"a\":\"\\u12\"}", 0, 0);
    expect("{'a':1}", 0, 0);
    expect("{\"a\":1}</script>", 0, 0);
    expect(bad_utf8, 0, 0);
    expect(ctl, 0, 0);
    if (jsonv_object(nul, sizeof nul - 1, NULL) == 0) {
        printf("FAIL: embedded NUL accepted\n");
        failures++;
    }
    /* depth limit: 64 nested containers pass, 65 fail */
    for (int depth = 64; depth <= 65; depth++) {
        size_t n = 0;
        deep[n++] = '{';
        memcpy(deep + n, "\"a\":", 4), n += 4;
        for (int i = 1; i < depth; i++) deep[n++] = '[';
        for (int i = 1; i < depth; i++) deep[n++] = ']';
        deep[n++] = '}';
        deep[n] = '\0';
        expect(deep, depth == 64, 0);
    }
    utf8_sanitize(san, strlen(san));
    if (strcmp(san, "ok???") != 0) {
        printf("FAIL: utf8_sanitize -> %s\n", san);
        failures++;
    }
    if (failures) return 1;
    printf("jsonv_test: ok\n");
    return 0;
}
