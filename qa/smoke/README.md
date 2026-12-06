# Overview smoke test

Drives the packaged `bin/lunar` in a real browser against a temporary data
root, so nothing under `~/.lunar` is touched. From the repository root:

```sh
make smoke
```

It builds the binary, installs `playwright-core` (first run only), starts
`bin/lunar -addr 127.0.0.1:0 -data <tmp>`, runs the journey, restarts on the
same store to verify persistence, and removes the temporary directory.

Needs Node 20+ and a Chromium/Chrome. Set `CHROME_PATH` to choose one;
otherwise a Playwright cache browser (`~/Library/Caches/ms-playwright`,
`~/.cache/ms-playwright`) or system Chrome is used. Set `SMOKE_SHOTS=<dir>` to
keep desktop and narrow screenshots for the Soft Parchment visual comparison.

`make smoke` also runs `settings.mjs`, which opens the packaged page with
`?runtimes=<fixture>` (fixtures live in `cmd/lunar/web/fixtures.js`) to check
Settings > Runtimes: auto-open, banners, focus, login panel and model pills.
`make webtest` runs the node unit tests of the Settings view model.
