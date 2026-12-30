# Homebrew source-install QA

Run from the Lunar checkout on a native Apple silicon Mac that can run
Homebrew 7.0.23. The app's deployment target is macOS 13. The check needs
Apple Command Line Tools, Node, and public network access for GitHub,
Homebrew and Go module downloads. Use a regular account and normal macOS
security settings. The runner creates a fresh Homebrew prefix and synthetic
home under a uniquely named `.lunar-brew-*` directory in this checkout.
Use a writable checkout outside macOS system temporary directories and
without a system-wide `/etc/homebrew/brew.env` override. Homebrew's macOS
sandbox grants write access to system temporary directories and refuses to
build if its own executable would be writable there.

```sh
(cd packaging/homebrew && shasum -a 256 -c ../../qa/homebrew/SHA256SUMS)
node --test qa/homebrew/lunar-install.test.mjs
node qa/homebrew/check.mjs
```

Save the runner's stdout and stderr if you need a log for review. It prints
commands, key assertions and bundle evidence, exits nonzero at the first
failing check, and deletes its scratch directory on success or a handled
failure. After a forced termination, check that the run has stopped before
removing its leftover `.lunar-brew-*` directory. The installer unit tests
use signed stand-ins for additional refusal cases. The unattended gate
requires the complete `check.mjs` run with real source builds.

1. The runner bootstraps Homebrew 7.0.23 into its scratch prefix and trusts
   only `apogeedev/tap/lunar` in the disposable configuration. A Git URL
   rewrite in that run's configuration maps the unpublished tap to a local
   Git repository containing the four exact export files. The first
   `brew install apogeedev/tap/lunar` starts untapped and resolves the formula
   through Homebrew. The Lunar source fetch uses anonymous HTTPS to the public
   repository at the pinned revision.
2. The linked `lunar-install` runs with `--destination-dir` pointing at a
   scratch directory named `Test Applications`. The runner checks
   `brew test`, provenance, installed helper link and bytes, app identity,
   deployment target, signature, licenses, relay payloads and quarantine
   attributes. It checks that rerunning the helper keeps the same bundle and
   that a signed bundle with the display utility's identity is refused.
3. For `brew upgrade apogeedev/tap/lunar`, the runner creates a disposable
   Git commit from the public source and changes its version to 2.2.2. Only
   the scratch tap points to this local Git source. Homebrew builds it using
   the same formula install body. With the old copied bundle marked immutable,
   the helper must report a failed swap and preserve the original. Clearing
   the fixture flag and rerunning the helper must replace the copy with the
   upgraded signed bundle. The fixture is solely for the upgrade check.
4. `brew uninstall apogeedev/tap/lunar` must remove the keg and helper link
   while the standalone copy remains valid and the synthetic profile file
   stays intact. The runner deletes that copy, restores the exact reviewed
   tap, reinstalls from the public pin, verifies the fresh copy, then
   uninstalls and untaps before discarding the scratch directory.

The public command uses the published tap on GitHub, the operator's existing
Homebrew prefix, and the helper's default `/Applications` destination. The
runner disables Homebrew auto-update and analytics, updates the scratch tap
explicitly, and keeps Go installed after uninstall for the relay checks.
It records quarantine attributes as found on the keg and copied app.
See [Evidence](EVIDENCE.md) for observed results.

For a new reviewed export, update the public pin and versions in `check.mjs`.
Regenerate the manifest from the four reviewed files before running the gate.

```sh
(cd packaging/homebrew && shasum -a 256 Formula/lunar.rb LICENSE README.md lunar-install) > qa/homebrew/SHA256SUMS
```

## Separate clean-Mac checklist

All items below are **unobserved** in the unattended gate. Perform them only
in a separately authorized operator session on a clean Apple silicon Mac.
See [Mac app QA](../desktop/README.md) and the
[release guide](../../docs/MACOS_RELEASE.md).

- After a real install, locate Lunar in Applications in Finder and by name
  in Spotlight. Record any indexing delay or collision with the display utility.
- From Finder or Spotlight, observe the genuine first-open flow and record
  any Gatekeeper warning or block and the user's available actions.
- Exercise features that request macOS permissions. Record any dialogs, then
  repeat after a real upgrade and record which prompts recur.
