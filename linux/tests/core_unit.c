/* core_unit.c - unit tests for OKDisk core primitives (sha256, JSON, validation, records). */
#include "okd.h"
#include <stdlib.h>
#include <string.h>

static int failures, checks;
#define CHECK(cond)                                                                \
    do {                                                                           \
        checks++;                                                                  \
        if (!(cond)) {                                                             \
            failures++;                                                            \
            fprintf(stderr, "FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond);        \
        }                                                                          \
    } while (0)

static void test_sha(void) {
    char h[OKD_SHA_HEX + 1];
    sha_hex("", 0, h);
    CHECK(!strcmp(h, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"));
    sha_hex("abc", 3, h);
    CHECK(!strcmp(h, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"));
    const char *m = "abcdbcdecdefdefgefghfghighijhijkijkljklmklmnlmnomnopnopq";
    sha_hex(m, strlen(m), h);
    CHECK(!strcmp(h, "248d6a61d20638b8e5c026930c3e6039a33ce45964ff2167f6ecedd419db06c1"));
    /* incremental, odd chunking, 1 million 'a' */
    okd_sha s;
    sha_init(&s);
    char buf[1000];
    memset(buf, 'a', sizeof buf);
    for (int i = 0; i < 1000; i++) {
        sha_update(&s, buf, 1 + i % 63);
        sha_update(&s, buf, 999 - i % 63);
    }
    sha_final_hex(&s, h);
    CHECK(!strcmp(h, "cdc76e5c9914fb9281a1c7e284d73e67f1809a48a497200e046d39ccc7112cd0"));

    /* Nonuniform binary input, unaligned loads, a Merkle-sized batch and
     * a two-block final pad. Expected digest computed with Python hashlib. */
    unsigned char data[65536 + 57 + 1];
    for (size_t i = 0; i < sizeof data - 1; i++) data[i + 1] = (unsigned char)(i * 73 + i / 251);
    const char *want = "75a2a63a5fdc7b154e2698c7c1cac740f6426c3cd3f6857ebc7669bad3eab15a";
    sha_hex(data + 1, sizeof data - 1, h);
    CHECK(!strcmp(h, want));
    for (size_t split = 0; split <= 65; split++) {
        sha_init(&s);
        sha_update(&s, data + 1, split);
        sha_update(&s, data + 1 + split, sizeof data - 1 - split);
        sha_final_hex(&s, h);
        CHECK(!strcmp(h, want));
    }

    /* Alternate buffered and direct blocks, ending exactly at 64 KiB. */
    sha_init(&s);
    for (size_t i = 0; i < 65536; i += 1024) {
        const unsigned char *p = data + 1 + i;
        sha_update(&s, p, 63);
        sha_update(&s, p + 63, 2);
        sha_update(&s, p + 65, 1024 - 65);
    }
    sha_final_hex(&s, h);
    CHECK(!strcmp(h, "8f36db66897e492378dd0c1c5302d0c5b2181b1467e1d5cb82b076300a1a4979"));
}

static void test_json(void) {
    okd_err e;
    const char *txt = "{\"a\":\"x\\u0001y\",\"n\":-12,\"arr\":[1,true,null,{\"k\":\"v\"}]}";
    jnode *j = json_parse(txt, strlen(txt), &e);
    CHECK(j != NULL);
    long long n = 0;
    CHECK(jint(j, "n", &n) == 0 && n == -12);
    CHECK(jstr(j, "a") && !strcmp(jstr(j, "a"), "x\001y"));
    CHECK(jget(j, "arr") && jget(j, "arr")->n == 4);
    json_free(j);
    const char *bad[] = {"", "{", "{\"a\":}", "[1,]", "{\"a\":1}x", "\"\\u0000\"", "{\"a\":1,\"a\":2}", "01x",
                         "[\"\x01\"]", "99999999999999999999"};
    for (size_t i = 0; i < sizeof bad / sizeof bad[0]; i++) {
        jnode *b = json_parse(bad[i], strlen(bad[i]), &e);
        if (i == 6) {
            /* duplicate keys parse, but lookups refuse the ambiguous key */
            CHECK(b && jget(b, "a") == NULL);
        } else {
            CHECK(b == NULL);
        }
        json_free(b);
    }
    char deep[200];
    memset(deep, '[', 100);
    memset(deep + 100, ']', 100);
    CHECK(json_parse(deep, 200, &e) == NULL); /* depth bound */
    okd_jw w;
    jw_init(&w);
    jw_obj(&w, NULL);
    jw_str(&w, "s", "q\"\\\n\x01");
    jw_arr(&w, "a");
    jw_int(&w, NULL, 1);
    jw_bool(&w, NULL, 0);
    jw_end_arr(&w);
    jw_end_obj(&w);
    CHECK(!strcmp(buf_cstr(&w.b), "{\"s\":\"q\\\"\\\\\\n\\u0001\",\"a\":[1,false]}"));
    jnode *rt = json_parse(w.b.p, w.b.len, &e);
    CHECK(rt && !strcmp(jstr(rt, "s"), "q\"\\\n\x01"));
    json_free(rt);
    jw_free(&w);
}

static void test_validation(void) {
    CHECK(valid_logical_path("a"));
    CHECK(valid_logical_path("a/b c/d.txt"));
    CHECK(!valid_logical_path(""));
    CHECK(!valid_logical_path("/a"));
    CHECK(!valid_logical_path("a/"));
    CHECK(!valid_logical_path("a//b"));
    CHECK(!valid_logical_path("../a"));
    CHECK(!valid_logical_path("a/./b"));
    CHECK(!valid_logical_path("a/\nb"));
    CHECK(!valid_logical_path("a\\b"));
    char longp[2000];
    memset(longp, 'x', sizeof longp - 1);
    longp[sizeof longp - 1] = 0;
    CHECK(!valid_logical_path(longp));
    CHECK(path_is_within("/a/b", "/a"));
    CHECK(path_is_within("/a", "/a"));
    CHECK(!path_is_within("/ab", "/a"));
    CHECK(path_is_within("/x", "/"));
    CHECK(is_hex_id("0123456789abcdef0123456789abcdef", 32));
    CHECK(!is_hex_id("0123456789ABCDEF0123456789abcdef", 32));
    CHECK(!is_hex_id("0123", 32));
    CHECK(valid_idem_key("abc-123"));
    CHECK(!valid_idem_key("a b"));
    CHECK(!valid_name(""));
    CHECK(valid_name("Docs 2026"));
    char id[OKD_ID_HEX + 1], id2[OKD_ID_HEX + 1];
    okd_err e;
    CHECK(okd_random_id(id, &e) == 0 && okd_random_id(id2, &e) == 0 && is_hex_id(id, 32) && strcmp(id, id2));
}

static void test_records(void) {
    okd_record d, r;
    memset(&d, 0, sizeof d);
    strcpy(d.catalog_id, "0123456789abcdef0123456789abcdef");
    strcpy(d.dir_id, "11111111111111111111111111111111");
    strcpy(d.txid, "22222222222222222222222222222222");
    d.gen = 2;
    strcpy(d.parent, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855");
    d.epoch = 1;
    d.replicas = 2;
    d.nstores = 2;
    strcpy(d.stores[0], "33333333333333333333333333333333");
    strcpy(d.stores[1], "44444444444444444444444444444444");
    strcpy(d.op, "put");
    d.path = "dir/file.bin";
    strcpy(d.object, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad");
    d.size = 3;
    d.idem = "k1";
    d.time = 1;
    okd_buf b;
    buf_init(&b);
    record_serialize(&d, &b);
    okd_err e;
    CHECK(record_parse(b.p, b.len, &r, &e) == 0);
    CHECK(r.gen == 2 && !strcmp(r.path, "dir/file.bin") && r.nstores == 2 && !strcmp(r.idem, "k1"));
    char h[OKD_SHA_HEX + 1];
    sha_hex(b.p, b.len, h);
    CHECK(!strcmp(h, r.hash));
    record_free(&r);
    /* rejections: R/stores mismatch, duplicate store, bad op, traversal, gen-1 parent rules */
    okd_record bad = d;
    bad.replicas = 3;
    record_serialize(&bad, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0);
    bad = d;
    strcpy(bad.stores[1], bad.stores[0]);
    record_serialize(&bad, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0);
    bad = d;
    strcpy(bad.op, "chmod");
    record_serialize(&bad, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0);
    bad = d;
    bad.path = "../etc/passwd";
    record_serialize(&bad, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0);
    bad = d;
    bad.gen = 1;
    record_serialize(&bad, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0);
    /* a flipped byte changes the hash and the parent link no longer matches */
    record_serialize(&d, &b);
    b.p[b.len - 3] ^= 1;
    if (record_parse(b.p, b.len, &r, &e) == 0) {
        CHECK(strcmp(r.hash, h) != 0);
        record_free(&r);
    }
    /* a v1 record serializes without the v2 keys (its bytes, and so every existing hash, unchanged) */
    record_serialize(&d, &b);
    CHECK(!strstr(buf_cstr(&b), "new_path") && !strstr(buf_cstr(&b), "\"trash\""));
    /* v2 tree operations round-trip; their extra fields only where they belong */
    okd_record t = d;
    t.idem = "";
    strcpy(t.op, "folder_rename");
    t.path = "a/b";
    t.new_path = "c/d";
    t.object[0] = 0;
    t.size = 0;
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) == 0);
    CHECK(r.new_path && !strcmp(r.new_path, "c/d") && !strcmp(r.path, "a/b"));
    record_free(&r);
    t.new_path = "a/b/c"; /* into itself */
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0);
    t.new_path = "a"; /* onto its own parent chain */
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0);
    t.new_path = "../x";
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0);
    t.new_path = NULL;
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0); /* folder_rename needs a target */
    strcpy(t.op, "restore");
    t.path = "a/b";
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0); /* restore needs the bin item */
    strcpy(t.trash, "55555555555555555555555555555555");
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) == 0);
    CHECK(!strcmp(r.trash, t.trash));
    record_free(&r);
    strcpy(t.op, "trash"); /* a bin id on any other op is refused */
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0);
    t.trash[0] = 0;
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) == 0);
    record_free(&r);
    t.new_path = "x"; /* a target on any other op is refused */
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0);
    t.new_path = NULL;
    strcpy(t.op, "dir_rename");
    t.name = "";
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0);
    t.name = "New name";
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) == 0);
    record_free(&r);
    strcpy(t.op, "dir_restore");
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) != 0);
    strcpy(t.op, "dir_trash");
    record_serialize(&t, &b);
    CHECK(record_parse(b.p, b.len, &r, &e) == 0);
    record_free(&r);
    /* hand-written: a non-string or malformed bin id */
    const char *raw1 = "{\"format\":\"okdisk-commit-v1\",\"catalog_id\":\"0123456789abcdef0123456789abcdef\","
                       "\"dir_id\":\"11111111111111111111111111111111\",\"generation\":1,\"parent\":\"\","
                       "\"txid\":\"22222222222222222222222222222222\",\"epoch\":1,\"replicas\":1,"
                       "\"stores\":[\"33333333333333333333333333333333\"],\"op\":\"dir_trash\",\"name\":\"\","
                       "\"path\":\"\",\"object\":\"\",\"size\":0,\"idempotency_key\":\"\",\"prepare\":\"\","
                       "\"old_store\":\"\",\"new_store\":\"\",\"transition\":\"\",\"time\":1,\"trash\":5}\n";
    CHECK(record_parse(raw1, strlen(raw1), &r, &e) != 0);
    CHECK(logical_within("a/b", "a") && logical_within("a", "a") && !logical_within("ab", "a") &&
          !logical_within("a", "a/b"));
    buf_free(&b);
}

int main(void) {
    test_sha();
    test_json();
    test_validation();
    test_records();
    printf("core_unit: %d checks, %d failures\n", checks, failures);
    return failures ? 1 : 0;
}
