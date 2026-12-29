#!/usr/bin/env bash
# Tests tools/release.sh on a temporary copy of this checkout, with stand-ins for
# what needs a certificate or Apple: the identity list, Developer ID signing, the
# notary service, stapling and Gatekeeper. Building, ad hoc signing, checking the
# signature's integrity and creating and mounting the image are real. Opens no app and no keychain.
set -euo pipefail
export LC_ALL=C

[ "$(uname -s)" = Darwin ] || { echo "tools/release_test.sh: needs macOS" >&2; exit 1; }
checkout=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && /bin/pwd -P)
mkdir -p "$checkout/bin"
work=$(mktemp -d "$checkout/bin/.lunar-release-test.XXXXXX")
work=$(CDPATH='' cd -- "$work" && /bin/pwd -P)
trap 'rm -rf -- "$work"' EXIT
src=$work/src doubles=$work/doubles
mkdir "$src" "$doubles"

# With what is not committed here, as a commit there: a release needs one.
(cd -- "$checkout" && git ls-files -z --cached --others --exclude-standard | tar --null -T - -cf -) | tar -xf - -C "$src"
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
git_src() { git -C "$src" -c user.name=test -c user.email=test@example.invalid "$@"; }
git_src init -q
git_src add -A
git_src commit -qm test

readonly hash=0123456789ABCDEF0123456789ABCDEF01234567
readonly other=89ABCDEF0123456789ABCDEF0123456789ABCDEF
readonly title='Developer ID Application: Example (TEAM123456)'
readonly uuid=11111111-2222-3333-4444-555555555555
export HASH=$hash OTHER=$other TITLE=$title UUID=$uuid STATE=$work/state LOG=$work/calls
export CLEAN_STORE=$work/clean/.DS_Store UNSIGNED_STORE=$work/unsigned/.DS_Store

cat >"$doubles/security" <<'DOUBLE'
#!/bin/bash
echo "security $*" >>"$LOG"
[ "$*" = "find-identity -v -p codesigning" ] || exit 99
case $CASE in
  no-identity) ;;
  ambiguous) printf '  1) %s "%s"\n  2) %s "%s"\n' "$HASH" "$TITLE" "$OTHER" "$TITLE" ;;
  *) printf '  1) %s "%s"\n  2) %s "Apple Development: Example (TEAM123456)"\n' "$HASH" "$TITLE" "$OTHER" ;;
esac
echo "     n valid identities found"
DOUBLE

# Signs ad hoc in place of the certificate, and then shows what that would show.
cat >"$doubles/codesign" <<'DOUBLE'
#!/bin/bash
echo "codesign $*" >>"$LOG"
case " $* " in
  *" --sign $HASH "*)
    [[ " $* " == *" --timestamp "* ]] || exit 99
    case ${!#} in
      *.app) [[ " $* " == *" --options runtime "* ]] || exit 99 ;;
      *.dmg) [ "$CASE" != image-sign-fails ] || exit 1 ;;
      *) exit 99 ;;
    esac
    case $CASE in
      sign-fails) echo "errSecInternalComponent" >&2; exit 1 ;;
      sign-does-nothing) exit 0 ;;
    esac
    args=()
    for arg in "$@"; do
      case $arg in
        "$HASH") arg=- ;;
        --timestamp) arg=--timestamp=none ;;
        runtime) [ "$CASE" != no-runtime ] || arg=library ;;
      esac
      args+=("$arg")
    done
    if [ "$CASE" = debuggable ]; then
      plutil -create xml1 "$STATE/entitlements"
      plutil -insert 'com\.apple\.security\.get-task-allow' -bool true "$STATE/entitlements"
      args=(--entitlements "$STATE/entitlements" "${args[@]}")
    fi
    touch "$STATE/signed"
    exec /usr/bin/codesign "${args[@]}"
    ;;
  *" --verify -R="*)
    [ -e "$STATE/signed" ] && [ "$CASE" != wrong-certificate ]
    exit
    ;;
  *" --display --verbose=4 "*)
    [ -e "$STATE/signed" ] || exec /usr/bin/codesign "$@"
    team=TEAM123456 stamp='Timestamp=1 Jan 2026 at 00:00:00'
    [ "$CASE" != wrong-team ] || team=OTHER12345
    [ "$CASE" != no-timestamp ] || stamp='Signed Time=1 Jan 2026 at 00:00:00'
    /usr/bin/codesign "$@" 2>&1 | sed -e "s/^Signature=adhoc$/$stamp/" -e "s/^TeamIdentifier=.*/TeamIdentifier=$team/" >&2
    exit "${PIPESTATUS[0]}"
    ;;
