package deploy

// installRoot is where relays are installed, under the remote home directory.
// Each build has a directory of its own in it, named by version and SHA-256,
// and is never written to once it is there:
//
//	~/.local/share/lunar-relay/        0700
//	  .lock                            names the installer at work, on any build
//	  <version>-<sha256>/              0700
//	    lunar-relay                    0500  the relay
//	    .staging-<random>              a transfer in progress
const installRoot = ".local/share/lunar-relay"

const programName = "lunar-relay"

// The scripts run in the remote /bin/sh through openssh.Client.OpenScript, which
// sets $n to a random word and does not allow single quotes, backslashes or
// exclamation marks. They read the build's directory name, its SHA-256 and for
// how many seconds an installer may hold the lock from stdin, and answer in lines of a word and its text. They need only what every
// Linux has, busybox included: no sudo, network or package.
const scriptCommon = `unset CDPATH; LC_ALL=C; export LC_ALL; umask 077; ` +
	`p() { printf %s "$*"; echo; }; ` +
	// bye cleans up, before the last answer: ssh may be ended upon that.
	`bye() { :; }; fail() { bye; p fail "$@"; exit 0; }; ` +
	`IFS= read -r v || exit 97; IFS= read -r s || exit 97; IFS= read -r m || exit 97; ` +
	`b=$HOME/` + installRoot + `; d=$b/$v; f=$d/` + programName + `; ` +
	// A directory of the user's that nobody else can use. A set-group-ID bit
	// inherited from the parent directory does no harm.
	`safe() { if [ -L "$1" ]; then return 1; fi; [ -d "$1" ] && [ -O "$1" ] || return 1; ` +
	`case $(ls -ld "$1") in drwx--[-S]---*) return 0;; esac; return 1; }; ` +
	`sum() { if command -v sha256sum >/dev/null 2>&1; then sha256sum <"$1"; else shasum -a 256 <"$1"; fi; }; ` +
	`good() { whole "$f"; }; ` +
	`whole() { if [ -L "$1" ]; then return 1; fi; [ -f "$1" ] && [ -x "$1" ] || return 1; ` +
	`case $(sum "$1" 2>/dev/null) in "$s "*) return 0;; esac; return 1; }; ` +
	`command -v sha256sum >/dev/null 2>&1 || command -v shasum >/dev/null 2>&1 || fail tool sha256sum; `

// checkScript only reads. It answers "present", "absent" or "fail".
const checkScript = scriptCommon +
	`for x in "$b" "$d"; do if [ -e "$x" ] || [ -L "$x" ]; then safe "$x" || fail unsafe "$x"; fi; done; ` +
	`if good; then p present; else p absent; fi`

