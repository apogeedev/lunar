package deploy

// installRoot is where relays are installed, under the remote home directory.
// Each build has a directory of its own in it, named by version and SHA-256,
// and is never written to once it is there:
//
//	~/.local/share/lunar-relay/        0700
//	  <version>-<sha256>/              0700
//	    lunar-relay                    0500  the relay
//	    .staging-<random>              a transfer in progress
//	    .lock/                         held by the installer at work
const installRoot = ".local/share/lunar-relay"

const programName = "lunar-relay"

// The scripts run in the remote /bin/sh through openssh.Client.OpenScript, which
// sets $n to a random word and does not allow single quotes, backslashes or
// exclamation marks. They read the build's directory name and SHA-256 from
// stdin, and answer in lines of a word and its text. They need only what every
// Linux has, busybox included: no sudo, network or package.
const scriptCommon = `unset CDPATH; LC_ALL=C; export LC_ALL; umask 077; ` +
	`p() { printf %s "$*"; echo; }; ` +
	// bye cleans up, before the last answer: ssh may be ended upon that.
	`bye() { :; }; fail() { bye; p fail "$@"; exit 0; }; ` +
	`IFS= read -r v || exit 97; IFS= read -r s || exit 97; ` +
	`b=$HOME/` + installRoot + `; d=$b/$v; f=$d/` + programName + `; ` +
	// A directory of the user's that nobody else can use. A set-group-ID bit
	// inherited from the parent directory does no harm.
	`safe() { if [ -L "$1" ]; then return 1; fi; [ -d "$1" ] && [ -O "$1" ] || return 1; ` +
	`case $(ls -ld "$1") in drwx--[-S]---*) return 0;; esac; return 1; }; ` +
	`sum() { if command -v sha256sum >/dev/null 2>&1; then sha256sum <"$1"; else shasum -a 256 <"$1"; fi; }; ` +
	`good() { if [ -L "$f" ]; then return 1; fi; [ -f "$f" ] && [ -x "$f" ] || return 1; ` +
	`case $(sum "$f" 2>/dev/null) in "$s "*) return 0;; esac; return 1; }; ` +
	`command -v sha256sum >/dev/null 2>&1 || command -v shasum >/dev/null 2>&1 || fail tool sha256sum; `

// checkScript only reads. It answers "present", "absent" or "fail".
const checkScript = scriptCommon +
	`for x in "$b" "$d"; do if [ -e "$x" ] || [ -L "$x" ]; then safe "$x" || fail unsafe "$x"; fi; done; ` +
	`if good; then p present; else p absent; fi`

// installScript answers "present" when the build is installed already, and
// otherwise "send gzip" or "send raw", upon which it takes the relay from the
// rest of stdin and answers "installed" or "fail". Before that it says "wait"
// each second that another installer of the same build is at work.
//
// What makes a build appear whole or not at all is that it is staged under a
// name of its own, verified, tried, and then renamed. The lock only saves
// simultaneous installers from sending the same bytes, so to take over one
// whose holder died, or that is five minutes old, is safe even when wrong.
const installScript = scriptCommon +
	`mk() { [ -d "$1" ] || e=$(mkdir -p "$1" 2>&1) || [ -d "$1" ] || fail mkdir "$e"; safe "$1" || fail unsafe "$1"; }; ` +
	`mk "$b"; mk "$d"; ` +
	`if [ -d "$f" ]; then fail unsafe "$f"; fi; ` +
	`if good; then p present; exit 0; fi; ` +
	`l=$d/.lock; t=$d/.staging-$n; ` +
	`h=$(cat /proc/sys/kernel/random/boot_id 2>/dev/null || uname -n); me="$h $$ $n"; ` +
	`own() { [ "$(cat "$l/owner" 2>/dev/null)" = "$me" ]; }; ` +
	`bye() { rm -f "$t"; if own; then rm -rf "$l"; fi; }; trap bye EXIT; trap "exit 1" HUP INT TERM PIPE; ` +
	`i=0; until e=$(mkdir "$l" 2>&1); do ` +
	`if [ -d "$l" ]; then i=0; else i=$((i+1)); if [ $i -gt 5 ]; then fail mkdir "$e"; fi; continue; fi; ` +
	`o=$(cat "$l/owner" 2>/dev/null); old=$(find "$l" -prune -mmin +5 2>/dev/null); ` +
	`case $o in "$h "*) q=${o#"$h "}; kill -0 "${q%% *}" 2>/dev/null || old=dead;; esac; ` +
	`if [ -n "$old" ]; then mv "$l" "$d/.old-$n" 2>/dev/null; rm -rf "$d/.old-$n"; ` +
	`else p wait; sleep 1; fi; done; ` +
	`e=$( { echo "$me" >"$l/owner"; } 2>&1 ) || { rm -rf "$l"; fail write "$e"; }; ` +
	// Another installer may have finished while this one waited.
	`if good; then bye; p present; exit 0; fi; ` +
	`find "$d" -name ".staging-*" -mmin +60 -exec rm -f {} + 2>/dev/null; ` +
	`if command -v gzip >/dev/null 2>&1; then p send gzip; e=$( { gzip -dc >"$t"; } 2>&1 ) || fail write "$e"; ` +
	`else p send raw; e=$( { cat >"$t"; } 2>&1 ) || fail write "$e"; fi; ` +
	`case $(sum "$t" 2>/dev/null) in "$s "*) ;; *) fail digest;; esac; ` +
	`e=$(chmod 500 "$t" 2>&1) || fail write "$e"; ` +
	`e=$("$t" version 2>&1 </dev/null); r=$?; if [ $r -ne 0 ]; then fail run "$r" "$e"; fi; ` +
	`e=$(mv -f "$t" "$f" 2>&1) || fail write "$e"; ` +
	`if good; then bye; p installed; else fail digest; fi`
