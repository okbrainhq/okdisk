`make native-dav` builds the optional `build/okdisk-dav` and its sibling
`build/okdiskctl`. It does not change the app or the Python service. Use only
private scratch state, e.g. `build/okdisk-dav --state "$scratch/state" --host
127.0.0.1 --port 8773 --max-bytes 1073741824`. The host, port and byte limit
shown are the defaults. Port `0` selects an ephemeral port, printed on stderr.
The byte limit is passed to `nd_store_init`; the transport itself never stages
files. There is no TLS or authentication; binding off IPv4 loopback is refused.

The listener dispatches only OPTIONS, HEAD, GET and PROPFIND to the DAV handler.
There is no filesystem fallback or separate admin/API dispatcher. Only PROPFIND
can carry a nonempty body: use Content-Length, up to 64 KiB of XML. Transfer
codings, folded or repeated fields, and ambiguous framing are deliberately not
supported. Host must name localhost or 127.0.0.1. Origin and cross-site browser
requests are rejected. Rejection closes the connection without reading the body
or granting `100 Continue`.

There are eight fixed workers, each with at most one connection. An excess
connection gets a best-effort 503 and closes. One HTTP/1.1 connection can serve
100 requests, preserving pipelined bytes. Headers are bounded to 16 KiB and 64
fields; the monotonic 10 s request deadline includes idle time, headers and XML.
Response writes share one 120 s deadline. A failed or incomplete response never
permits reuse. SIGINT/SIGTERM stop admission, shut down client sockets and join
the workers. Already-running storage operations retain their own time limits.

Run `make test-native-dav-transport` after integrating the store and handlers.
It runs the vendored parser tests and socket tests on an ephemeral loopback port
with a fresh private store. The parser-only target, which needs neither peer,
is `make -f linux/native-dav/native.mk native-dav-parser-test`.
