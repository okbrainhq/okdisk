# Vendored WebDAV stack

The network share (Admin UI → **Sharing**) is served by
[WsgiDAV](https://github.com/mar10/wsgidav) on top of
[cheroot](https://github.com/cherrypy/cheroot). They are vendored here so the daemon keeps
starting with nothing but the Python standard library: no `pip install` at run time, no network
access, and no extra files to install next to the macOS app (`macos/bundle.sh` copies this
directory into `Contents/Resources/service/vendor`).

`okdisk_service/dav.py` puts this directory on `sys.path` and imports it lazily, so nothing here
is touched unless the share is enabled.

| Package | Version | Why |
|---|---|---|
| `wsgidav` | 4.4.1 | WebDAV protocol: PROPFIND/PROPPATCH, locks, dead properties, ranges |
| `cheroot` | 11.1.2 | HTTP/1.1 server: keep-alive, chunked bodies, `Expect: 100-continue` |
| `defusedxml`, `json5`, `PyYAML`, `Jinja2`, `MarkupSafe`, `more-itertools`, `jaraco.functools` | see `pip` output | WsgiDAV dependencies |

This is a stopgap: the goal is a native implementation with no third-party code. When that lands,
delete this directory and the `sys.path` line in `dav.py`.

## Refreshing

```bash
rm -rf /tmp/vend linux/service/vendor
python3 -m pip install --target /tmp/vend "wsgidav==4.4.1" "cheroot==11.1.2"
mkdir -p linux/service/vendor
cp -R /tmp/vend/. linux/service/vendor/
rm -rf linux/service/vendor/bin
find linux/service/vendor -name '__pycache__' -type d -prune -exec rm -rf {} +
find linux/service/vendor -name '*.so' -delete   # keep it pure Python so macOS and Linux share it
python3 -I linux/tests/service_test.py ShareTests
```

The compiled `.so` files (`markupsafe/_speedups`, `yaml/_yaml`) are optional acceleration:
both packages fall back to pure Python, which keeps one vendored tree valid on every platform.
