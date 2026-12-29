#!/usr/bin/env bash
# Builds the Mac app disk image with Developer ID signing and notarization by
# default. --unsigned stages a release with an ad hoc signed app. --dry-run
# makes a local check image, with first-launch instructions if --unsigned is
# also given. Publishes nothing. See docs/MACOS_RELEASE.md.
set -euo pipefail
export LC_ALL=C

usage() {
  cat >&2 <<'USAGE'
usage: make release (with RELEASE_IDENTITY and RELEASE_NOTARY_PROFILE set)
       make release-unsigned (tools/release.sh --unsigned)
       make release-check (tools/release.sh --dry-run)
       make release-check-unsigned (tools/release.sh --dry-run --unsigned)
       tools/release.sh --identity <identity> --keychain-profile <profile>

  --dry-run           sign ad hoc, and make and check a DMG for this Mac only, in
                      bin/release-check. Uses no credentials and no Apple service.
  --unsigned          stage a release with an ad hoc signed app and no
                      notarization. With --dry-run, preview the layout with
                      first-launch instructions. Takes no identity or keychain profile.
  --identity          the signing identity in your keychain: the full name,
                      "Developer ID Application: <name> (<team>)", or its SHA-1
  --keychain-profile  the name under which "notarytool store-credentials" keeps
                      your notarization credentials

A release goes to bin/release/Lunar-<version>-macos-arm64 once every step passed.
An unsigned release has an -unsigned suffix on its directory and DMG basename.
See docs/MACOS_RELEASE.md for Developer ID and notary keychain setup.
USAGE
  exit 2
}

fail() {
  echo "tools/release.sh: $*" >&2
  exit 1
}

step() { echo "== $*" >&2; }

readonly id=io.github.apogeedev.lunar
readonly arch=arm64

dry_run=false unsigned=false identity='' profile=''
while [ $# -gt 0 ]; do
  case $1 in
    --dry-run)
      dry_run=true
      shift
      continue
      ;;
    --unsigned)
      unsigned=true
      shift
      continue
      ;;
  esac
  [ $# -ge 2 ] && [ -n "$2" ] || usage
  case $1 in
    --identity) identity=$2 ;;
    --keychain-profile) profile=$2 ;;
    *) usage ;;
  esac
  shift 2
done
if $dry_run; then
  mode=local-check
elif $unsigned; then
  mode=unsigned
else
  mode=signed
fi
if $unsigned; then
  [ -z "$identity" ] || fail "--unsigned cannot be combined with --identity"
  [ -z "$profile" ] || fail "--unsigned cannot be combined with --keychain-profile"
fi
case $mode in
  local-check)
    [ -z "$identity$profile" ] || fail "--dry-run takes no identity and no credentials"
    ;;
  signed)
    identity=${identity:-${RELEASE_IDENTITY:-}}
    profile=${profile:-${RELEASE_NOTARY_PROFILE:-}}
    [ -n "$identity" ] || { echo "tools/release.sh: set RELEASE_IDENTITY or pass --identity" >&2; usage; }
    [ -n "$profile" ] || { echo "tools/release.sh: set RELEASE_NOTARY_PROFILE or pass --keychain-profile" >&2; usage; }
    ;;
esac

[ "$(uname -s)" = Darwin ] || fail "a release can only be made on macOS"
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
commit=$(git rev-parse --verify HEAD) || fail "not a Git checkout"
version=$(sed -n 's/^var Version = "\(.*\)"$/\1/p' cmd/lunar/version.go)
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "cmd/lunar/version.go states no version of the form 1.2.3: '$version'"
name=Lunar-$version-macos-$arch
if $unsigned; then
  name=$name-unsigned
fi

# So that the commit alone decides what is built, not this user's Go settings.
export GOENV=off GOWORK=off GOFLAGS=
unset GOEXPERIMENT GODEBUG GOARM64 CGO_CPPFLAGS CGO_CXXFLAGS

if [ "$mode" = local-check ]; then
  name=$name-local-check
  mkdir -p bin/release-check
  # Clear this version’s stale local check before starting the build.
  rm -f -- bin/release-check/"$name.dmg"
else
  changes=$(git status --porcelain --untracked-files=all) || fail "cannot check for uncommitted changes"
  [ -z "$changes" ] || fail "the checkout has changes that are not committed; a release is built from a commit"
  release=bin/release/$name
  [ ! -e "$release" ] && [ ! -L "$release" ] || fail "$release already exists; move it away, or raise the version"
  mkdir -p bin/release
fi

