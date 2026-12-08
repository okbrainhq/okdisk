# Native WebDAV transport

`make native-dav` builds the optional `build/okdisk-dav` and its `build/okdiskctl`
sibling. It does not change the app or select the native backend in the Python
service. Example (use private scratch state):

```sh
build/okdisk-dav --state "$scratch/state" --host 127.0.0.1 --port 8773
```

Defaults are `127.0.0.1`, port `8773`, read-only, and `--max-bytes 1073741824`.
Use `--writable` to opt in. `--ctl PATH` overrides the executable; otherwise the
binary resolves `okdiskctl` next to the actual running executable, not via
`PATH`. Trust that installation directory and any explicit override. Standalone
port `0` selects an ephemeral port reported on stderr. A specific IPv4 or IPv6
literal can be selected (e.g. `--host ::1`); wildcard binds are refused. This
is plain HTTP with no authentication or TLS. Only expose it on trusted hosts
or networks.

There is no filesystem fallback or separate admin/API dispatcher. All listeners
reject browser requests with `Origin` or with `Sec-Fetch-Site` other than `none`
or `same-origin`. A loopback listener also requires a loopback Host authority:
`localhost`, a `127/8` literal or a bracketed IPv6 loopback literal, with an
optional numeric port. Non-loopback listeners still require a nonempty Host.

## Requests and scratch

- Read methods: OPTIONS, PROPFIND, HEAD and GET. With writes enabled, the
  transport also admits PUT, MKCOL, DELETE, MOVE, COPY, PROPPATCH, LOCK and
  UNLOCK. The DAV handler decides which targets and options are permitted.
- PUT requires `Content-Length` (zero is valid) or `Transfer-Encoding: chunked`.
  It streams to a `0600` file in a per-process `0700` `okdisk-dav.*` directory
  under trusted `TMPDIR` (default `/tmp`). Upload names do not incorporate the
  request target. `--max-bytes` limits the decoded size of a single PUT *and*
  aggregate outstanding upload reservations in this process. Known lengths are
  reserved up front; chunked bodies reserve before each chunk is written. The
  same numeric limit is passed separately to the store and mutation layers.
  Oversize bodies receive 413; lack of aggregate staging capacity receives 507.
  The transport removes uploads on completion, rejection, disconnect, timeout
  and orderly drain. An uncatchable process kill can leave private scratch for
  manual cleanup once the server is no longer running.
- PROPFIND, PROPPATCH and LOCK can carry up to 64 KiB of XML in memory, with
  either framing. Other methods reject chunked framing and nonzero lengths.
  Only the `chunked` transfer coding is supported; chunk-size lines and chunk
  count are bounded and trailers are refused. Repeated or folded headers,
  ambiguous framing, non-identity content encodings and partial PUT are
  refused. A framing rejection closes the connection without reading the body.
- `100 Continue` is sent only after validating headers, framing, method, mode,
  and the peer's preflight, plus opening/reserving PUT scratch. Data-dependent
  checks (such as decoded length for chunked requests) happen during receipt.
  The peer hook `int nd_preflight(const nd_request *)` must be side-effect free;
  return 0 or an HTTP error status. It runs with headers only initially, and
  runs again with the completed body just before dispatching a mutation. At
  dispatch `nd_request.upload_path` is borrowed for this request, points to a
  closed file, and is non-NULL only for PUT; `body_len` counts decoded bytes,
  and `body` is NULL for PUT. Do not retain, move or unlink the staged file.
  Mutations must still recheck preconditions and `nd_is_writable()` under their
  commit lock. `int nd_mutations_init(const char *, uint64_t, const char *)`
  returns 0 on success and runs at startup even in read-only mode.
- Eight fixed workers each handle one connection at a time; excess connections
  receive a best-effort 503. Headers are capped at 16 KiB and 64 fields; one
  HTTP/1.1 connection serves up to 100 requests, preserving pipelined bytes.
  Headers and XML share a 10 s absolute deadline. PUT has a 10 s body-idle
  deadline and a 120 s absolute request deadline. A response uses one 120 s
  output deadline, shortened by shutdown.

## Managed mode

Pass `--listen-fd N --control-fd M` together instead of `--host`/`--port`.
The listener must already be bound to a specific IPv4/IPv6 address and listening;
its address and port are read with `getsockname`. Control is a connected,
full-duplex stream (e.g. a socketpair). The parent can close its local reference
 to the listener after passing it. The native process marks both inherited fds
close-on-exec and closes them in fork-only startup supervisors.

The process sends `!` only after store, mutations, scratch and workers are
initialized. Then send one-byte commands and read their one-byte replies:

| Command | Effect before `=` reply |
| --- | --- |
| `R` | Switch to read-only. A pending body cannot become a write, even after a later `W`. |
| `W` | Enable new writes. |
| `D` | Stop admission, close the listener, and begin drain. |

Control EOF, SIGINT and SIGTERM also begin drain. Incomplete requests are
interrupted; active dispatches have up to two seconds for network output before
client sockets are shut down. Already-running storage work keeps the storage
layer's own completion limits; the process joins workers before exiting.

Run `make test-native-dav-transport` with the store and mutation peers integrated.
It runs vendored parser tests and private loopback socket tests. The parser-only
target is `make -f linux/native-dav/native.mk native-dav-parser-test`.