esac
exec /usr/bin/codesign "$@"
DOUBLE

cat >"$doubles/xcrun" <<'DOUBLE'
#!/bin/bash
case "$1 $2" in
  "notarytool submit")
    echo "xcrun $*" >>"$LOG"
    [[ $3 == *.dmg ]] || exit 99
    /usr/bin/codesign --verify --strict "$3" || exit 99
    case $CASE in
      no-credentials) echo "Error: No Keychain password item found for profile: $5" >&2; exit 69 ;;
      notary-timeout) echo '{"id":"'"$UUID"'","message":"Timeout"}'; exit 1 ;;
      notary-garbage) echo 'internal error'; exit 0 ;;
    esac
    status=Accepted
    [ "$CASE" != rejected ] || status=Invalid # and success, as the real one
    sum=$(shasum -a 256 "$3" | cut -d' ' -f1)
    [ "$CASE" != other-image ] || sum=${sum//[0-9]/0}
    echo '{"jobId":"'"$UUID"'","status":"'"$status"'","sha256":"'"$sum"'","issues":null}' >"$STATE/log"
    echo '{"id":"'"$UUID"'","message":"Processing complete","status":"'"$status"'"}'
    ;;
  "notarytool log")
    echo "xcrun $*" >>"$LOG"
    [ "$CASE" != no-log ] || exit 1
    cp "$STATE/log" "${!#}"
    ;;
  "stapler staple")
    echo "xcrun $*" >>"$LOG"
    [ "$CASE" != staple-fails ] || exit 65
    if [ "$CASE" = staple-late ] && [ ! -e "$STATE/late" ]; then touch "$STATE/late"; exit 65; fi
    # Change a reserved byte at the end of the UDIF trailer and re-sign.
    # This simulates a change to the image bytes while keeping a mountable,
    # signature-verified image. It is not an Apple notarization ticket.
    perl -e 'open my $f, "+<", $ARGV[0] or die $!; seek $f, -1, 2 or die $!; print $f "T" or die $!' "$3" || exit 99
    /usr/bin/codesign --force --sign - --timestamp=none --identifier io.github.apogeedev.lunar.installer "$3"
    ;;
  "stapler validate")
    echo "xcrun $*" >>"$LOG"
    [ "$CASE" != invalid-ticket ] && [ "$(tail -c 1 "$3")" = T ]
    ;;
  *) exec /usr/bin/xcrun "$@" ;;
esac
DOUBLE

cat >"$doubles/spctl" <<'DOUBLE'
#!/bin/bash
echo "spctl $*" >>"$LOG"
[[ " $* " == *" --type open --context context:primary-signature "* && ${!#} == *.dmg ]] || exit 99
case $CASE in
  gatekeeper-rejects) echo "${!#}: rejected" >&2; exit 3 ;;
  gatekeeper-off) printf '%s: accepted\noverride=security disabled\n' "${!#}" >&2 ;;
  *) printf '%s: accepted\nsource=Notarized Developer ID\n' "${!#}" >&2 ;;
esac
DOUBLE

cat >"$doubles/hdiutil" <<'DOUBLE'
#!/bin/bash
echo "hdiutil $*" >>"$LOG"
if [ "$CASE" = convert-fails ] && [ "$1" = convert ] && [ "$4" = UDZO ]; then
  exit 1