if [ "$mode" = signed ]; then
  # codesign takes any part of a name, so the one certificate is settled here.
  found=$(security find-identity -v -p codesigning) || fail "cannot list the signing identities; see docs/MACOS_RELEASE.md"
  found=$(printf '%s\n' "$found" | sed -n 's/^ *[0-9]*) \([0-9A-F]\{40\}\) "\(.*\)"$/\1 \2/p' |
    while read -r hash title; do
      if [ "$hash" = "$identity" ] || [ "$title" = "$identity" ]; then echo "$hash $title"; fi
    done | sort -u)
  [ -n "$found" ] || fail "no valid signing identity matches RELEASE_IDENTITY; see docs/MACOS_RELEASE.md"
  [ "$(printf '%s\n' "$found" | wc -l)" -eq 1 ] || fail "several identities have this name; give the SHA-1 of one, from: security find-identity -v -p codesigning"
  hash=${found%% *} title=${found#* }
  [[ $title =~ ^Developer\ ID\ Application:\ .*\(([A-Z0-9]{10})\)$ ]] || fail "not a Developer ID Application identity; see docs/MACOS_RELEASE.md"
  team=${BASH_REMATCH[1]}
fi

staging=$(mktemp -d "$PWD/bin/.lunar-release.XXXXXX")
mountpoint=$staging/mount
mount_device=$(stat -f %d "$staging")

is_mounted() {
  [ -d "$mountpoint" ] && [ "$(stat -f %d "$mountpoint")" != "$mount_device" ]
}

cleanup() {
  if is_mounted && ! hdiutil detach "$mountpoint" >&2 && ! hdiutil detach -force "$mountpoint" >&2; then
    fail "cannot detach $mountpoint; staging was kept for manual cleanup"
  fi
  rm -rf -- "$staging"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir "$mountpoint"

app=$staging/Lunar.app

plist() { plutil -extract "$2" raw "$1/Contents/Info.plist"; }

expect() { # what, actual, wanted
  # Empty is what a command that failed leaves.
  [ -n "$2" ] && [ "$2" = "$3" ] || fail "$1 is '$2', not '$3'"
}

# Everything in the bundle but its signature.
check_contents() {
  local app=$1 binary=$1/Contents/MacOS/Lunar info file
  plutil -lint -s "$app/Contents/Info.plist" || fail "invalid Info.plist"
  expect "the bundle identifier" "$(plist "$app" CFBundleIdentifier)" "$id"
  expect "the bundle's executable" "$(plist "$app" CFBundleExecutable)" Lunar
  expect "CFBundleShortVersionString" "$(plist "$app" CFBundleShortVersionString)" "$version"
  expect "CFBundleVersion" "$(plist "$app" CFBundleVersion)" "$version"
  for file in "$binary" "$app"/Contents/Resources/{Lunar.icns,LICENSE,ThirdPartyNotices.txt}; do
    [ -f "$file" ] && [ -s "$file" ] || fail "missing from the app: ${file#"$app/"}"
  done
  # Against the relays of this source, whatever app.sh put into the app.
  tools/relay.sh --verify "$app/Contents/Resources/relay" || fail "the Linux relays in the app are not valid"
  diff -r "$relay" "$app/Contents/Resources/relay" >&2 || fail "the Linux relays in the app are not those of this commit"
  expect "the architecture" "$(lipo -archs "$binary")" $arch
  expect "the deployment target" "$(vtool -show-build "$binary" | awk '$1 == "minos" { print $2 }')" \
    "$(plist "$app" LSMinimumSystemVersion)"

  info=$(go version -m "$binary") || fail "the executable has no build information"
  setting() { printf '%s\n' "$info" | sed -n "s/^.*build[[:space:]]$1=//p"; }
  # Other tags are for the app's development and test variants.
  expect "the list of build tags" "$(setting -tags)" desktop,production
  expect "the commit of the executable" "$(setting vcs.revision)" "$commit"
  [ "$mode" = local-check ] || expect "vcs.modified" "$(setting vcs.modified)" false

  # Nested code has to be signed on its own, from the inside out, before the app.
  # Lunar has none, so any that appears needs a decision and a change here.
  find "$app" -type f ! -path "$binary" -exec file -- {} + >"$staging/files"
  find "$app" -type l >"$staging/links"
  if grep 'Mach-O' "$staging/files" >&2 || [ -s "$staging/links" ]; then
    fail "the app has nested code or links, which tools/release.sh does not sign"
  fi
}

check_signature() {
  local app=$1 shown entitlements
  codesign --verify --strict --deep "$app" || fail "the signature is not valid"
  shown=$(codesign --display --verbose=4 "$app" 2>&1) || fail "cannot read the signature"
  expect "the signed identifier" "$(printf '%s\n' "$shown" | sed -n 's/^Identifier=//p')" "$id"
  grep -qE '^CodeDirectory .*flags=0x[0-9a-f]+\(([a-z,-]+,)?runtime(,[a-z,-]+)?\)' <<<"$shown" || fail "the app is signed without the hardened runtime"
  # Lunar needs none; get-task-allow would fail notarization.
  entitlements=$(codesign --display --entitlements - --xml "$app" 2>/dev/null) || fail "cannot read the entitlements"
  [ -z "$entitlements" ] || fail "the app is signed with entitlements, and should have none"
  case $mode in
    unsigned) grep -qx 'Signature=adhoc' <<<"$shown" || fail "the app is not signed ad hoc" ;;
    signed) check_developer_signature "$app" "$shown" ;;
  esac
}

