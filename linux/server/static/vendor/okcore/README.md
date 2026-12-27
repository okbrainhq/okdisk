# Vendored OkCore theme

`ok-theme.css` is an exact copy of OkCore `web/ok-theme.css`: the shared OKDisk look (colours, type,
buttons, form fields, cards, badges, tables, dialogs), scoped to `.ok-theme`. Do not edit it here.
OKDisk's own layout and components are in `../../app.css`, loaded after it.

`make native` embeds the file in `okdisk-native`, which serves it at
`/static/vendor/okcore/ok-theme.css`. Building needs no OkCore checkout and no network.

## Update

From the OKDisk repository root, with a local OkCore checkout:

```sh
cp /path/to/okcore/web/ok-theme.css linux/server/static/vendor/okcore/ok-theme.css
git diff --stat -- linux/server/static/vendor/okcore/ok-theme.css
make native && make native-check
```

Then open the Admin UI (`make native-run`) and check it before committing. A class or `--ok-*` token
renamed in the theme must be renamed in `app.css` and the markup too.
