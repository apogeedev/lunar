# Homebrew verification evidence

Run on 2026-12-30 for `lunar-aohwmg`. The reviewed tap export comes from
`50de3120f36f024cbbd874123e0faa7fc29bd2d4` (`lunar-6fyogu`). The public
Lunar source pin recorded on `lunar-azcrh2` is
`1903da18db41d03d61bf682fd7784115c67b2c35`, version **2.2.1**.

## Export and environment

[SHA256SUMS](SHA256SUMS) covers the four files at the tap root. The Git
mode is `100755` for `lunar-install` and `100644` for each other file.
The initial tap and the restored tap are checked against the source export
by file list, bytes and Git mode.

- Native Apple silicon (arm64), macOS 27.3.1 (26C91), SDK 27.3 and Apple
  Command Line Tools 27.3.0.0.1796019205.
- Node 26.15.1, Homebrew 7.0.23 at
  `e6713d7a42fd22bcc85260a69b1cb77f6b415bdb`, and Homebrew Go 1.27.5.
- System assessments enabled. Homebrew's build sandbox was enabled.
  The prefix, home, Git URL mapping, trust, caches and app destinations
  belonged to the run. The public source fetched over anonymous HTTPS.
- Homebrew warned about the nondefault prefix and the unavailable remote
  tap during auto-tap. The mapped clone and the relocatable Go bottle
  installed successfully. A preliminary attempt under system temp
  stopped at Homebrew's sandbox write check and was discarded.

## Commands and observations

```sh
(cd packaging/homebrew && shasum -a 256 -c ../../qa/homebrew/SHA256SUMS)
node --test qa/homebrew/lunar-install.test.mjs
node qa/homebrew/check.mjs
```

The four export digests matched. All three helper tests passed, including
refusal of a running stand-in, a symlink, a malformed bundle, and a
tampered signature. The unattended runner uses the real Homebrew resolver,
source builds and linked helper.

| Step | Observation |
| --- | --- |
| `brew install apogeedev/tap/lunar`, linked `lunar-install --destination-dir`, and `brew test apogeedev/tap/lunar` | Homebrew auto-tapped the staged files, selected 2.2.1, and built with `make app`. The helper resolved to the matching keg and its bytes matched the reviewed export. |
| Bundle verification | `go version -m` recorded the pinned revision, `vcs.modified=false`, `GOARCH=arm64` and the `desktop,production` build tags. The plist and `vtool` gave macOS 13.0. The app and copy passed strict deep signing checks with `io.github.apogeedev.lunar` and an ad hoc signature. The MIT license and third-party notices were present. |
| Repeat installer and display-utility refusal | The repeat reported that Lunar was already installed and preserved its inode, executable hash and code signature. The helper printed the optional zap warning on success and refusal. The signed fixture with ID `fyi.lunar.Lunar` retained its inode, plist and valid signature after refusal. |
| `brew upgrade apogeedev/tap/lunar` and `brew test apogeedev/tap/lunar` | Homebrew advanced 2.2.1 to 2.2.2 and built from the disposable version commit. The newly linked helper resolved to the 2.2.2 keg. The old standalone app retained its previous inode and signature before the helper ran. |
| Failed swap and retry | With the old bundle marked immutable, the helper exited 1 with `Cannot place Lunar at … Operation not permitted`. The inode, executable hash and valid signature survived, and staging was removed. Clearing the fixture flag and rerunning the helper replaced the copy. Its version, executable bytes and signature matched the 2.2.2 keg, and both relays verified. |
| `brew uninstall apogeedev/tap/lunar` | Homebrew removed the Lunar keg and helper link. The standalone copy kept its inode and valid signature, and its relays still verified. The synthetic profile directory and sentinel file survived. |
| Restore and reinstall | After deleting the disposable app copy, the runner restored the reviewed export and ran `brew install apogeedev/tap/lunar` and the linked helper again. The rebuilt 2.2.1 app passed the same formula test, signing and relay checks, then the runner uninstalled and untapped Lunar. |

The local test-only 2.2.2 commit in this run was
`842a691987d2b8b90b2a057079408cf477d1c8f6`. The formula build stamped
that fixture revision and `vcs.modified=false`.

The pinned `tools/relay.sh --verify` validated both Linux payloads and their
notices from the copied app. The 2.2.1 build produced these compressed
payload digests.

| Target | SHA-256 |
| --- | --- |
| Linux amd64 | `1d96a06cc0240e08e9f49b485f83e53990c7d6b0d7d7aa177aa8d56d0f20c55d` |
| Linux arm64 | `36edebb40525608e49cc969613092a7883f530584cc41d1eb9074865b1db3b08` |

Recursive `xattr -r` inspection found zero entries with
`com.apple.quarantine` in both the initial and upgraded kegs and copied
apps. The checks used the observed attributes without setting or deleting
them.

## Cleanup

The final run exited 0. After the second uninstall and untap, the runner
checked that the synthetic profile sentinel was intact, cleared its Go
module cache, and confirmed the scratch root was gone. A preliminary run
had left read-only Go module directories after completing the app checks.
Those directories were removed and the entire gate was rerun with the
cleanup in place.

## Outstanding operator checks

Finder and Spotlight discovery, actual first-open outcomes, and macOS
permission prompts remain unobserved. The recursive attribute check covers
the unattended bundles on this host. See the [clean-Mac checklist](README.md#separate-clean-mac-checklist).
