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
node --test qa/desktop/*.test.mjs
make qa-mac
node qa/desktop/updater.mjs
```

Save the runner's stdout and stderr if you need a log for review. It prints
commands, key assertions and bundle evidence, exits nonzero at the first
failing check, and deletes its scratch directory on success or a handled
failure. After a forced termination, check that the run has stopped before
removing its leftover `.lunar-brew-*` directory. The installer unit tests
use signed stand-ins for additional refusal cases. The unattended gate
requires the complete `check.mjs` run with real source builds.

1. The runner bootstraps Homebrew 7.0.23 into its scratch prefix and trusts
   only `apogeedev/tap/lunar` in the disposable configuration. In the default
   local run, a Git URL rewrite maps the tap to a scratch
   Git repository initialized with the four exact export files. Only the
   scratch formula changes to select the reviewed local 2.2.2 commit. The first
   `brew install apogeedev/tap/lunar` starts untapped and resolves the formula
   through Homebrew. The runner checks the embedded Git revision of each build.
2. The linked `lunar-install` runs with `--destination-dir` pointing at a
   scratch directory named `Test Applications`. The runner checks
   `brew test`, provenance, installed helper link and bytes, app identity,
   deployment target, signature, licenses, relay payloads, quarantine
   attributes and the helper's install receipt. It checks that rerunning the
   helper keeps the same bundle and that a signed bundle with the display
   utility's identity is refused.
3. For `brew upgrade apogeedev/tap/lunar`, the runner creates a disposable
   Git commit from the initial source and increments its patch version
   from 2.2.2 to 2.2.3. Only the scratch tap points to this local Git source.
   Homebrew builds it using the same formula install body. With the old copied
   bundle marked immutable, the helper must report a failed swap and preserve
   the original. Clear the fixture flag and rerun the helper to verify the
   upgraded signed bundle replaces the copy.
4. `brew uninstall apogeedev/tap/lunar` must remove the keg and helper link
   while the standalone copy remains valid and the synthetic profile file
   stays intact. The runner deletes that copy, restores the initial scratch
   formula, reinstalls from the same revision, verifies the fresh copy, then
   uninstalls and untaps before discarding the scratch directory.

The normal user install uses the published tap on GitHub, the user's existing
Homebrew prefix, and the helper's default `/Applications` destination. The
runner disables Homebrew auto-update and analytics, updates the scratch tap
explicitly, and keeps Go installed after uninstall for the relay checks.
It records quarantine attributes as found on the keg and copied app.
See [Evidence](EVIDENCE.md) for observed results.

For a new reviewed export, regenerate the manifest from the four reviewed files.
After publication, run `node qa/homebrew/check.mjs --public-pin`. It starts
untapped and installs from public GitHub over anonymous HTTPS. It checks
the cloned tap's paths, bytes and modes against the export and runs
`brew style` and `brew audit --strict --online` on the published formula.
The upgrade fetches a commit from the scratch tap directly. The reinstall
fetches the original public tap commit again.

```sh
(cd packaging/homebrew && shasum -a 256 Formula/lunar.rb LICENSE README.md lunar-install) > qa/homebrew/SHA256SUMS
```

Both Homebrew runs inspect production bundles without launching them.
The separate [hidden Mac check](../desktop/README.md) in
`qa/desktop/updater.mjs` builds two signed accessory fixtures from the checkout.
It uses a private keg layout, seeded profile and real tmux pane. Only those
builds substitute the private prefix, home, identity, helper digest and a
scripted click for trusted input. The Swift helper hands its launch path to
the observed runner for direct execution. This exercises the dialog, bound
request, native shutdown, replacement and restart without LaunchServices.
The failed-save probe injects a page rejection. The installer tests use
signed stand-ins and recorded launch attempts for recovery cases. None of
these checks establishes first-launch or permission behavior.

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
