# Use Lunar in a browser on macOS or Linux

The `lunar` command serves one local board in your browser. Building it requires
Git and [Go](DEVELOPMENT.md#build-requirements). To start conversations, see the
[agent requirements](MAC_GUIDE.md#agents-and-the-tools-they-need) and
[first steps](MAC_GUIDE.md#start-your-first-conversation).
The browser UI also has **Settings > Runtimes** to check tools and sign in.

## Build and run

Clone the repository, then launch from a folder outside the checkout to keep the
board there:

```sh
git clone https://github.com/apogeedev/lunar.git ~/lunar
mkdir -p ~/my-board
cd ~/my-board
~/lunar/tools/build.sh --launch
```

Open the URL printed in the terminal (by default, `http://127.0.0.1:7420/`).
Press Ctrl-C in the terminal to stop Lunar. Running agents continue in tmux.

To build without launching, run `make build` or `tools/build.sh` from the
checkout. The resulting `bin/lunar` has the web page and Linux relays built in.
Run it with `-data` to point it at your existing board.

## Install the command

For local use, run this in the checkout:

```sh
go install ./cmd/lunar
```

Run `lunar` with the Go binary directory on your `PATH` (`$GOBIN` if set,
or `$(go env GOPATH)/bin` otherwise).

A plain `go install` build omits the Linux relays for SSH machines. Use the
script-built `bin/lunar` for SSH, or configure a matching relay bundle as the
[SSH guide](SSH_GUIDE.md#build-lunar-with-the-relay) describes.

## Flags and data

| Flag | Purpose |
| --- | --- |
| `-addr` | Loopback address and port. Defaults to `127.0.0.1:7420`. Port `0` picks a free port. |
| `-data` | Board directory. Use an absolute path without `?`. |
| `-check-relay` | Verify the Linux relay bundle and exit without opening a board. |

The command uses `-data` first, then `LUNAR_DATA`. If neither is set,
`tools/build.sh --launch` uses the current directory and `bin/lunar` or an
installed `lunar` uses `~/.lunar`.

Each board directory can be opened by one Lunar process at a time. The command
serves one board per process. Lunar.app manages its own
[profile directories](MAC_GUIDE.md#where-the-profiles-are) independently of
`-data` and `LUNAR_DATA`. To move a board between the app and the browser, see
[import](MAC_GUIDE.md#import-a-stopped-lunar-board) and
[export](MAC_GUIDE.md#export-a-profile-to-a-folder-for-the-lunar-command).

For development builds and contributor checks, see [Developing Lunar](DEVELOPMENT.md).
