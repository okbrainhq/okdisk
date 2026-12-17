# OkCore SDK 0.4.2

Self-contained, offline. Built for one host (lib/ and bin/ are native binaries).

    make              # build build/hello from examples/hello using only this dir
    make run PORT=8080
    make verify       # check SHA256SUMS against every file (build/ excluded)
    make fetch DEST=/path/to/vendor/okcore-sdk   # verified offline copy (absolute DEST)

Built for host: Linux aarch64 (see HOST; `make HOST_CHECK=0` skips the check).

Your own app: compile with
`-std=c11 -D_POSIX_C_SOURCE=200809L -I<sdk>/include` and link `<sdk>/lib/libokcore.a`.
Embed web assets with `<sdk>/bin/ok-embed /path=file ... > assets.h`.

Layout: include/ok/*.h (ok.h, jobs.h), lib/libokcore.a, bin/ok-embed, bin/ok-sdk,
bin/ok-compare.mjs, web/ (ok.css, ok.js; opt-in live.js, live.css), examples/hello/,
Makefile, LICENSE, VERSION, HOST, SHA256SUMS.