check_developer_signature() {
  local artifact=$1 shown=$2
  expect "the signing team" "$(printf '%s\n' "$shown" | sed -n 's/^TeamIdentifier=//p')" "$team"
  grep -q '^Timestamp=' <<<"$shown" || fail "the signature has no secure timestamp"
  codesign --verify -R="anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and certificate leaf[subject.OU] = \"$team\"" "$artifact" ||
    fail "the artifact is not signed with a Developer ID Application certificate of team $team"
}

check_image_signature() {
  local shown
  codesign --verify --strict "$image" || fail "the disk image signature is not valid"
  shown=$(codesign --display --verbose=4 "$image" 2>&1) || fail "cannot read the disk image signature"
  expect "the signed disk image identifier" "$(printf '%s\n' "$shown" | sed -n 's/^Identifier=//p')" "$id.installer"
  check_developer_signature "$image" "$shown"
}

check_notarized() {
  local verdict
  xcrun stapler validate "$image" >&2 || fail "the disk image has no valid notarization ticket"
  verdict=$(spctl --assess --type open --context context:primary-signature -vv "$image" 2>&1) ||
    fail "Gatekeeper rejects the disk image: $verdict"
  grep -qx 'source=Notarized Developer ID' <<<"$verdict" || fail "Gatekeeper does not see a notarized disk image: $verdict"
}

# Preserve the HFS+ catalog IDs used by the Finder background alias.
layout=tools/macos/dmg-layout/
background=background.png
if $unsigned; then
  layout=${layout}unsigned-
  background=background.tiff
fi
build_image() {
  local writable=$staging/writable.dmg size_kib
  size_kib=$(du -sk "$app" | awk '{print $1}')
  hdiutil convert "${layout}template.dmg" -format UDRW -o "$writable" -quiet ||
    fail "cannot prepare the Finder layout image"
  hdiutil resize -size "$((size_kib + 32768))k" "$writable" ||
    fail "cannot resize the Finder layout image"
  hdiutil attach -nobrowse -noautoopen -owners off -mountpoint "$mountpoint" "$writable" </dev/null >&2 ||
    fail "cannot mount the Finder layout image"
  ditto "$app" "$mountpoint/Lunar.app" || fail "cannot copy the app into the disk image"
  hdiutil detach "$mountpoint" >&2 || fail "cannot detach the writable image"
  hdiutil convert "$writable" -format UDZO -o "$image" -quiet || fail "cannot create the read-only disk image"
}

check_image() {
  local installed=$staging/installed/Lunar.app
  expect "the disk image format" "$(hdiutil imageinfo -plist "$image" | plutil -extract Format raw -)" UDZO
  hdiutil attach -readonly -nobrowse -noautoopen -owners off -mountpoint "$mountpoint" "$image" </dev/null >&2 ||
    fail "cannot mount the finished disk image"
  expect "visible disk image contents" "$(ls "$mountpoint")" $'Applications\nLunar.app'
  [ -L "$mountpoint/Applications" ] || fail "Applications is not a shortcut"
  expect "Applications shortcut target" "$(readlink "$mountpoint/Applications")" /Applications
  cmp -s "$layout$background" "$mountpoint/.$background" ||
    fail "the Finder background is missing or does not match the selected layout"
  expect "the Finder layout (.DS_Store digest)" "$(sha256 "$mountpoint/.DS_Store")" \
    "$(cat "${layout}finder.sha256")"
  mkdir "$staging/installed"
  ditto "$mountpoint/Lunar.app" "$installed" || fail "cannot copy the app out of the disk image"
  hdiutil detach "$mountpoint" >&2 || fail "cannot detach the finished image"
  diff -r "$app" "$installed" >&2 || fail "the app copied from the disk image differs"
  check_contents "$installed"
  check_signature "$installed"
}

sha256() { shasum -a 256 "$1" | awk '{ print $1 }'; }

# Apple's services may not know of a result at once.
retry() {
  local attempt
  for attempt in 1 2 3; do
    "$@" && return
    [ "$attempt" = 3 ] || sleep 15
  done
  return 1
}

