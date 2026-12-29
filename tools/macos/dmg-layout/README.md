# Lunar disk image layout

`template.dmg` supplies the arrow-only layout for notarized releases and
`make release-check`. `unsigned-template.dmg` supplies the first-launch
instructions for `make release-unsigned` and `make release-check-unsigned`.
Both HFS+ templates contain an Applications symlink and preset Finder icon
positions. The release script expands a working copy and inserts Lunar.app.
Keeping the filesystem intact preserves the file ID in Finder's background
alias. The script checks the mounted background and the `.DS_Store` digest
against the references beside each template.

The clean background source is `background.png`. Edit that raster directly or
recover an exact copy from `.background.png` in the clean template mounted
read-only. For the unsigned background, edit `render-unsigned.swift`, which
draws the 1× and 2× PNGs with AppKit. When changing dimensions or the arrow
position, update the corresponding window size and icon positions in
`settings.py`. Finder draws the icons and their labels.

Regenerate either template on macOS with [dmgbuild](https://github.com/dmgbuild/dmgbuild)
2.0.0 in a disposable environment. Building a release uses macOS tools and the
checked-in assets. Run this from the repository root, setting `layout=clean`
to rebuild the arrow-only template.

```sh
(
  set -e
  set -o pipefail
  layout=unsigned
  assets="$PWD/tools/macos/dmg-layout"
  scratch=$(mktemp -d /tmp/lunar-dmg-layout.XXXXXX)
  trap 'rmdir "$scratch/mount" 2>/dev/null && rm -rf "$scratch"' EXIT
  mkdir "$scratch/mount"
  python3 -m venv "$scratch/venv"
  "$scratch/venv/bin/python" -m pip install --no-input dmgbuild==2.0.0

  prefix=
  if [ "$layout" = unsigned ]; then
    swift "$assets/render-unsigned.swift" "$assets"
    prefix=unsigned-
  fi
  TMPDIR="$scratch" "$scratch/venv/bin/dmgbuild" -s "$assets/settings.py" \
    -D "assets=$assets" -D "layout=$layout" Lunar "$scratch/layout.dmg"

  hdiutil attach -readonly -nobrowse -noautoopen -owners off \
    -mountpoint "$scratch/mount" "$scratch/layout.dmg" </dev/null
  # dmgbuild combines the unsigned PNG pair into a single HiDPI TIFF.
  if [ "$layout" = unsigned ]; then
    cp -X "$scratch/mount/.background.tiff" "$assets/unsigned-background.tiff"
  fi
  shasum -a 256 "$scratch/mount/.DS_Store" | cut -d ' ' -f 1 >"$assets/${prefix}finder.sha256"
  hdiutil detach "$scratch/mount"
  cp -X "$scratch/layout.dmg" "$assets/${prefix}template.dmg"
)
```

Run `make release-check` for the clean layout or `make release-check-unsigned`
for the instructions, followed by `make release-test`.
