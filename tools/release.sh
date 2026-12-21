#!/usr/bin/env bash
# Makes the downloadable ZIP of the Mac app: built by tools/app.sh, signed with a
# Developer ID, notarized and stapled. --dry-run does all that needs no Apple
# account. Publishes nothing. See docs/MACOS_RELEASE.md.
set -euo pipefail
export LC_ALL=C

usage() {
  cat >&2 <<'USAGE'
usage: tools/release.sh --dry-run
       tools/release.sh --identity <identity> --keychain-profile <profile>

  --dry-run           sign ad hoc, and make and check a ZIP for this Mac only, in
                      bin/release-check. Uses no credentials and no Apple service.
  --identity          the signing identity in your keychain: the full name,
                      "Developer ID Application: <name> (<team>)", or its SHA-1
  --keychain-profile  the name under which "notarytool store-credentials" keeps
                      your notarization credentials

A release goes to bin/release/Lunar-<version>-macos-arm64 once every step passed.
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

dry_run='' identity='' profile=''
while [ $# -gt 0 ]; do
  case $1 in
    --dry-run) dry_run=1 && shift && continue ;;
  esac
  [ $# -ge 2 ] && [ -n "$2" ] || usage
  case $1 in
    --identity) identity=$2 ;;
    --keychain-profile) profile=$2 ;;
    *) usage ;;
  esac
  shift 2
done
if [ -n "$dry_run" ]; then
  [ -z "$identity$profile" ] || fail "--dry-run takes no identity and no credentials"
else
  [ -n "$identity" ] || { echo "tools/release.sh: a release needs --identity" >&2; usage; }
  [ -n "$profile" ] || { echo "tools/release.sh: a release needs --keychain-profile" >&2; usage; }
fi

[ "$(uname -s)" = Darwin ] || fail "a release can only be made on macOS"
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
commit=$(git rev-parse --verify HEAD) || fail "not a Git checkout"
version=$(sed -n 's/^var Version = "\(.*\)"$/\1/p' cmd/lunar/version.go)
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "cmd/lunar/version.go states no version of the form 1.2.3: '$version'"
name=Lunar-$version-macos-$arch

# So that the commit alone decides what is built, not this user's Go settings.
export GOENV=off GOWORK=off GOFLAGS=
unset GOEXPERIMENT GODEBUG GOARM64 CGO_CPPFLAGS CGO_CXXFLAGS

if [ -n "$dry_run" ]; then
  name=$name-local-check
  mkdir -p bin/release-check
  # First, so that a run that fails leaves no archive of an earlier one.
  rm -f -- bin/release-check/Lunar-*-local-check.zip
else
  [ -z "$(git status --porcelain --untracked-files=all)" ] || fail "the checkout has changes that are not committed; a release is built from a commit"
  release=bin/release/$name
  [ ! -e "$release" ] && [ ! -L "$release" ] || fail "$release already exists; move it away, or raise the version"
  mkdir -p bin/release

  # codesign takes any part of a name, so the one certificate is settled here.
  found=$(security find-identity -v -p codesigning) || fail "cannot list the signing identities"
  found=$(printf '%s\n' "$found" | sed -n 's/^ *[0-9]*) \([0-9A-F]\{40\}\) "\(.*\)"$/\1 \2/p' |
    while read -r hash title; do
      if [ "$hash" = "$identity" ] || [ "$title" = "$identity" ]; then echo "$hash $title"; fi
    done | sort -u)
  [ -n "$found" ] || fail "no valid signing identity in the keychain is named exactly: $identity"
  [ "$(printf '%s\n' "$found" | wc -l)" -eq 1 ] || fail "several identities have this name; give the SHA-1 of one, from: security find-identity -v -p codesigning"
  hash=${found%% *} title=${found#* }
  [[ $title =~ ^Developer\ ID\ Application:\ .*\(([A-Z0-9]{10})\)$ ]] || fail "not a Developer ID Application identity: $title"
  team=${BASH_REMATCH[1]}
fi

staging=$(mktemp -d "$PWD/bin/.lunar-release.XXXXXX")
trap 'rm -rf -- "$staging"' EXIT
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
  [ -n "$dry_run" ] || expect "vcs.modified" "$(setting vcs.modified)" false

  # Nested code has to be signed on its own, from the inside out, before the app.
  # Lunar has none, so any that appears needs a decision and a change here.
  find "$app" -type f ! -path "$binary" -exec file -- {} + >"$staging/files"
  find "$app" -type l >>"$staging/links"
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
  [ -z "$dry_run" ] || return 0

  expect "the signing team" "$(printf '%s\n' "$shown" | sed -n 's/^TeamIdentifier=//p')" "$team"
  grep -q '^Timestamp=' <<<"$shown" || fail "the signature has no secure timestamp"
  # Apple's own definition of a Developer ID Application signature.
  codesign --verify -R="anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and certificate leaf[subject.OU] = \"$team\"" "$app" ||
    fail "the app is not signed with a Developer ID Application certificate of team $team"
}

check_notarized() {
  local verdict
  xcrun stapler validate "$1" >&2 || fail "the app has no valid notarization ticket"
  verdict=$(spctl --assess --type execute -vv "$1" 2>&1) || fail "Gatekeeper rejects the app: $verdict"
  grep -qx 'source=Notarized Developer ID' <<<"$verdict" || fail "Gatekeeper does not see a notarized app: $verdict"
}