notarize() {
  local result=$staging/submission.json log=$staging/notarization.json state submitted_digest
  submitted_digest=$(sha256 "$image")
  # Succeeds for a rejected submission too, so only the status counts.
  if ! xcrun notarytool submit "$image" --keychain-profile "$profile" --wait --timeout 2h --output-format json >"$result"; then
    cat "$result" >&2
    fail "notarization did not finish; check the keychain profile setup in docs/MACOS_RELEASE.md and use xcrun notarytool history --keychain-profile <profile>"
  fi
  submission=$(plutil -extract id raw "$result" 2>/dev/null) && state=$(plutil -extract status raw "$result" 2>/dev/null) ||
    { cat "$result" >&2; fail "notarytool gave no result"; }
  if ! retry xcrun notarytool log "$submission" --keychain-profile "$profile" "$log" >&2; then
    fail "cannot get the log of submission $submission, whose status is '$state'"
  fi
  if [ "$state" != Accepted ]; then
    cat "$log" >&2
    fail "Apple did not notarize the disk image: submission $submission is '$state'"
  fi
  expect "the status in the notarization log" "$(plutil -extract status raw "$log")" Accepted
  expect "the submission in the notarization log" "$(plutil -extract jobId raw "$log")" "$submission"
  expect "the disk image digest that Apple notarized" "$(plutil -extract sha256 raw "$log")" "$submitted_digest"
  expect "the current disk image digest" "$(sha256 "$image")" "$submitted_digest"
  if grep -q '"severity"' "$log"; then
    echo "Accepted, with remarks:" >&2
    cat "$log" >&2
  fi
}

step "Building $version from ${commit:0:7}"
# From the cache that app.sh uses too, whose key covers all that goes into them.
relay=$(tools/relay.sh) || fail "cannot build the Linux relays"
tools/app.sh -o "$app" >&2
check_contents "$app"

step "Signing"
if [ "$mode" != signed ]; then
  codesign --force --sign - --timestamp=none --options runtime --identifier "$id" "$app" || fail "signing failed"
else
  codesign --force --sign "$hash" --timestamp --options runtime --identifier "$id" "$app" || fail "app signing failed; see Developer ID setup in docs/MACOS_RELEASE.md"
fi
check_signature "$app"

step "Building the disk image"
out=$staging/$name
mkdir "$out"
image=$out/$name.dmg
build_image

if [ "$mode" = signed ]; then
  codesign --sign "$hash" --timestamp --identifier "$id.installer" "$image" ||
    fail "disk image signing failed; see Developer ID setup in docs/MACOS_RELEASE.md"
  check_image_signature
  step "Notarizing the disk image"
  notarize
  retry xcrun stapler staple "$image" >&2 || fail "cannot staple the ticket"
  check_image_signature
  check_notarized
fi
check_image

(cd -- "$out" && shasum -a 256 "$name.dmg" >"$name.dmg.sha256")
checksum=$(awk '{print $1}' "$image.sha256")
min_macos=$(plist "$app" LSMinimumSystemVersion)
go_version=$(go env GOVERSION)
sdk=$(vtool -show-build "$app/Contents/MacOS/Lunar" | awk '$1 == "sdk" { print $2 }')
code_hash=$(codesign --display --verbose=4 "$app" 2>&1 | sed -n 's/^CDHash=//p')
relays=$(for target in amd64 arm64; do
  printf '%s  linux/%s\n' "$(gzip -dc "$app/Contents/Resources/relay/lunar-relay-linux-$target.gz" | shasum -a 256 | cut -d' ' -f1)" "$target"
done)
summary="disk image: $name.dmg
sha256:     $checksum
version:    $version
commit:     $commit
runs on:    $arch, macOS $min_macos or newer
built with: $go_version, macOS SDK $sdk
code hash:  $code_hash
relays:     ${relays/$'\n'/$'\n'            }"

if [ "$mode" = local-check ]; then
  mv -f -- "$image" bin/release-check/
  echo "$summary"
  [ -z "$(git status --porcelain)" ] || echo "note:       includes changes that are not committed"
  echo "bin/release-check/$name.dmg passed the local checks."
  echo "It is NOT signed for other Macs or notarized. Do not distribute it."
  exit
fi

{
  echo "$summary"
  if [ "$mode" = signed ]; then
    echo "team:       $team"
    echo "notarized:  submission $submission"
  else
    echo "signing:    app signed ad hoc and not notarized"
  fi
} >"$out/build.txt"
if [ "$mode" = signed ]; then
  mv -- "$staging/notarization.json" "$out/"
fi
[ ! -e "$release" ] && [ ! -L "$release" ] || fail "$release appeared meanwhile"
# Give mv the parent and the final basename so a competing release cannot
# move this directory inside one that was already published.
mv -n -- "$out" bin/release/
[ ! -e "$out" ] || fail "$release appeared meanwhile"
cat "$release/build.txt"
echo "$release is ready for the checks on another Mac in docs/MACOS_RELEASE.md."