fi
if [ "$CASE" = wrong-template ] && [ "$1" = convert ] && [ "$4" = UDRW ]; then
  case $2 in
    */unsigned-template.dmg) set -- "$1" "${2%/*}/template.dmg" "${@:3}" ;;
    */template.dmg) set -- "$1" "${2%/*}/unsigned-template.dmg" "${@:3}" ;;
  esac
fi
if [ "$CASE" = wrong-store ] && [ "$1" = attach ] && [[ ${!#} == */writable.dmg ]]; then
  /usr/bin/hdiutil "$@" || exit
  if [ -f "$7/.background.tiff" ]; then
    cp "$CLEAN_STORE" "$7/.DS_Store"
  else
    cp "$UNSIGNED_STORE" "$7/.DS_Store"
  fi
  exit
fi
if [ "$CASE" = bad-layout ] && [ "$1" = attach ] && [[ ${!#} == */writable.dmg ]]; then
  /usr/bin/hdiutil "$@" || exit
  rm -- "$7/Applications"
  exit
fi
exec /usr/bin/hdiutil "$@"
DOUBLE

printf '#!/bin/bash\necho "sleep $*" >>"$LOG"\n' >"$doubles/sleep"
chmod +x "$doubles"/*

name=Lunar-1.2.3-macos-arm64
sed -i '' 's/^var Version = .*/var Version = "1.2.3"/' "$src/cmd/lunar/version.go"
git_src commit -qam "a version for the tests"
release=$src/bin/release/$name
unsigned_name=$name-unsigned
unsigned_release=$src/bin/release/$unsigned_name
failures=0 code=0

run() { # case, command to run from the temporary checkout
  local case=$1
  shift
  rm -rf -- "$STATE"
  mkdir "$STATE"
  : >"$LOG"
  code=0
  (cd "$src" && CASE=$case PATH=$doubles:$PATH "$@") >"$work/out" 2>&1 || code=$?
}
release() { run "$1" env RELEASE_IDENTITY="$title" RELEASE_NOTARY_PROFILE=test-profile make release; }
unsigned() { run "$1" env RELEASE_IDENTITY="$title" RELEASE_NOTARY_PROFILE=test-profile make release-unsigned; }
dry_run() { run none make release-check; }
direct() { run none tools/release.sh "$@"; }
unset RELEASE_IDENTITY RELEASE_NOTARY_PROFILE MAKEFLAGS MFLAGS

check() { # what, command
  local what=$1
  shift
  if "$@"; then
    echo "ok    $what"
  else
    echo "FAIL  $what (exit code $code)"
    sed 's/^/      | /' "$work/out"
    failures=$((failures + 1))
  fi
}

said() { grep -qF -- "$1" "$work/out"; }
called() { grep -qE -- "$1" "$LOG"; }
nothing_left() { [ -z "$(ls -A "$src/bin/release" 2>/dev/null)" ] && [ -z "$(find "$src/bin" -maxdepth 1 -name '.lunar-*' 2>/dev/null)" ]; }
refused() { [ "$code" -ne 0 ] && said "$1" && nothing_left; }
refused_early() { refused "$1" && ! called '^codesign|notarytool'; }
refused_before_upload() { refused "$1" && ! called notarytool; }

with_image() ( # image, command to run on the privately mounted volume
  local image=$1 mountpoint=$work/mount
  shift
  mkdir -p "$mountpoint"
  hdiutil attach -readonly -nobrowse -noautoopen -owners off -mountpoint "$mountpoint" "$image" </dev/null >&2 ||
    return 1
  trap 'hdiutil detach "$mountpoint" >&2 || hdiutil detach -force "$mountpoint" >&2' EXIT
  "$@" "$mountpoint"
)
save_layout() { cp "$3/.DS_Store" "$3/$2" "$1/"; } # reference directory, background, mountpoint
compare_layout() { # reference directory, background, mountpoint
  cmp "$1/.DS_Store" "$3/.DS_Store" && cmp "$1/$2" "$3/$2"
}
clean_layout() { with_image "$1" compare_layout "$work/clean" .background.png; }
unsigned_layout() { with_image "$1" compare_layout "$work/unsigned" .background.tiff; }
mkdir "$work/clean" "$work/unsigned"
layout=$src/tools/macos/dmg-layout
with_image "$layout/template.dmg" save_layout "$work/clean" .background.png
with_image "$layout/unsigned-template.dmg" save_layout "$work/unsigned" .background.tiff

# Without credentials.
dry_run
local_dmg=$src/bin/release-check/$name-local-check.dmg
unsigned_local_dmg=$src/bin/release-check/$unsigned_name-local-check.dmg
local_check_passed() {
  [ "$code" = 0 ] && [ -s "$1" ] && said "Do not distribute" && nothing_left &&
    said "sha256:     $(shasum -a 256 "$1" | cut -d' ' -f1)" &&
    ! called 'security|notarytool|stapler|spctl|--timestamp |--sign [^-]'
}
check "dry run makes a disk image without credentials or Apple's services" local_check_passed "$local_dmg"
check "the local check image has the clean layout" clean_layout "$local_dmg"
relay_builds() { [ "$code" = 0 ] && [ "$(grep -c '^Building the Linux relays' "$work/out")" = "$1" ]; }
check "the first run builds the relays once" relay_builds 1
first=$(sed -n 's/^code hash: *//p' "$work/out")
dry_run
same_hash() { [ "$code" = 0 ] && [ -n "$first" ] && [ "$first" = "$(sed -n 's/^code hash: *//p' "$work/out")" ]; }
check "a second dry run gives the same code" same_hash
check "a second dry run does not build the relays again" relay_builds 0
direct --dry-run --identity "$title"
check "dry run refuses an identity" refused_early "takes no identity"
for conflict in --identity --keychain-profile; do
  direct --unsigned "$conflict" unused
  check "unsigned refuses $conflict" refused_early "--unsigned cannot be combined with $conflict"
  direct "$conflict" unused --unsigned
  check "unsigned refuses preceding $conflict" refused_early "--unsigned cannot be combined with $conflict"
  direct --dry-run --unsigned "$conflict" unused
  check "unsigned dry run refuses $conflict" refused_early "--unsigned cannot be combined with $conflict"
done
run none env RELEASE_NOTARY_PROFILE=test-profile make release
check "a release without an identity" refused_early "set RELEASE_IDENTITY"
run none env RELEASE_IDENTITY="$title" make release
check "a release without a credential reference" refused_early "set RELEASE_NOTARY_PROFILE"
run none make release
check "no credentials supplied to make release" refused_early "set RELEASE_IDENTITY"

# The identity.
release no-identity
check "identity not in the keychain" refused_early "no valid signing identity"
release ambiguous
check "two identities of one name" refused_early "several identities"
direct --identity "Developer ID Application" --keychain-profile test-profile
check "part of an identity's name" refused_early "no valid signing identity"
direct --identity "$other" --keychain-profile test-profile
check "identity of another kind" refused_early "not a Developer ID Application identity"

# The checkout.
echo >>"$src/README.md"
release none
check "uncommitted change" refused_early "not committed"
unsigned none
check "unsigned refuses an uncommitted change" refused_early "not committed"
run none make release-check-unsigned
check "unsigned local check allows changes and uses no Apple services" local_check_passed "$unsigned_local_dmg"
check "unsigned local check reports the uncommitted changes" said "includes changes that are not committed"
check "the unsigned local check image has the instructions layout" unsigned_layout "$unsigned_local_dmg"
direct --unsigned --dry-run
check "unsigned local check accepts the flags in reverse order" local_check_passed "$unsigned_local_dmg"
check "reverse flag order also reports uncommitted changes" said "includes changes that are not committed"
clean_preview=$(shasum -a 256 "$local_dmg")
run convert-fails make release-check-unsigned
check "failed unsigned preview reports conversion failure" refused "cannot create the read-only disk image"
check "failed unsigned preview clears its stale image" test ! -e "$unsigned_local_dmg"
check "failed unsigned preview keeps the clean preview" test "$clean_preview" = "$(shasum -a 256 "$local_dmg")"
git_src checkout -q README.md
touch "$src/cmd/lunar/new.go"
release none
check "untracked file" refused_early "not committed"
unsigned none
check "unsigned refuses an untracked file" refused_early "not committed"
rm "$src/cmd/lunar/new.go"

committed() { # a change to a file by sed, for one dry run
  sed -i '' "$2" "$src/$1"
  git_src commit -qam change
  dry_run
  git_src reset -q --hard HEAD~1
}
dry_run_refused() { refused "$1" && [ ! -e "$local_dmg" ]; }
dry_run # for the next one to remove
committed tools/app.sh '/CFBundleVersion</{n;s/\$version/9.9.9/;}'
check "versions that differ, after a good run: no stale image" dry_run_refused "CFBundleVersion is '9.9.9'"
committed tools/app.sh 's/tags=desktop,production ;;/tags=desktop ;;/'
check "a development build" dry_run_refused "build tags is 'desktop'"
committed tools/app.sh 's|^cp LICENSE .*|&; cp "$binary" "$resources/helper"|'
check "nested code" dry_run_refused "nested code"
in_bundle() { # a command to run in the app's relay directory once app.sh checked it
  committed tools/app.sh 's|^tools/relay.sh --verify .*|&; (cd "$resources/relay"; '"$1"')|'
}
in_bundle 'rm *'
check "an app without the Linux relays" dry_run_refused "the Linux relays in the app are not valid"
in_bundle 'rm lunar-relay-linux-arm64.gz'
check "an app without the relay for ARM64" dry_run_refused "no lunar-relay-linux-arm64.gz"
in_bundle 'echo >>lunar-relay-linux-amd64.gz'
check "a damaged relay" dry_run_refused "the Linux relay files are damaged"
in_bundle 'touch other'
check "another file among the relays" dry_run_refused "other does not belong"
committed tools/app.sh 's|^relay=.*|echo "func init() { println() }" >>cmd/lunar-relay/main.go; &; git checkout -q cmd/lunar-relay|'
check "relays of another source" dry_run_refused "not those of this commit"
committed cmd/lunar/version.go 's/"1.2.3"/"1.2.3-rc1"/'
check "malformed version" dry_run_refused "states no version"

# Signing.
release sign-fails
check "signing fails" refused_before_upload "signing failed"
release sign-does-nothing
check "the app stays signed ad hoc" refused_before_upload "without the hardened runtime"
release no-runtime
check "no hardened runtime" refused_before_upload "without the hardened runtime"
release no-timestamp
check "no secure timestamp" refused_before_upload "no secure timestamp"
release debuggable
check "entitlements" refused_before_upload "with entitlements"
release wrong-team
check "another team's signature" refused_before_upload "the signing team is 'OTHER12345'"
release wrong-certificate
check "not a Developer ID certificate" refused_before_upload "not signed with a Developer ID"

# Image creation and verification.
release convert-fails
check "read-only image conversion fails" refused_before_upload "cannot create the read-only disk image"
unsigned convert-fails
check "failed unsigned image conversion leaves no release or staging" refused "cannot create the read-only disk image"
release image-sign-fails
check "disk image signing fails" refused_before_upload "disk image signing failed"
release bad-layout
check "mounted image is missing the shortcut" refused "visible disk image contents"
release wrong-template
check "signed release rejects the unsigned template" refused "Finder background is missing or does not match"
unsigned wrong-template
check "unsigned release rejects the clean template" refused "Finder background is missing or does not match"
release wrong-store
check "signed release rejects the unsigned .DS_Store with the clean background" refused "Finder layout (.DS_Store digest)"
unsigned wrong-store
check "unsigned release rejects the clean .DS_Store with the unsigned background" refused "Finder layout (.DS_Store digest)"

# Notarization, stapling and Gatekeeper.
release no-credentials
check "missing notarization credentials" refused "notarization did not finish"
release notary-timeout
check "notarization times out" refused "notarization did not finish"
release notary-garbage
check "no result from the notary service" refused "gave no result"
release rejected
check "notarization is refused" refused "is 'Invalid'"
release no-log
check "no notarization log" refused "cannot get the log"
release other-image
check "notarization of another image" refused "the disk image digest that Apple notarized"
release staple-fails
check "stapling fails" refused "cannot staple"
release invalid-ticket
check "ticket validation fails" refused "has no valid notarization ticket"
release gatekeeper-rejects
check "Gatekeeper rejects the disk image" refused "Gatekeeper rejects"
release gatekeeper-off
check "Gatekeeper is turned off" refused "does not see a notarized disk image"

# A release.
release staple-late
released() {
  [ "$code" = 0 ] && [ "$(ls "$release" | tr '\n' ' ')" = "$name.dmg $name.dmg.sha256 build.txt notarization.json " ] &&
    (cd "$release" && shasum -a 256 -c "$name.dmg.sha256" >/dev/null) &&
    grep -qx "commit:     $(git_src rev-parse HEAD)" "$release/build.txt" &&
    [ "$(tail -c 1 "$release/$name.dmg")" = T ] &&
    [ "$(plutil -extract sha256 raw "$release/notarization.json")" != "$(cut -d' ' -f1 "$release/$name.dmg.sha256")" ] &&
    called '^hdiutil attach -readonly -nobrowse -noautoopen' &&
    called '^sleep' && called 'submit .* --keychain-profile test-profile --wait'
}
check "a release, with a ticket that comes late" released
check "the signed release image has the clean layout" clean_layout "$release/$name.dmg"
before=$(shasum -a 256 "$release"/*)
release none
kept() { [ "$code" -ne 0 ] && said "already exists" && ! called '^codesign|notarytool' && [ "$before" = "$(shasum -a 256 "$release"/*)" ]; }
check "a release that exists is kept" kept
rm -r -- "$release"
direct --identity "$hash" --keychain-profile test-profile
check "an identity given by its SHA-1" test "$code" = 0

signed_before=$(shasum -a 256 "$release"/*)
unsigned none
unsigned_released() {
  [ "$code" = 0 ] &&
    [ "$(ls -A "$unsigned_release" | tr '\n' ' ')" = "$unsigned_name.dmg $unsigned_name.dmg.sha256 build.txt " ] &&
    (cd "$unsigned_release" && shasum -a 256 -c "$unsigned_name.dmg.sha256" >/dev/null) &&
    grep -qx "version:    1.2.3" "$unsigned_release/build.txt" &&
    grep -qx "commit:     $(git_src rev-parse HEAD)" "$unsigned_release/build.txt" &&
    grep -qx "signing:    app signed ad hoc and not notarized" "$unsigned_release/build.txt" &&
    called '^codesign --force --sign - --timestamp=none --options runtime .*\.app$' &&
    called '^hdiutil attach -readonly -nobrowse -noautoopen' &&
    ! called '^security|notarytool|stapler|^spctl|--timestamp |--sign [^-]|--sign .*\.dmg$' &&
    [ -z "$(find "$src/bin" -maxdepth 1 -name '.lunar-*')" ]
}
check "an unsigned release ignores credentials and verifies the app and DMG" unsigned_released
check "the unsigned release image has the instructions layout" unsigned_layout "$unsigned_release/$unsigned_name.dmg"
check "signed and unsigned releases coexist" test "$signed_before" = "$(shasum -a 256 "$release"/*)"
before=$(shasum -a 256 "$unsigned_release"/*)
unsigned none
unsigned_kept() {
  [ "$code" -ne 0 ] && said "already exists" && [ ! -s "$LOG" ] &&
    [ "$before" = "$(shasum -a 256 "$unsigned_release"/*)" ] &&
    [ -z "$(find "$src/bin" -maxdepth 1 -name '.lunar-*')" ]
}
check "an unsigned release that exists is kept byte for byte" unsigned_kept

[ "$failures" = 0 ] || { echo "$failures failed" >&2; exit 1; }
echo "all passed"
