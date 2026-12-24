#!/usr/bin/env bash
# Builds Lunar as a macOS app that needs nothing next to it, signed ad hoc.
# Needs Go and the Xcode command line tools, not Xcode, the Wails CLI or an Apple
# account. Works from any directory. See docs/MACOS_APP.md.
set -euo pipefail
export LC_ALL=C

usage() {
  cat >&2 <<'USAGE'
usage: tools/app.sh [--variant app|dev|fixture|fixture-hidden] [--id-suffix <suffix>] [-o <path>.app]

  --variant    app      the user's board (default)         bin/Lunar.app
               dev      a board of its own, web inspector, bin/Lunar Dev.app
                        and the page read from this checkout
               fixture  scripted agents, for checks        bin/Lunar Fixture.app
               fixture-hidden  guarded WKWebView probe
  --id-suffix  added to the bundle identifier of a dev or fixture app, to tell
               copies apart: lowercase letters, digits and hyphens
               fixture-hidden requires a unique suffix starting with qa-
  -o           where to put the app instead, in an existing directory
USAGE
  exit 2
}

fail() {
  echo "tools/app.sh: $*" >&2
  exit 1
}

# The oldest macOS that the app starts on. Go 1.27 itself supports no older one.
readonly min_macos=13.0
readonly arch=arm64
# Permanent: macOS files permissions and WebKit's storage under this name.
readonly base_id=io.github.apogeedev.lunar

variant=app suffix='' output=''
while [ $# -gt 0 ]; do
  [ $# -ge 2 ] && [ -n "$2" ] || usage
  case $1 in
    --variant) variant=$2 ;;
    --id-suffix) suffix=$2 ;;
    -o) output=$2 ;;
    *) usage ;;
  esac
  shift 2
done

# The names are those that cmd/lunar/profile_*.go gives the running app.
case $variant in
  app) name='Lunar' id=$base_id tags=desktop,production ;;
  dev) name='Lunar Dev' id=$base_id.dev tags=desktop,liveweb ;;
  fixture) name='Lunar Fixture' id=$base_id.fixture tags=desktop,production,fixture ;;
  fixture-hidden) name='Lunar Fixture' id=$base_id.fixture tags=desktop,production,fixture,fixturehidden ;;
  *) usage ;;
esac
if [ -n "$suffix" ]; then
  [ "$variant" != app ] || fail "the app has one fixed identifier; --id-suffix is for dev and fixture"
  case $suffix in *[!a-z0-9-]*) usage ;; esac
  id=$id.$suffix
fi

if [ "$variant" = fixture-hidden ]; then
  case $suffix in
    qa-?*) ;;
    *) fail "fixture-hidden needs a unique --id-suffix starting with qa- and a nonempty identifier after it" ;;
  esac
fi

[ "$(uname -s)" = Darwin ] || fail "the app can only be built on macOS; tools/build.sh builds the command"
[ "$(/usr/sbin/sysctl -n hw.optional.arm64 2>/dev/null)" = 1 ] || fail "only Macs with Apple silicon are supported so far"
command -v go >/dev/null || fail "go is not on PATH"
xcrun --find clang >/dev/null 2>&1 || fail "the Xcode command line tools are missing; run: xcode-select --install"

checkout=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && /bin/pwd -P)
if [ -z "$output" ]; then
  mkdir -p "$checkout/bin"
  output=$checkout/bin/$name.app
fi
output=${output%/}
case $output in
  *.app) ;;
  *) fail "the output must end in .app: $output" ;;
esac
parent=$(CDPATH='' cd -- "$(dirname -- "$output")" 2>/dev/null && /bin/pwd -P) || fail "no such directory: $(dirname -- "$output")"
output=$parent/$(basename -- "$output")

# Only an app this script made is replaced.
if [ -e "$output" ] || [ -L "$output" ]; then
  old=
  [ -L "$output" ] || old=$(plutil -extract CFBundleIdentifier raw "$output/Contents/Info.plist" 2>/dev/null) || old=
  case $old in
    "$base_id" | "$base_id".*) ;;
    *) fail "not replacing $output, which is not a Lunar app" ;;
  esac
fi

ldflags=
if [ "$variant" = dev ]; then # see cmd/lunar/web_live.go
  web=$checkout/cmd/lunar/web
  case $web in *\'*) fail "the checkout's path must not contain a single quote" ;; esac
  ldflags="-X 'main.liveWebDir=$web' "
fi

cd -- "$checkout"
version=$(sed -n 's/^var Version = "\(.*\)"$/\1/p' cmd/lunar/version.go)
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "cmd/lunar/version.go states no version of the form 1.2.3: '$version'"

# Next to the output, so that the finished app only has to be renamed.
staging=$(mktemp -d "$parent/.lunar-app.XXXXXX")
trap 'rm -rf -- "$staging"' EXIT
app=$staging/new.app
binary=$app/Contents/MacOS/Lunar
resources=$app/Contents/Resources
mkdir -p "$app/Contents/MacOS" "$resources"

