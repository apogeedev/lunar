# Lunar disk image layout

`template.dmg` is an empty HFS+ installer volume with an Applications symlink,
Finder icon positions and an arrow in the background image. The release script
expands a working copy and inserts Lunar.app at its preset icon position.
Keeping the filesystem intact preserves the file ID in Finder's background
alias. Building a release requires only macOS tools and the checked-in assets.

To update the template, edit `settings.py` or `background.png` and use
[dmgbuild](https://github.com/dmgbuild/dmgbuild) 2.0.0 on macOS. From the
repository root, with dmgbuild available, run the following commands.

```sh
mkdir -p bin
TMPDIR="$PWD/bin" dmgbuild -s tools/macos/dmg-layout/settings.py \
  -D "assets=$PWD/tools/macos/dmg-layout" Lunar bin/layout.dmg
cp -X bin/layout.dmg tools/macos/dmg-layout/template.dmg
make release-check
```
