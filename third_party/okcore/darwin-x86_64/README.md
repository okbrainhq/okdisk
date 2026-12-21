# OkCore SDK 0.6.0

Self-contained, offline. Built for one host (lib/ and bin/ are native binaries).

    make              # build build/hello from examples/hello using only this dir
    make run PORT=8080
    make verify       # check SHA256SUMS against every file (build/ excluded)
    make fetch DEST=/path/to/vendor/okcore-sdk   # verified offline copy (absolute DEST)

Built for host: Darwin x86_64 (see HOST; `make HOST_CHECK=0` skips the check).

Your own app: compile with
`-std=c11 -D_POSIX_C_SOURCE=200809L -I<sdk>/include` and link `<sdk>/lib/libokcore.a`.
Embed web assets with `<sdk>/bin/ok-embed /path=file ... > assets.h`.

Own event loop? `include/ok/http.h` + `src/ok_web.c` (with private header
`src/ok_http_head.h`) are a self-contained sans-I/O HTTP framework (C11, no OS
headers, no threads): compile ok_web.c into your program, or copy them with
`make vendor-http DEST=/abs/dir`.

Production HTTP/1.1 front with a loopback relay? `include/ok/front.h` (in
lib/libokcore.a, link with -pthread); see docs/front.md in the OkCore repository.

Layout: include/ok/*.h (ok.h, jobs.h, http.h, front.h), src/ok_web.c, src/ok_http_head.h, lib/libokcore.a, bin/ok-embed, bin/ok-sdk,
bin/ok-compare.mjs, web/ (ok.css, ok.js; opt-in live.js, live.css), examples/hello/,
Makefile, LICENSE, VERSION, HOST, SHA256SUMS.
