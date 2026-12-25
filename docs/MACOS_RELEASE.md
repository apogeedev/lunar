# Releasing the Mac app

`tools/release.sh` turns a commit into a ZIP that other Macs accept: signed with a
Developer ID, notarized by Apple and stapled. It is for distribution outside the
Mac App Store. It uploads the app to Apple's notary service and nowhere else;
publishing the ZIP is a separate decision. Nothing else in the repository needs
any of this: `make app` and all other builds work without an Apple account.

## Try it without credentials

```sh
make release-check        # tools/release.sh --dry-run
make release-test         # tests of the script, about two minutes
```

The dry run builds the app, signs it ad hoc but otherwise as a release (hardened
runtime, same identifier), and puts
`Lunar-<version>-macos-arm64-local-check.zip` in `bin/release-check`. It then
unpacks the ZIP with both `unzip` and `ditto` and checks each copy. It contacts no
Apple service and reads no keychain. Changes that are not committed are allowed,
and reported. Do not distribute this ZIP: Gatekeeper blocks it on other Macs. Do
not open its app for a check either, as it uses your real Lunar data and profiles;
use a [fixture app](#checking-the-hardened-runtime) for that.

`make release-test` runs the release itself with stand-ins for the certificate and
Apple's services, and makes each step fail in turn. It says nothing about the real
services.

## Set up once

An operator needs:

- What [building the app](MACOS_APP.md#requirements) needs. `notarytool` and
  `stapler` come with the command line tools.
- Membership of the Apple Developer Program, and a **Developer ID Application**
  certificate with its private key in the keychain. List the valid identities with
  `security find-identity -v -p codesigning`.
- Notarization credentials in the keychain, under a name of your choice. This asks
  for them, so that no secret ends up in the shell history:

  ```sh
  xcrun notarytool store-credentials <profile>
  ```

  With an Apple ID, use an app-specific password, not that of the account.

The script takes only the name of that profile, never a password or key, and sets
up none of this itself. Keep certificates, keys and passwords out of the checkout.

## Make a release

1. Choose the commit. The version is the one in `cmd/lunar/version.go`; raising it
   is a change of its own. Run the checks the release calls for.
2. In a checkout of that commit without changes:

   ```sh
   tools/release.sh \
     --identity 'Developer ID Application: <name> (<team>)' \
     --keychain-profile <profile>
   ```

   Both options are required, and nothing is picked for you. The identity is its
   full name, or its SHA-1 if several have the same name. macOS may ask whether
   `codesign` may use the key.
3. Find the result in `bin/release/Lunar-<version>-macos-arm64/`:

   | File | |
   | --- | --- |
   | `Lunar-<version>-macos-arm64.zip` | the download |
   | `….zip.sha256` | its checksum, for `shasum -a 256 -c` |
   | `build.txt` | commit, Go and SDK versions, code hash, team, submission |
   | `notarization.json` | Apple's log of the notarization |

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
  name of the ZIP; the permanent bundle identifier; arm64 only; the same
  deployment target in the executable and `Info.plist`.
- **Linux relays:** both are in the app, match their manifest, and are the same
  bytes as the relays that `tools/relay.sh` gives for this source, which it builds
  only if `bin/relay` has none for it. The summary lists their digests.
- **Signature:** valid and strict, from a Developer ID Application certificate of
  the team in the identity's name, with hardened runtime, a secure timestamp and
  no entitlements.
- **Notarization:** status `Accepted`, for the SHA-256 of the archive that was
  sent. `notarytool` also exits successfully for a rejected app, so its exit code
  is not enough.
- **Result:** the app is archived after stapling, then unpacked and checked again,
  including by Gatekeeper on this Mac.

All work happens in a temporary directory under `bin/`. The release directory
appears only after the last check, so a run that fails leaves none. An existing
one is never replaced or reused: move it away to repeat a release.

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
| `notarization did not finish` | With an error about the keychain item, check the profile. After a timeout (two hours) or a lost connection, Apple may still finish: look with `xcrun notarytool history --keychain-profile <profile>`. The script cannot resume, so run it again. |
| `Apple did not notarize the app` | The log above the message lists the reasons. Fix them in a new commit; do not bypass them. |
| `cannot staple the ticket` | It was tried three times. Run the script again later. |
| `Gatekeeper …` | Do not distribute the app. `spctl --status` must say `assessments enabled`. |

### Reproducing a build

Dry runs of one commit with the same Go and SDK versions give the same
`code hash`, whatever the checkout's path. The ZIP itself differs, as it contains
file times. A release also differs by its signature, timestamp and ticket, so
compare the dry runs, not the releases. `build.txt` has the versions to use.

## Check it on another Mac

These checks need a person and the real ZIP. Use a Mac that has never run this
build, or at least a new standard user account (System Settings → Users & Groups),
which has no Lunar data, permissions or developer tools set up. Include the oldest
macOS that the release is meant for.

1. Download the ZIP there with Safari from wherever it will be offered, or from a
   private staging place. A copy made by `curl`, `scp` or a shared folder may carry
   no quarantine mark, and then Gatekeeper is not tested.
2. Compare the checksum: `shasum -a 256 ~/Downloads/Lunar-*.zip`. If Safari has
   already unpacked the ZIP, turn off "Open safe files after downloading" and
   download it again.
3. Unpack it in Finder, and check that the mark is there and what Gatekeeper says:

   ```sh
   cd ~/Downloads
   xattr -p com.apple.quarantine Lunar.app
   spctl --assess --type execute -vv Lunar.app
   codesign --verify --strict --deep --verbose=2 Lunar.app
   ```

   `spctl` must print `accepted` and `source=Notarized Developer ID`. If
   `xcrun stapler validate Lunar.app` is available there, it must pass too.
4. Move `Lunar.app` to Applications in Finder, disconnect the network and open it.
   macOS must ask once whether to open an app downloaded from the Internet, name
   Apple's check for malicious software, and offer **Open**. This shows that the
   stapled ticket works offline. Any message that the app is damaged, or cannot be
   checked or verified, fails the release. Do not work around it in Privacy &
   Security or by removing the mark.
5. Reconnect. Check the version and commit at the bottom of the sidebar against
   `build.txt`, then create a project, quit, and open the app again. It must open
   without a question and show the project in the Default profile. Create another
   profile, switch to it and back, then quit and open again: it shows the last
   profile selected.
6. Use the folder chooser, a link, and an agent if one is installed there.

Note the Mac, macOS version, account type and result of each step.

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
3. Keep the old app or its ZIP, for example as `Lunar 1.0.0.zip`.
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
3. Take the older ZIP from where the release was kept, not from an unknown source.
   Compare it with its `.sha256`, unpack it, and check it with `spctl` and
   `codesign` as [above](#check-it-on-another-mac). Its signature and ticket stay
   valid after the certificate expires, but not if it is revoked.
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

To withdraw a release, take its ZIP down. Never change what is in a published ZIP:
a fix gets a new version.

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
| Hardened runtime | a fixture app, signed ad hoc, ran there from an unpacked ZIP |
| Developer ID signature, notarization, stapling, Gatekeeper, a quarantined download | **not yet done with the real services**; only with stand-ins in `make release-test` |

Apple's own documentation:
[Notarizing macOS software before distribution](https://developer.apple.com/documentation/security/notarizing-macos-software-before-distribution).
