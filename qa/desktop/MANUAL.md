# Manual checks of the Mac app

Human checks cover physical input, Finder, macOS prompts and
apps, and a signed release. Do them before a release, on a Mac with Apple silicon,
in a standard user account that has no Lunar data of value: they use the real
profile, `~/Library/Application Support/Lunar/profiles/default`. Make a
[backup](../../docs/MACOS_RELEASE.md#back-up-the-data) first if there is one.
Items 7 and 12 use provider accounts. The other checks use disposable data and
take about 30 minutes.

Note for each item the Mac, macOS version, build (version and commit in the
sidebar), who did it, when, and pass or fail with what was seen. A failure is a
bug card with those notes and the steps. Do not record personal paths, account
names or tokens.

Build the app with `make app`, or for items 7 and 8 use the signed release.

1. **Finder launch.** Quit any Lunar, then open `Lunar.app` from Applications by a
   double click in Finder, and again from the Dock. Settings > Runtimes finds the
   agent CLIs and tmux installed with Homebrew and in `~/.local/bin`, although
   Finder gives the app no shell `PATH`. Start a conversation; the agent starts in
   the chosen folder. Close the window (⌘W), click the Dock icon: the same window
   comes back with its route and unsent text.
2. **Real folder panel.** Settings > Targets > Add folder…. The panel is attached to
   the window and has the keyboard: type ⌘⇧G and a path, press Return, then
   Choose. Then open it again and press Escape: nothing is added. Pick a Finder
   alias of a folder: the folder itself is added, once. Use the mouse for Choose
   once.
3. **Protected folders after relaunch.** Add `~/Documents` or a folder in it, and
   one on the Desktop. macOS may ask whether Lunar may access it: allow. Start a
   conversation there. Quit (⌘Q), open the app again: the folders are still
   available, a new conversation starts there, and macOS does not ask again for
   the same build. Then refuse access for another folder (System Settings > Privacy
   & Security > Files and Folders), and check that Lunar says the folder cannot be
   opened.
4. **The system's apps for links.** In a card's description put links to an
   absolute `.md` file, a `.sh` script and a folder in a registered folder, and a
   web and a `mailto:` link. Click each in card details: the `.md` opens in its
   default app, the script in the default text editor without running, the folder
   is selected in Finder, the web link opens in the default browser, the mail link
   in the default mail app. Repeat the file link from an agent's message in a
   conversation.
5. **Input methods and the keyboard.** With Japanese (Kana) or Chinese (Pinyin)
   input, type in New card, the launcher prompt, the conversation's message box and
   a project name. Return while a word is being composed chooses it and sends or
   creates nothing; Escape while composing does not close the dialog. Type an
   accent with a dead key (⌥E, E) and an emoji from the Character Viewer (fn E or
   ⌃⌘Space). Undo and Redo (⌘Z, ⇧⌘Z), Cut, Copy and Paste from the Edit menu and
   the keyboard. Drag a card and a project with the trackpad or mouse; click outside
   a modal.
6. **Notifications.** In Settings > Notifications turn on "Notify me when an
   agent needs input" and allow the macOS prompt. Turn on "Notify me when an
   agent finishes". Start an agent, close the window, and let it finish its
   turn. An "Agent finished" banner names the card.
   Click it: the window shows that conversation. Quit Lunar with a banner still in
   Notification Center, then click the banner: Lunar opens on that conversation.
   With the window in front, a finish shows no banner. Turn notifications off for
   Lunar in System Settings: Lunar's section says macOS hasn't allowed them.
7. **Sign-in.** For a runtime that is signed out, Settings > Runtimes > Sign in and
   Open sign-in: the provider's page opens in the default browser, not in Lunar's
   window, and returning from it, or entering the code, makes the runtime Ready.
   Uses a real account: only when someone chooses to.
8. **Signed upgrade.** With release N installed and used (a project, unsent New card
   text, a registered protected folder, notifications on), quit, then install
   release N+1 as [Replace the app and keep the
   board](../../docs/MACOS_RELEASE.md#replace-the-app-and-keep-the-board) says. It
   opens without Gatekeeper's question about the developer, shows the new version,
   the board, the unsent text, the folders without a new access question, and
   notifications still on without a new question. Do the checks on [another
   Mac](../../docs/MACOS_RELEASE.md#check-it-on-another-mac) as well.
9. **Profiles.** Hover the round badge at the top right: "<name> profile". Click
   it, and use it with VoiceOver and with Full Keyboard Access (Tab, Space). In
   "Create new profile..." type a name with an input method: Return and Escape
   that end a composition neither create nor close. Switch with the mouse. With
   notifications on for two profiles, let an agent of the one not shown finish:
   the banner names its profile; click it, also after quitting Lunar, and the
   window shows that profile's conversation. Quit, open Lunar again from the Dock:
   it shows the profile last chosen.

10. **Profile transfers in the real folder panel.** Use disposable boards and
    repositories only. In Settings > Profiles, import a stopped CLI board from
    a scratch folder under Documents. Use ⌘⇧G, Return and Choose. Check the
    permission mode and paths on the review screen before importing. Open the
    chooser again, cancel with Escape, and verify that no profile is added.
    Export the imported idle board to a scratch folder on Desktop, this time
    choosing it with the mouse. Cancel once and verify there is no new folder,
    then confirm and check the reported path in Finder. If macOS asks about
    Documents or Desktop access, test Allow and Deny with separate scratch
    paths and verify refusal leaves the source and destination intact. With
    access allowed, quit and reopen the same app build. Check the selected
    profile, availability of its registered protected folder and the ability
    to export again. Cancel deleting an inactive scratch profile once, then
    confirm and relaunch. Its source folder, registered repository and export
    should still open and the deleted profile should stay gone. Automation
    answers the panel programmatically. Record real keyboard, mouse, system
    permission and relaunch results on the QA card after a human run.

11. **Packaged SSH targets.** Use a disposable Linux host with an isolated SSH
    config and a throwaway identity. Launch the signed build from Finder. In a
    card's launcher, use the real folder panel to add a local folder, then add
    the SSH alias and an existing Linux folder. Use Tab to complete the alias.
    Check that both folders appear in the picker and switch between them using
    the keyboard. Open a file link from the remote conversation and confirm the
    read-only viewer stays in Lunar. Close the window with ⌘W during a turn,
    click its macOS notification and check that it restores the originating
    profile and conversation. Repeat after quitting the app. With two profiles
    on the same alias, check that the banner identifies the correct profile.
12. **Remote provider authentication.** With separately authorized disposable
    credentials, use Settings → Targets to choose the machine and its signed-out
    runtime. Confirm that the provider page opens in the default browser. Follow
    that provider's browser callback, one-time code or terminal instructions as
    applicable, and verify that the remote runtime reaches Ready. Keep provider
    pages, credentials and returned codes out of the test record. The automated
    journey uses a fixture CLI and a substitute for the system URL opener.
13. **Remote WAV download.** Use the disposable Linux target from item 11 and a
    fresh standard Mac test account so Lunar can prompt for Downloads access.
    Put a valid WAV in the remote folder, large enough for transfer progress to
    be visible, and have the fixture conversation include a Markdown link to it.
    Click the link, verify the Remote file dialog shows the Linux path and file
    size, then click Download. If macOS asks for access to Downloads, choose
    Allow and record the prompt and the app it names. Check that the progress
    indicator advances, the dialog reports where it saved the WAV, and
    Download becomes Open. Click Open and verify Finder selects the saved WAV.
    Confirm the WAV has its original name and size, and play it. Link to a PDF
    outside the remote folder, download it, and click Open. Verify that the PDF
    opens in its default app. With Downloads access denied for Lunar, retry and
    verify that the dialog reports the permission problem and no new file
    appears in Downloads.
    Record whether the OS showed a prompt and which permission choices were
    exercised. Remove the test WAV and PDF from Downloads when done.

## Results

Record the quiet suite, interactive suite, both hardened jobs and these items
on the release or verification card.