# Without extended attributes, which ditto would store as ._ files. Those break
# the signature if the ZIP is unpacked by anything but Apple's own tools.
archive() { ditto -c -k --norsrc --noextattr --keepParent "$1" "$2" || fail "cannot make $(basename -- "$2")"; }

# The archive as a download: unpacked by unzip and by ditto, which is what
# Finder's result matches.
check_archive() {
  local zip=$1 tool unpacked
  for tool in unzip ditto; do
    unpacked=$staging/$tool
    mkdir "$unpacked"
    case $tool in
      unzip) unzip -q "$zip" -d "$unpacked" ;;
      ditto) ditto -x -k "$zip" "$unpacked" ;;
    esac || fail "$tool cannot unpack the archive"
    expect "what $tool unpacked" "$(ls -A "$unpacked")" Lunar.app
    diff -r "$app" "$unpacked/Lunar.app" >&2 || fail "the app that $tool unpacked differs"
    check_contents "$unpacked/Lunar.app"
    check_signature "$unpacked/Lunar.app"
    [ -n "$dry_run" ] || check_notarized "$unpacked/Lunar.app"
  done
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
  local zip=$staging/$name.zip result=$staging/submission.json log=$staging/notarization.json state
  archive "$app" "$zip"
  # Succeeds for a rejected app too, so only the status counts.
  if ! xcrun notarytool submit "$zip" --keychain-profile "$profile" --wait --timeout 2h --output-format json >"$result"; then
    cat "$result" >&2
    fail "notarization did not finish; see: xcrun notarytool history --keychain-profile <profile>"
  fi
  submission=$(plutil -extract id raw "$result" 2>/dev/null) && state=$(plutil -extract status raw "$result" 2>/dev/null) ||
    { cat "$result" >&2; fail "notarytool gave no result"; }
  if ! retry xcrun notarytool log "$submission" --keychain-profile "$profile" "$log" >&2; then
    fail "cannot get the log of submission $submission, whose status is '$state'"
  fi
  if [ "$state" != Accepted ]; then
    cat "$log" >&2
    fail "Apple did not notarize the app: submission $submission is '$state'"
  fi
  expect "the status in the notarization log" "$(plutil -extract status raw "$log")" Accepted
  expect "the submission in the notarization log" "$(plutil -extract jobId raw "$log")" "$submission"
  expect "the archive that Apple notarized" "$(plutil -extract sha256 raw "$log")" "$(sha256 "$zip")"
  if grep -q '"severity"' "$log"; then
    echo "Accepted, with remarks:" >&2
    cat "$log" >&2
  fi
  rm -- "$zip" # it holds the app without its ticket
}

step "Building $version from ${commit:0:7}"
# From the cache that app.sh uses too, whose key covers all that goes into them.
relay=$(tools/relay.sh) || fail "cannot build the Linux relays"
tools/app.sh -o "$app" >&2
check_contents "$app"

step "Signing"
if [ -n "$dry_run" ]; then
  codesign --force --sign - --timestamp=none --options runtime --identifier "$id" "$app" || fail "signing failed"
else
  codesign --force --sign "$hash" --timestamp --options runtime --identifier "$id" "$app" || fail "signing failed"
fi
check_signature "$app"

if [ -z "$dry_run" ]; then
  step "Notarizing; Apple usually takes a few minutes"
  notarize
  retry xcrun stapler staple "$app" >&2 || fail "cannot staple the ticket"
  check_signature "$app"
  check_notarized "$app"
fi

step "Archiving"
out=$staging/out
mkdir "$out"
archive "$app" "$out/$name.zip"
check_archive "$out/$name.zip"

# Assigned first, as a command that fails inside echo would go unnoticed.
checksum=$(sha256 "$out/$name.zip")
min_macos=$(plist "$app" LSMinimumSystemVersion)
go_version=$(go env GOVERSION)
sdk=$(vtool -show-build "$app/Contents/MacOS/Lunar" | awk '$1 == "sdk" { print $2 }')
code_hash=$(codesign --display --verbose=4 "$app" 2>&1 | sed -n 's/^CDHash=//p')
relays=$(for target in amd64 arm64; do
  printf '%s  linux/%s\n' "$(gzip -dc "$app/Contents/Resources/relay/lunar-relay-linux-$target.gz" | shasum -a 256 | cut -d' ' -f1)" "$target"
done)
summary="archive:    $name.zip
sha256:     $checksum
version:    $version
commit:     $commit
runs on:    $arch, macOS $min_macos or newer
built with: $go_version, macOS SDK $sdk
code hash:  $code_hash
relays:     ${relays/$'\n'/$'\n'            }"

if [ -n "$dry_run" ]; then
  mv -- "$out/$name.zip" bin/release-check/
  echo "$summary"
  [ -z "$(git status --porcelain)" ] || echo "note:       includes changes that are not committed"
  echo "bin/release-check/$name.zip passed the local checks."
  echo "It is NOT signed for other Macs or notarized. Do not distribute it."
  exit
fi

{
  echo "$summary"
  echo "team:       $team"
  echo "notarized:  submission $submission"
} >"$out/build.txt"
mv -- "$staging/notarization.json" "$out/"
(cd -- "$out" && shasum -a 256 "$name.zip" >"$name.zip.sha256")
[ ! -e "$release" ] && [ ! -L "$release" ] || fail "$release appeared meanwhile"
mv -- "$out" "$release"
cat "$release/build.txt"
echo "$release is ready for the checks on another Mac in docs/MACOS_RELEASE.md."