# Flags, as Go's build cache ignores MACOSX_DEPLOYMENT_TARGET. Wails asks for
# macOS 10.13 in flags of its own, so the linker gets ours after those.
target=-mmacosx-version-min=$min_macos
env GOOS=darwin GOARCH=$arch CGO_ENABLED=1 MACOSX_DEPLOYMENT_TARGET=$min_macos \
  CGO_CFLAGS="-O2 -g $target" CGO_LDFLAGS="-O2 -g $target" \
  go build -buildvcs=true -trimpath -tags "$tags" -ldflags "$ldflags-extldflags=$target" -o "$binary" ./cmd/lunar

cp tools/macos/Lunar.icns "$resources/Lunar.icns"
cp LICENSE "$resources/LICENSE"

# The Linux relays, where internal/relayassets looks for them. With licenses of
# their own, as they are other programs.
relay=$(tools/relay.sh)
cp -R "$relay" "$resources/relay"
tools/relay.sh --verify "$resources/relay"

cat >"$app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleDevelopmentRegion</key>
	<string>en</string>
	<key>CFBundleDisplayName</key>
	<string>$name</string>
	<key>CFBundleExecutable</key>
	<string>Lunar</string>
	<key>CFBundleIconFile</key>
	<string>Lunar</string>
	<key>CFBundleIdentifier</key>
	<string>$id</string>
	<key>CFBundleInfoDictionaryVersion</key>
	<string>6.0</string>
	<key>CFBundleName</key>
	<string>$name</string>
	<key>CFBundlePackageType</key>
	<string>APPL</string>
	<key>CFBundleShortVersionString</key>
	<string>$version</string>
	<key>CFBundleSupportedPlatforms</key>
	<array>
		<string>MacOSX</string>
	</array>
	<key>CFBundleVersion</key>
	<string>$version</string>
	<key>LSApplicationCategoryType</key>
	<string>public.app-category.developer-tools</string>
	<key>LSMinimumSystemVersion</key>
	<string>$min_macos</string>
	<key>NSHighResolutionCapable</key>
	<true/>
	<key>NSPrincipalClass</key>
	<string>NSApplication</string>
</dict>
</plist>
PLIST

if [ "$variant" = fixture-hidden ]; then
  plutil -insert LSUIElement -bool YES "$app/Contents/Info.plist"
fi

# The license files of Go and of every module that the executable was built from.
print_license() { # title, file
  printf '\n%s\n%s: %s\n\n' "$(printf '=%.0s' {1..80})" "$1" "$(basename -- "$2")"
  cat -- "$2"
}
print_licenses() { # title, directory
  local file found=
  for file in "$2"/*; do
    [ -f "$file" ] || continue
    case $(basename -- "$file" | tr '[:upper:]' '[:lower:]') in
      *license* | *licence* | *copying* | *notice* | patents* | authors*)
        print_license "$1" "$file"
        found=1
        ;;
    esac
  done
  [ -n "$found" ] || fail "no license found for $1"
}
{
  echo "Lunar includes the following software, under the licenses shown. Those of its"
  echo "Linux relay are in relay/ThirdPartyNotices.txt."
  go_version=$(go env GOVERSION)
  goroot=$(go env GOROOT)
  print_licenses "$go_version" "$goroot"
  if [ ! -f "$goroot/LICENSE" ]; then # Homebrew keeps it one level up
    print_license "$go_version" "$goroot/../LICENSE"
  fi
  go version -m "$binary" | awk '$1 == "dep" { print $2 }' | while read -r module; do
    dir=$(go list -m -f '{{.Dir}}' "$module")
    print_licenses "$(go list -m "$module")" "${dir:-/nonexistent}"
  done
} >"$resources/ThirdPartyNotices.txt"

plutil -lint -s "$app/Contents/Info.plist"
[ "$(lipo -archs "$binary")" = $arch ] || fail "the executable is not for $arch alone"
built_for=$(vtool -show-build "$binary" | awk '$1 == "minos" { print $2 }')
[ "$built_for" = $min_macos ] || fail "the executable is for macOS '$built_for', not $min_macos"
if otool -L "$binary" | sed 1d | grep -vE '^[[:space:]]+(/usr/lib|/System/Library)/'; then
  fail "the executable needs the libraries above, which macOS does not include"
fi

# Ad hoc: valid on this Mac, and no identity that another Mac would trust.
xattr -cr "$app"
codesign --force --sign - --timestamp=none --identifier "$id" "$app"
codesign --verify --strict --deep "$app"

[ ! -e "$output" ] || mv -- "$output" "$staging/old.app"
mv -- "$app" "$output"

commit=$(go version -m "$output/Contents/MacOS/Lunar" | sed -n 's/^.*vcs\.revision=\(.......\).*$/\1/p')
echo "$output"
echo "$name $version ($commit), $id, $arch, macOS $min_macos or newer"