// installScript answers "present" when the build is installed already, and
// otherwise "send gzip" or "send raw", upon which it takes the relay from the
// rest of stdin and answers "installed", "present" if another installer was
// first after all, or "fail". Before that it says "wait" each second that
// another installer is at work, on this build or another one. A build that is
// installed already is used without waiting for anybody.
//
// A build appears whole or not at all, and once there it is not replaced: it is
// staged under a name of its own, verified, tried, and then linked to its name,
// which fails if that is taken. Only a file that is not the build is moved away.
//
// The lock is a file that says who holds it, and is linked into place with that
// already in it. It is taken over only from a holder that is gone:
//
//   - On the same machine, since the same boot and in the same PID namespace,
//     that is a process that has ended. The start time tells a reused PID.
//   - Elsewhere, as with a shared home directory, or before a reboot, it is one
//     that has not touched the lock for five minutes. A holder does so every
//     few seconds.
//
// To take over, an installer first claims that one holder's lock, by a
// directory named after it, and looks again. So nobody removes the lock of the
// next holder on what they saw of the last.
//
// A holder cannot tell that its Lunar has vanished when the connection was not
// closed. It therefore ends its transfer, and with it itself, after $m seconds,
// by when that Lunar has given up.
const installScript = scriptCommon +
	`mk() { [ -d "$1" ] || e=$(mkdir -p "$1" 2>&1) || [ -d "$1" ] || fail mkdir "$e"; safe "$1" || fail unsafe "$1"; }; ` +
	`mk "$b"; mk "$d"; ` +
	`if [ -d "$f" ]; then fail unsafe "$f"; fi; ` +
	`if good; then p present; exit 0; fi; ` +
	`exec 3<&0; l=$b/.lock; t=$d/.staging-$n; ` +
	// The start time is field 22, and 20 after the name, which may have spaces.
	`born() { x=; IFS= read -r x 2>/dev/null <"/proc/$1/stat"; x=${x##*")" }; set -- $x; echo "${20:--}"; }; ` +
	`h=$(cat /proc/sys/kernel/random/boot_id 2>/dev/null || uname -n):$(readlink /proc/self/ns/pid 2>/dev/null); ` +
	`me="$h $$ $(born $$) $n"; ` +
	`own() { [ "$(cat "$l" 2>/dev/null)" = "$me" ]; }; ` +
	`bye() { rm -f "$t" "$t.own" "$t.pid" "$t.old"; if own; then rm -f "$l"; fi; }; ` +
	`trap bye EXIT; trap "exit 1" HUP INT TERM PIPE; ` +
	// gone tells whether the holder $o of the lock is.
	`gone() { case $o in "$h "*) set -- ${o#"$h "}; ` +
	`if kill -0 "$1" 2>/dev/null && [ "$(born "$1")" = "$2" ]; then return 1; fi; return 0;; esac; ` +
	`[ -n "$(find "$l" -prune -mmin +5 2>/dev/null)" ]; }; ` +
	`e=$( { echo "$me" >"$t.own"; } 2>&1 ) || fail write "$e"; ` +
	`i=0; until e=$(ln "$t.own" "$l" 2>&1) || own; do ` +
	`if [ -e "$l" ]; then i=0; else i=$((i+1)); if [ $i -gt 5 ]; then fail write "$e"; fi; continue; fi; ` +
	`o=$(cat "$l" 2>/dev/null); c=$b/.gone-${o##* }; ` +
	`if gone && mkdir "$c" 2>/dev/null; then ` +
	`if [ "$(cat "$l" 2>/dev/null)" = "$o" ]; then rm -f "$l"; fi; rmdir "$c"; ` +
	`else find "$c" -prune -mmin +5 -exec rmdir {} + 2>/dev/null; ` +
	// The build may be there by now, and the lock with an installer of another.
	`if good; then bye; p present; exit 0; fi; p wait; sleep 1; fi; done; ` +
	`rm -f "$t.own"; ` +
	// It ends by itself, at the latest five seconds after the lock is released,
	// and is without the connection's descriptors, which would keep that open.
	`( trap - EXIT HUP INT TERM PIPE; i=0; while sleep 5 && kill -0 $$ && own; do touch -c "$l"; i=$((i+5)); ` +
	`if [ $i -ge "$m" ]; then kill "$(cat "$t.pid")"; fi; done ) </dev/null >/dev/null 2>&1 3<&- & ` +
	// Another installer may have finished while this one waited.
	`if good; then bye; p present; exit 0; fi; ` +
	`find "$d" -name ".staging-*" -mmin +60 -exec rm -f {} + 2>/dev/null; ` +
	// run is for what may take long. It notes the process, so that the above can
	// end it. The inner script is: echo $$ >$0.pid; exec $@
	`run() { u="$"; /bin/sh -c "set -f; IFS=; echo $u$u >${u}0.pid; exec ${u}@" "$t" "$@" <&3; set -- $?; rm -f "$t.pid"; return $1; }; ` +
	`if command -v gzip >/dev/null 2>&1; then p send gzip; e=$( { run gzip -dc >"$t"; } 2>&1 ) || fail write "$e"; ` +
	`else p send raw; e=$( { run cat >"$t"; } 2>&1 ) || fail write "$e"; fi; ` +
	`case $(sum "$t" 2>/dev/null) in "$s "*) ;; *) fail digest;; esac; ` +
	`e=$(chmod 500 "$t" 2>&1) || fail write "$e"; ` +
	`e=$(run "$t" version 2>&1); r=$?; if [ $r -ne 0 ]; then fail run "$r" "$e"; fi; ` +
	`if good; then bye; p present; exit 0; fi; ` +
	`if [ -e "$f" ] || [ -L "$f" ]; then e=$(mv -f "$f" "$t.old" 2>&1) || fail write "$e"; ` +
	// Published since the look before: put it back.
	`if whole "$t.old"; then ln "$t.old" "$f" 2>/dev/null; fi; fi; ` +
	`if e=$(ln "$t" "$f" 2>&1); then a=installed; else a=present; fi; ` +
	`if good; then bye; p $a; elif [ $a = present ]; then fail write "$e"; else fail digest; fi`
