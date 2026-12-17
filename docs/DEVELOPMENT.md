# Developing Lunar

```sh
make dev-web      # http://127.0.0.1:7430/ in your browser
make dev-mac      # the Lunar Dev app; needs what docs/MACOS_APP.md lists
```

Each builds Lunar and runs it in the terminal until Ctrl-C, reading the page from
`cmd/lunar/web` in the same checkout. Both can run at once, and next to the Lunar
you use, as each has an origin and a board of its own:

| | Page at | Data root | Executable |
| --- | --- | --- | --- |
| `make dev-web` | `http://127.0.0.1:7430/` | `~/.lunar-dev` | `bin/lunar-dev` |
| `make dev-mac` | `wails://localhost/`, stored under the identifier `io.github.apogeedev.lunar.dev` | `~/Library/Application Support/Lunar Dev/profiles/default` | `bin/Lunar Dev.app` |

Neither reads `LUNAR_DATA`. The boards start empty and stay until you delete their
data roots. All checkouts share them. Agents started on them are real ones.

`tools/dev.sh web` takes Lunar's flags, for example for a second checkout or a
disposable board:

```sh
tools/dev.sh web -addr 127.0.0.1:0 -data "$(mktemp -d)"
```

## After an edit

| Changed | Do this |
| --- | --- |
| HTML, CSS or JavaScript in `cmd/lunar/web` | Reload: the browser's reload, or Develop > Reload (Command-R) in the app |
| Go, or `cmd/lunar/desktop/platform.js` | Press Ctrl-C in the terminal, wait for the prompt, run the same `make` command again |

Agents go on in tmux while Lunar restarts, and the board is kept. Only one Lunar
Dev app can run at a time: `make dev-mac` does not build while there is another,
and names its process. It never ends one itself.

A missing page file is answered with a 404 that names the file, and is reported in
the terminal. Files whose name starts with `.` or `_` count as missing, because
`go:embed` leaves them out of the other builds. Nothing outside `cmd/lunar/web`
is served, through a symbolic link either. If the checkout moves, build again.

## Inspecting the app

Develop > Show Web Inspector (Option-Command-I), or Inspect Element in the page's
context menu. The terminal shows what the app logs.

## Other builds

The Go build tag `liveweb` selects the page in the checkout, and only these two
commands set it. Every other build has the page inside the executable and needs no
checkout, and `production` wins over `liveweb`. The Develop menu and the inspector
are missing from `production` builds, which are the app and the fixture app that
`tools/app.sh` makes. So test what you ship with `make build` or `make app`.

`make test` covers the embedded page and the directory handler. After changing the
development builds, also run:

```sh
go test -tags liveweb ./cmd/lunar
go test -tags desktop,liveweb ./cmd/lunar ./internal/desktop     # on a Mac
```
