# Lunar Homebrew tap

Lunar is a local board for managing work with coding agents. The app requires an
Apple silicon Mac and macOS 13 or later. Install [Homebrew](https://brew.sh/) and
Apple Command Line Tools (`xcode-select --install`). Homebrew installs Go for
the build.

If Homebrew requires explicit trust, review this tap and run
`brew trust --formula apogeedev/tap/lunar`.

```sh
brew install apogeedev/tap/lunar && lunar-install
```

Open Lunar from Applications in Finder or search for it in Spotlight.
Homebrew builds the app and its Linux relays locally from the public Lunar
source. The app is signed ad hoc and has no Apple notarization. macOS may ask
for permissions again after an update, and managed Macs may block the app.

Quit Lunar before upgrading.

```sh
brew upgrade apogeedev/tap/lunar && lunar-install
```

`lunar-install` copies the app to `/Applications/Lunar.app`. Pass
`--destination-dir DIR` to use an existing writable directory. The installer
validates and replaces only its own app identity (`io.github.apogeedev.lunar`).
It leaves your profiles in `~/Library/Application Support/Lunar`.

The unrelated Lunar display utility (`fyi.lunar.Lunar`) also uses the
`Lunar.app` name. Avoid its optional Homebrew zap, which deletes the shared
`~/Library/Application Support/Lunar` directory and your profiles.

To uninstall, quit Lunar and move the copied **Lunar.app** to the Trash in
Finder. `brew uninstall apogeedev/tap/lunar` removes the Homebrew installation
separately. Keep `~/Library/Application Support/Lunar` to preserve your data.

See the [Mac guide](https://github.com/apogeedev/lunar/blob/main/docs/MAC_GUIDE.md#agents-and-the-tools-they-need)
for agent setup.
