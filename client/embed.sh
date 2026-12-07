#!/bin/sh
# Emit byte arrays (no trailing NUL) using only stock macOS tools.
set -eu
export LC_ALL=C
for asset in 'web_html:index.html' 'web_js:app.js' 'web_css:style.css'; do
    symbol=${asset%%:*}
    path=client/${asset#*:}
    test -r "$path"
    printf 'static const unsigned char %s[] = {\n' "$symbol"
    od -A n -v -t u1 "$path" | awk '{ for (i=1; i<=NF; ++i) printf "%s,", $i; print "" }'
    printf '};\n'
done
