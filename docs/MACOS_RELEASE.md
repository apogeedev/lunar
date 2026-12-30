# Releasing the Mac app

`make release` builds a signed, notarized disk image for Apple silicon Macs.
It submits the DMG to Apple's notary service and stages the two GitHub Releases
assets locally and remains the recommended release path. Publishing is a
separate operator action.

## Make an unsigned release

Maintainers without Apple Developer credentials can run `make release-unsigned`
on an Apple silicon Mac with the [app build tools](MACOS_APP.md#requirements).
Start from a clean checkout, including untracked files. The build uses the
version in `cmd/lunar/version.go` and records the current commit. It ignores
`RELEASE_IDENTITY` and `RELEASE_NOTARY_PROFILE`.

After the bundle, hardened runtime signature and disk image checks pass, the
script stages these files in `bin/release/Lunar-<version>-macos-arm64-unsigned/`.

| File | Use |
| --- | --- |
| `Lunar-<version>-macos-arm64-unsigned.dmg` | Public disk image containing the ad hoc signed app |
| `Lunar-<version>-macos-arm64-unsigned.dmg.sha256` | Public checksum sidecar |
| `build.txt` | Operator record of the commit, build details and signing status |

The DMG has no signature and the app is signed ad hoc with hardened runtime.
The Finder window shows how to copy Lunar into Applications and approve first
launch if macOS blocks it.
The ad hoc signature changes with each new build, so macOS may ask again for
approval or permissions. Managed Macs may block the app.

### Check and publish the unsigned DMG

1. Before publishing, have an operator download the exact DMG and sidecar with a
   browser from an authorized staging URL on another supported Apple silicon
   Mac. Use a clean test account with no Lunar data. Confirm the browser set
   quarantine with `xattr -p com.apple.quarantine "$dmg"`, where `dmg` is the
   downloaded filename. Keep Gatekeeper enabled and quarantine intact.
2. Follow the [unsigned download instructions](MAC_GUIDE.md#first-launch-for-unsigned-downloads)
   to verify the checksum, copy the app to Applications and approve first
   launch. In both light and dark mode, check that the Finder window shows the
   full first-launch instructions without clipping, that both icon labels are
   readable, and that the Applications shortcut works. Compare the version and
   commit in the app with `build.txt`. Record the macOS version, warning,
   approval and launch result.
3. Publish the tested DMG and its matching checksum sidecar together on GitHub
   Releases. Label the download **not notarized** in the release notes and link
   to the first-launch instructions. Keep the whole output directory as the
   build record.

## Try it without credentials

```sh
make release-check
make release-check-unsigned
make release-test
```

`make release-check` builds and signs the production app ad hoc with hardened
runtime. It creates `bin/release-check/Lunar-<version>-macos-arm64-local-check.dmg`,
mounts it read-only at a private path, and checks the app copied out of it.
The local check allows uncommitted source changes and reports them. It uses no
credentials or Apple services. Keep this DMG local and use a
[fixture app](#checking-the-hardened-runtime) for launch checks, since the
production app uses real Lunar data and profiles.

`make release-check-unsigned` runs the same local checks with the unsigned
Finder layout and writes
`bin/release-check/Lunar-<version>-macos-arm64-unsigned-local-check.dmg`.

`make release-test` runs the Make entry points in a disposable checkout. It
creates, mounts and ejects real disk images and checks the background and Finder
layout in both releases and both local previews, along with the final checksum
and failure cleanup. It uses stand-ins for Developer ID signing, notarization,
stapling and Gatekeeper, and exercises unsigned releases with real ad hoc
signing. Use the [clean Mac procedure](#check-it-on-another-mac)
to verify those steps with the actual download.

## Set up once

Prepare the following on the signing Mac.

- What [building the app](MACOS_APP.md#requirements) needs. `notarytool` and
  `stapler` come with the command line tools.
- Membership of the Apple Developer Program, and a **Developer ID Application**
  certificate with its private key in the keychain. List the valid identities with
  `security find-identity -v -p codesigning`.
- Notarization credentials in the keychain, under a name of your choice. This asks
  for them, so that no secret ends up in the shell history:

  ```sh
  xcrun notarytool store-credentials '<profile>'
  ```

  With an Apple ID, use an app-specific password, not that of the account.

The script takes only the name of that profile, never a password or key, and sets
up none of this itself. Keep certificates, keys and passwords out of the checkout.

## Make a release

1. Choose the commit. The version is the one in `cmd/lunar/version.go`; raising it
   is a change of its own. Run the checks the release calls for.
2. Build from a clean checkout of that commit.

   ```sh
   RELEASE_IDENTITY='Developer ID Application: <name> (<team>)' \
     RELEASE_NOTARY_PROFILE='<profile>' make release
   ```

   Set both inputs explicitly. Use the exact certificate name or its SHA-1
   from `security find-identity -v -p codesigning`. The profile is the
   keychain item name you chose during setup. Unlock the keychain and
   authorize access to the private key for signing.
3. Find the result in `bin/release/Lunar-<version>-macos-arm64/`.

   | File | Use |
   | --- | --- |
   | `Lunar-<version>-macos-arm64.dmg` | Public GitHub Releases download |
   | `Lunar-<version>-macos-arm64.dmg.sha256` | Public checksum sidecar for the stapled DMG |
   | `build.txt` | Operator record of commit, toolchain, code hash, team and submission ID |
   | `notarization.json` | Operator copy of Apple's log, including the submitted DMG digest |

4. Do the [checks on another Mac](#check-it-on-another-mac) before anyone gets it,
   and record the [manual checks](../qa/desktop/MANUAL.md). Run `make qa-mac`
   for the observed hidden evidence. In a separately agreed operator session,
   run `make qa-mac-interactive`, `make qa-mac-interactive QA_MAC_JOB=parity-hardened`
   and `make qa-mac-interactive QA_MAC_JOB=ssh-hardened`. Record the outcomes
   separately. See the [release matrix](../qa/TRACEABILITY.md#mac-app).
5. Keep the whole directory somewhere safe, for as long as someone may have to
   [go back to this version](#go-back-to-an-older-version).

### What the script makes sure of

- **Source:** no uncommitted or untracked files. The executable records this very
  commit and the production build tags. Go settings of the user are ignored.
- **Metadata:** one version in `version.go`, both fields of `Info.plist` and the
  name of the DMG; the permanent bundle identifier; arm64 only; the same
  deployment target in the executable and `Info.plist`.
- **Linux relays:** both are in the app, match their manifest, and are the same
  bytes as the relays that `tools/relay.sh` gives for this source, which it builds
  only if `bin/relay` has none for it. The summary lists their digests.
- **Signature.** The app has hardened runtime and no entitlements. The app and
  read-only DMG both have strict, timestamped Developer ID Application signatures
  from the selected team.
- **Notarization.** Apple's submission result and log must both say `Accepted`.
  The log must identify the same submission and contain the SHA-256 of the DMG
  before stapling. Stapler and Gatekeeper then check the stapled DMG.
- **Result.** The script calculates the public checksum after stapling. It mounts
  the finished DMG read-only, checks the Finder assets and Applications shortcut,
  and verifies the app signature and bundled resources on a copy after ejecting.

Staging and private mounts live under `bin/`. The script ejects the image and
cleans staging on exit. If macOS refuses to eject even with a forced detach, the
script reports the mount path and leaves staging available for manual cleanup.
The final release directory appears only after the checks pass. Move an existing
release directory aside to repeat a release of the same version.

The app has no nested code: no frameworks, helpers or libraries of its own. The
Linux relays in its resources are compressed files that macOS never runs, and the
app's signature covers them. If nested code appears, the script stops. Each such item then has to be signed in the script with
the same options, innermost first and before the app. Do not use
`codesign --deep` for signing.

### If it fails

| Message | What to do |
| --- | --- |
| `no valid signing identity` | Compare with `security find-identity -v -p codesigning`. An expired certificate, or one without its key, is not listed. |
| `signing failed` | Unlock the keychain and allow the use of the key. A secure timestamp needs access to Apple's server. |
| `notarization did not finish` | With an error about the keychain item, check the profile. After a timeout (two hours) or a lost connection, Apple may still finish: look with `xcrun notarytool history --keychain-profile '<profile>'`. The script cannot resume, so run it again. |
| `Apple did not notarize the disk image` | The log above the message lists the reasons. Fix them in a new commit; do not bypass them. |
| `cannot staple the ticket` | It was tried three times. Run the script again later. |
| `Gatekeeper …` | Check the disk image ticket and signature. `spctl --status` must say `assessments enabled`. |

### Reproducing a build

Dry runs of one commit with the same Go and SDK versions give the same
`code hash`, whatever the checkout's path. The DMG itself contains filesystem timestamps. A release also differs by its signature, timestamp and ticket, so
compare the dry runs, not the releases. `build.txt` has the versions to use.

## Check it on another Mac

Use the actual signed and stapled DMG on a clean supported Apple silicon Mac
that has never seen this build. Include the oldest supported macOS. Use a clean
standard account with no Lunar data or permissions. Record the Mac, macOS
version, account type and result for each step.

1. Download the DMG and matching `.dmg.sha256` with Safari from the release page
   or an authorized staging URL. Disable Safari's “Open safe files after
   downloading” setting before the download so the DMG stays unopened. Verify
   the checksum and confirm the browser set quarantine.

   ```sh
   cd ~/Downloads
   dmg="Lunar-<version>-macos-arm64.dmg"  # Substitute the actual version
   shasum -a 256 -c "$dmg.sha256"
   xattr -p com.apple.quarantine "$dmg"
   ```

2. Disconnect the network before first opening the DMG. Double-click it in
   Finder. Open the **Lunar** volume from the Finder sidebar if no window
   appears. Verify the window shows **Lunar.app**, an arrow pointing right, and
   the **Applications** shortcut. Drag the app onto the shortcut, wait for the
   copy, then eject the image.
3. Still offline, launch the copied app from Applications. Approve the normal
   first-open confirmation if prompted. Record any Gatekeeper failure and stop
   if macOS says the app is damaged, unverified or cannot be checked. Keep
   quarantine and Gatekeeper enabled.
4. Reconnect and verify the DMG and installed app.

   ```sh
   spctl --assess --type open --context context:primary-signature -vv "$dmg"
   codesign --verify --strict --deep --verbose=2 /Applications/Lunar.app
   spctl --assess --type execute -vv /Applications/Lunar.app
   ```

   Both Gatekeeper assessments should report `accepted` and
   `source=Notarized Developer ID`. If the Xcode tools are available, run
   `xcrun stapler validate "$dmg"` to check the ticket on the image.
5. Check the version and commit in the sidebar against `build.txt`. Create a
   project in Default and a second profile, select it, quit and reopen. Verify
   the selected profile and both boards persist. Exercise the folder chooser,
   a link, and an agent if one is installed.
6. For upgrade evidence, install the previous signed release in a separate clean
   test account or snapshot. Create projects in Default and a second profile,
   select the second profile, and follow the [upgrade steps](#replace-the-app-and-keep-the-board).
   Verify both profiles, their projects, and the selected profile survive.

## Replace the app and keep the board

The app holds no data of its own. Its catalog and every profile are in
`~/Library/Application Support/Lunar`: `catalog.json` and its companion files list
the boards, `profiles/default` is Default, and `profiles/<id>` are the profiles
created or imported since. Together with what the page keeps, such as unsent text,
that directory holds all the profiles. What WebKit stores and the permissions you
gave are filed by macOS under the bundle identifier. Replacing `Lunar.app` touches
neither.

An upgrade adopts the existing Default board in `profiles/default` without copying
or changing it, creates an empty Default only when there is none, and keeps
Default and every other profile on later upgrades.

1. Quit Lunar with **Quit Lunar** and wait until it has gone from the Dock. Agents
   go on in tmux, and the new version finds them again at the same paths.
2. [Back up the data](#back-up-the-data). A new version may change the databases
   and the catalog when it first opens them, and nothing changes them back.
3. Keep the old release DMG and its matching checksum.
4. Move the new `Lunar.app` to Applications in Finder and choose **Replace**.
   Do not merge the two by copying over the old one with `cp -R`: files left from
   the old version break the signature.
5. Open it and check the version in the sidebar, and that your profiles, their
   projects and the last selection are there.

Do not move or rename the `Lunar` directory or any profile folder: the tmux
sessions of running agents are found by their root path, and the catalog and the
profiles record absolute folder paths. Uninstallers that remove an app's
"leftovers" delete every profile.

Going from a local `make app` build to a release changes the signature, so macOS
may ask again for permissions such as access to a folder.

### Back up the data

Finish or end all agent sessions in every profile first: they write below the same
directory, and a backup does not contain the sessions themselves. Then quit Lunar,
and any `lunar` command that uses any folder below this one, and copy the whole
app directory, including the catalog and all profiles:

```sh
cd ~/Library/Application\ Support
backup="Lunar backup $(date +%Y-%m-%d-%H%M%S)"
pgrep -x Lunar || ditto Lunar "$backup"
```

If this prints a number, Lunar, or a development or test copy of it, is still
running and nothing was copied. Never copy single database files, one profile on
its own, or any of it while Lunar runs: recent changes can be in a `-wal` file
beside the database, and a profile without the catalog is not a backup the app can
open as it was. The backup is offline: nothing of Lunar may have any profile open.
The copy is as private as the original. Work folders of agents and exported copies
are elsewhere and not included.

Restore a backup at the same path, `~/Library/Application Support/Lunar`, with no
folder above it renamed. The path of each profile is part of how running agents
are found in tmux and how saved folder references are kept; do not move or rename
it to restore it.

## Go back to an older version

An older app must not open data that a newer one has used. It refuses a card
database with a newer format, but the other databases and the catalog have no such
check, so it may also start and misread them. In particular, a release from before
profiles does not know the catalog or the named profiles and must not be pointed at
this data directory. Go back to the backup made before the update:

1. In Lunar, end all agent sessions in every profile, and quit. What was done since
   the backup will not be on the boards.
2. Put the newer data aside and the backup in its place, at the same path. Delete
   neither, and do not combine them:

   ```sh
   cd ~/Library/Application\ Support
   newer="Lunar newer data $(date +%Y-%m-%d-%H%M%S)"
   pgrep -x Lunar || { mv Lunar "$newer" && ditto "<backup>" Lunar; }
   ```
3. Use the older DMG from your release archive. Check its `.sha256`, mount it,
   and follow the [signature and Gatekeeper checks](#check-it-on-another-mac).
4. Replace the app in Applications, open it, and check the version, the profiles
   and the boards.

To return to the newer version, quit, swap the directories back in the same way and
install the newer app. Without a backup, do not try the older version on the only
copy of the data: copy that first.

An exported folder is a copy of one profile, not a backup of the app: it leaves out
the catalog and every other profile, and Import and Export accept only data of the
format this build knows. Neither is a way to migrate between versions or to move
data across versions. Back up before changing versions, and keep the matching app
and data together.

To withdraw a release, remove both public assets. Publish fixes under a new
version so each published checksum continues to identify the same DMG.

## Homebrew source tap

The tap targets `apogeedev/homebrew-tap`. The formula
`apogeedev/tap/lunar` is version **2.2.2** and builds from public
`apogeedev/lunar` Git commit
`ad9b942ecd8cd6fe547d536e40165a903bad7099`. The product is Lunar, with bundle
identifier `io.github.apogeedev.lunar`.

On Apple silicon, with Homebrew and Apple Command Line Tools, the formula uses
Homebrew's Go to run `make app`. The Make target invokes `tools/app.sh`, which
builds the macOS 13+ app, bundles the amd64 and arm64 Linux relays with
`tools/relay.sh`, collects notices, and signs the bundle ad hoc. Homebrew stages
the Git checkout with its metadata so Go records the source commit. Go uses an
isolated module and build cache under the ignored build output directory, with
network access to fetch modules. Both caches stay available through notice
collection. The cleaner skips the signed bundle. Verify the signature again
after the keg is installed.

### Prepare the tap export

Export exactly these files from `packaging/homebrew/` to the tap root:

- `Formula/lunar.rb`
- `lunar-install` (keep its executable bit)
- `README.md`
- `LICENSE`

The executable helper comes from the reviewed tap and goes into the keg's
`bin/lunar-install`, which Homebrew links on PATH. The pinned source supplies
the app at `libexec/Lunar.app`. `lunar-install` defaults to `/Applications`
and accepts `--destination-dir DIR` for an existing writable directory. Quit
the existing app before replacing it. Tests, including
`qa/homebrew/lunar-install.test.mjs`, stay in the Lunar repository.

### Verify the export locally

Use a disposable Apple silicon macOS VM or a separate disposable Homebrew prefix
with current Homebrew. Run the following from the Lunar repository with that
prefix's `brew` first on PATH. The prefix must start without a Lunar tap or keg.
Keep the app copy in the temporary destination and leave it unopened.

```sh
scratch=$(mktemp -d)
mkdir -p "$scratch/tap/Formula" "$scratch/Lunar Apps"
cp packaging/homebrew/Formula/lunar.rb "$scratch/tap/Formula/"
cp -p packaging/homebrew/LICENSE packaging/homebrew/README.md \
  packaging/homebrew/lunar-install "$scratch/tap/"
git -C "$scratch/tap" init
git -C "$scratch/tap" add Formula/lunar.rb LICENSE README.md lunar-install
git -C "$scratch/tap" -c user.name='Lunar QA' -c user.email=qa@example.invalid \
  commit -m 'Stage tap export'

export HOMEBREW_NO_AUTO_UPDATE=1
export XDG_CONFIG_HOME="$scratch/config"
brew tap apogeedev/tap "$scratch/tap"
brew trust --formula apogeedev/tap/lunar
brew info apogeedev/tap/lunar
brew style apogeedev/tap/lunar
brew install apogeedev/tap/lunar
brew audit --strict --online apogeedev/tap/lunar
brew test apogeedev/tap/lunar
```

Check the installed executable's source revision and clean state, then exercise
the linked helper. The strict signature check on the copy after uninstall checks
that the app is independent of its keg.

```sh
keg=$(brew --prefix apogeedev/tap/lunar)
"$(brew --prefix go)/bin/go" version -m "$keg/libexec/Lunar.app/Contents/MacOS/Lunar"
"$(brew --prefix)/bin/lunar-install" --destination-dir "$scratch/Lunar Apps"
"$(brew --prefix)/bin/lunar-install" --destination-dir "$scratch/Lunar Apps"
git clone --no-checkout https://github.com/apogeedev/lunar.git "$scratch/lunar-source"
git -C "$scratch/lunar-source" checkout --detach ad9b942ecd8cd6fe547d536e40165a903bad7099
PATH="$(brew --prefix go)/bin:$PATH" "$scratch/lunar-source/tools/relay.sh" --verify \
  "$scratch/Lunar Apps/Lunar.app/Contents/Resources/relay"
brew uninstall apogeedev/tap/lunar
codesign --verify --strict --deep "$scratch/Lunar Apps/Lunar.app"
brew untap apogeedev/tap
```

Expect `vcs.revision=ad9b942ecd8cd6fe547d536e40165a903bad7099` and
`vcs.modified=false`. The relay verification uses the pinned checkout so it
expects the matching relay version. Also run
`node --test qa/homebrew/lunar-install.test.mjs` from the Lunar checkout for
the installer's replacement and refusal cases. Discard the scratch directory
and the disposable prefix after verification.

### Advance or roll back the tap

For each update, select a full commit reachable from the public Lunar repository.
With no GitHub credentials, fetch the commit and read
`cmd/lunar/version.go` at that commit. Update the formula's Git revision and
version together. Use a Homebrew formula `revision` increment for tap packaging
changes at the same app version and reset it when the app version advances.
Keep the previous reviewed tap revision and its source pin available. Repeat the
export verification and have the new export reviewed before publication.

To restore an earlier tap build, recover its exact reviewed export into a local
tap and verify the formula version and Git pin. In a prefix using that export,
uninstall the current `apogeedev/tap/lunar` keg, install from the restored
export, and run `lunar-install` after quitting Lunar. Restore the matching data
backup before opening the older app. Follow
[the app and data rollback procedure](#go-back-to-an-older-version) regardless
of how the app was installed. The copy helper only replaces the bundle.

See the [Homebrew Formula Cookbook](https://docs.brew.sh/Formula-Cookbook) and
[tap guide](https://docs.brew.sh/How-to-Create-and-Maintain-a-Tap).

## Checking the hardened runtime

After changes to native code or process launch, run both fixture checks in a
separately agreed operator session:

```sh
make qa-mac-interactive QA_MAC_JOB=parity-hardened
make qa-mac-interactive QA_MAC_JOB=ssh-hardened
```

The harness signs the bundles ad hoc with hardened runtime before launch. The
signed release still needs the manual checks on another Mac.

## Tested with

| | |
| --- | --- |
| Architecture | Apple silicon (arm64). There is no Intel or universal build. |
| Deployment target | macOS 13.0, set in the executable and `Info.plist` |
| Built and run on | macOS 27.2.1 with its 27.2 SDK, Go 1.27.5. Older versions are untested. |
| Dry run and tests | passed there |
| Developer ID signature, notarization, stapling and Gatekeeper | Simulated by `make release-test` |
| Quarantined download, Finder install and offline launch on a clean Mac | Pending a real release and an operator session |

See Apple's [packaging guide](https://developer.apple.com/documentation/xcode/packaging-mac-software-for-distribution)
and [notarization guide](https://developer.apple.com/documentation/security/notarizing-macos-software-before-distribution).
