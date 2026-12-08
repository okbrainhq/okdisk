Unmodified `picohttpparser.[ch]` and `test.c` from
https://github.com/h2o/picohttpparser/tree/dd573d8fa9264c646a400e96ce9f07dea6f156e4 .
The test-only `picotest/picotest.[ch]` are from its pinned submodule
https://github.com/h2o/picotest/tree/70b9797596d81896cba49e5918fd5b1edf57269b .
The MIT licenses and copyright notices are included in the source files.
Only `picohttpparser.c` is linked into the server. Nothing is fetched at build time.
Run upstream tests with `make -f linux/native-dav/native.mk native-dav-parser-test`.
