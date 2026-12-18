#!/usr/bin/env bash
# Upgrade lux in place behind the systemd unit that already runs it.
#
# It changes one thing: the lux binary the unit runs (and ~/.local/bin/lux
# when that is a separate copy, not a link to it). The unit file, its
# settings and any symlinks are left as they are. It stops at the first
# thing that does not look the way it expects, and asks before it replaces
# the binary and before it restarts the service (unless --yes).
#
#  1. Find the unit: the service, system or user, whose ExecStart runs
#     `lux ... publish` and that is running. Units that are not running are
#     named and ignored. Two running publishers stop the script.
#  2. Find the binary: the absolute path named `lux` in that ExecStart, also
#     when a shell wraps it (bash -c '...'). Symlinks are followed to the
#     real file, which must be named lux, be an executable, and answer
#     `lux publish --help`. The running process must be that same path.
#     It never writes a file that is not named lux.
#  3. Build this checkout (go vet, go test, go build) into a temp dir, and
#     check that the new binary accepts every flag the unit passes.
#     --dry-run stops here and prints what steps 4-7 would do.
#  4. Back up the current binary to <path>.prev-<timestamp>.
#  5. Swap: copy the new binary into the same folder, then rename it over
#     the old one. The rename is atomic, and the running service keeps the
#     old file open until it restarts.
#  6. Restart the unit (with sudo for a system unit).
#  7. Check it after its restart delay: active, not restarting, running the
#     new file byte for byte, and logging `published`. If any check fails,
#     the backup goes back and the unit restarts on it.
#
# Usage: scripts/upgrade.sh [--dry-run] [--yes] [--no-restart] [--skip-tests]
#                           [--unit [system:|user:]NAME] [--binary PATH]
#   --dry-run     find, build and check; change nothing
#   --yes         do not ask before replacing and restarting
#   --no-restart  replace the binary; leave the service on the old one
#   --skip-tests  skip go test (go vet still runs)
#   --unit NAME   the unit to upgrade; system:NAME or user:NAME picks a scope
#   --binary PATH install this lux instead of building one (no Go needed)
#
# Usage: scripts/upgrade.sh --find | --list
#   --find        print the unit that runs lux publish as "system NAME" or
#                 "user NAME": the running one, or the only one there is.
#                 Exits 1, saying why, when there is none or no single one.
#   --list        print every unit that runs lux publish, one per line:
#                 "SCOPE NAME ACTIVE-STATE ENABLED-STATE"; nothing when none.
#   Both change nothing and write their messages to stderr. The Makefile
#   uses them so that it and this script always agree on the unit.
#
# LUX_UPGRADE_WAIT=SECONDS sets how long to watch the unit after the restart
# (default: the unit's RestartSec plus 10).

set -euo pipefail
umask 022

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
dry=0 yes=0 restart=1 tests=1 unit_arg="" prebuilt="" mode=upgrade
while [ $# -gt 0 ]; do
	case "$1" in
	--dry-run) dry=1 ;;
	--yes) yes=1 ;;
	--no-restart) restart=0 ;;
	--skip-tests) tests=0 ;;
	--unit) unit_arg="${2:?--unit needs a name}"; shift ;;
	--binary) prebuilt="${2:?--binary needs a path}"; shift ;;
	--find) mode=find ;;
	--list) mode=list ;;
	-h | --help) sed -n '2,/^$/p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
	*) echo "upgrade: unknown argument $1 (see --help)" >&2; exit 2 ;;
	esac
	shift
done

# --- Helpers -----------------------------------------------------------------

step=0
section() { step=$((step + 1)); printf '\n== %d. %s\n' "$step" "$*"; }
say() { printf '   %s\n' "$*"; }
warn() { printf '   WARNING: %s\n' "$*"; }
die() { printf '\nupgrade: STOPPED: %s\n' "$*" >&2; exit 1; }

# confirm QUESTION: go on only on "y". --yes answers for you.
confirm() {
	if [ "$yes" = 1 ]; then say "$1 yes (--yes)"; return 0; fi
	{ : </dev/tty; } 2>/dev/null || die "no terminal to ask \"$1\": run this in a terminal, or pass --yes"
	local a
	printf '   %s [y/N] ' "$1" >/dev/tty
	read -r a </dev/tty || a=""
	case "$a" in y | Y | yes) ;; *) die "you answered \"$a\"; nothing after this point was done" ;; esac
}

sha() { sha256sum -- "$1" | cut -c1-16; }
is_elf() { [ "$(head -c4 -- "$1" | od -An -tx1 | tr -d ' \n')" = 7f454c46 ]; }
hide() { sed -E 's/(--password[= ])[^ ]+/\1(hidden)/g'; }

command -v systemctl >/dev/null || die "no systemctl here: this script is for the server that runs lux publish"

sctl() {
	local s="$1"; shift
	if [ "$s" = user ]; then systemctl --user "$@"; else systemctl "$@"; fi
}
prop() { sctl "$1" show -p "$3" --value "$2"; }

# Everything the EXIT trap needs to clean up or tell you.
work="" stray=() hint="" done_ok=0
cleanup() {
	local f
	for f in "${stray[@]}"; do [ -e "$f" ] && rm -f -- "$f"; done
	[ -n "$work" ] && rm -rf -- "$work"
	if [ -n "$hint" ] && [ "$done_ok" != 1 ]; then printf '\n%s\n' "$hint" >&2; fi
}
trap cleanup EXIT

# --find and --list answer on stdout; everything else they say goes to stderr.
if [ "$mode" != upgrade ]; then exec 3>&1 1>&2; fi
[ "$dry" = 1 ] && [ "$mode" = upgrade ] && printf 'DRY RUN: this finds, builds and checks; it changes nothing.\n'

# --- 1. Find the unit ----------------------------------------------------------

want_scope="" want_name=""
if [ -n "$unit_arg" ]; then
	case "$unit_arg" in
	system:* | user:*) want_scope="${unit_arg%%:*}"; want_name="${unit_arg#*:}" ;;
	*) want_name="$unit_arg" ;;
	esac
	case "$want_name" in *.service) ;; *) want_name="$want_name.service" ;; esac
fi

section "Find the unit that runs lux publish"
cands=()
declare -A ustate=() uen=()
add_cand() { cands+=("$1 $2"); ustate["$1 $2"]="$3"; uen["$1 $2"]="$4"; }
for s in system user; do
	if ! list="$(sctl "$s" list-unit-files --type=service --no-legend 2>/dev/null)"; then
		warn "cannot reach the $s service manager from here, so $s units are not checked"
		if [ "$s" = user ]; then
			# Say at least which user unit files on disk run lux publish.
			for f in "$HOME"/.config/systemd/user/*.service; do
				[ -f "$f" ] && grep -Eq 'lux[^ ]* +publish' "$f" || continue
				n="$(basename "$f")" en="disabled"
				ls "$HOME"/.config/systemd/user/*.wants/"$n" >/dev/null 2>&1 && en="enabled"
				say "user unit file $f runs lux publish ($en; running or not is unknown)"
				[ "$en" = enabled ] && warn "it is enabled: it starts at login/boot as a second publisher"
				add_cand user "$n" unknown "$en"
			done
		fi
		continue
	fi
	mapfile -t names < <(awk '$1 != "" && $1 !~ /@\.service$/ {print $1}' <<<"$list")
	[ "${#names[@]}" -gt 0 ] || continue
	while read -r id; do
		[ -n "$id" ] || continue
		add_cand "$s" "$id" "$(prop "$s" "$id" ActiveState)" "$(sctl "$s" is-enabled "$id" 2>/dev/null || true)"
	done < <(sctl "$s" show -p Id -p ExecStart "${names[@]}" 2>/dev/null | awk '
		/^Id=/ { id = substr($0, 4) }
		/^ExecStart=/ && /argv\[\]=[^;]*lux[^;]* publish/ { hit = 1 }
		/^$/ { if (hit) print id; id = ""; hit = 0 }
		END { if (hit) print id }')
done

if [ "$mode" = list ]; then
	for c in "${cands[@]}"; do printf '%s %s %s\n' "$c" "${ustate[$c]:-unknown}" "${uen[$c]:-unknown}" >&3; done
	exit 0
fi
[ "${#cands[@]}" -gt 0 ] || die "no unit runs lux publish here. For a new install: make -C \"$repo/go\" install-service"

active=() pick=()
for c in "${cands[@]}"; do
	read -r s n <<<"$c"
	st="${ustate[$c]}" en="${uen[$c]}"
	say "found $s unit $n: $st, ${en:-enabled state unknown}"
	[ "$st" = active ] && active+=("$c")
	if [ -n "$want_name" ] && [ "$n" = "$want_name" ] && { [ -z "$want_scope" ] || [ "$s" = "$want_scope" ]; }; then
		pick+=("$c")
	fi
done
[ "${#active[@]}" -le 1 ] || die "${#active[@]} lux publish units are running: two publishers on one broker. Stop one first."
if [ "$mode" = find ]; then
	if [ "${#active[@]}" -eq 1 ]; then chosen="${active[0]}"
	elif [ "${#active[@]}" -eq 0 ] && [ "${#cands[@]}" -eq 1 ]; then chosen="${cands[0]}"
	else die "${#cands[@]} units run lux publish and none is running: there is no single one to pick"
	fi
	printf '%s\n' "$chosen" >&3
	exit 0
fi
if [ -n "$want_name" ]; then
	[ "${#pick[@]}" -eq 1 ] || die "--unit $unit_arg matches ${#pick[@]} of the units above; use system:NAME or user:NAME"
	chosen="${pick[0]}"
else
	[ "${#active[@]}" -eq 1 ] || die "none of them is running; this script only upgrades a running service (pick one with --unit after starting it)"
	chosen="${active[0]}"
fi
read -r scope unit <<<"$chosen"
[ "$(prop "$scope" "$unit" ActiveState)" = active ] || die "$unit is not running; this script only upgrades a running service"
for c in "${cands[@]}"; do
	[ "$c" = "$chosen" ] && continue
	read -r s n <<<"$c"
	en="$(sctl "$s" is-enabled "$n" 2>/dev/null || true)"
	case "$en" in
	enabled* | static | linked* | alias | indirect) warn "$s unit $n is $en: it may start as a second publisher; this script leaves it alone" ;;
	*) say "leaving $s unit $n alone (not running, ${en:-not enabled})" ;;
	esac
done
say "upgrading: $scope unit $unit"
p() { prop "$scope" "$unit" "$1"; }

if [ "$scope" = user ]; then
	ctl=(systemctl --user) jc=(journalctl --user)
elif [ "$(id -u)" = 0 ]; then
	ctl=(systemctl) jc=(journalctl)
else
	ctl=(sudo systemctl) jc=(journalctl)
fi
restart_cmd="${ctl[*]} restart $unit"

# --- 2. Find the binary and the settings ------------------------------------

section "Find the lux binary $unit runs"
exec_line="$(p ExecStart | grep -m1 -E 'argv\[\]=[^;]*lux[^;]* publish' || true)"
argv="$(sed -n 's/.*argv\[\]=\([^;]*\);.*/\1/p' <<<"$exec_line")"
[ -n "$argv" ] || die "cannot read the command from $unit's ExecStart"
say "command: $(hide <<<"$argv")"

read -r -a words <<<"$argv"
lux_path=""
for ((i = 0; i < ${#words[@]}; i++)); do
	w="${words[$i]}"; w="${w#[\'\"]}"; w="${w%[\'\"]}"
	[ "$(basename -- "$w")" = lux ] || continue
	rest=" ${words[*]:i+1} "
	[[ "$rest" == *" publish "* ]] || continue
	lux_path="$w"; break
done
[ -n "$lux_path" ] || die "no word named lux followed by 'publish' in that command"
case "$lux_path" in /*) ;; *) die "the lux in the command is not an absolute path: $lux_path" ;; esac
[ "$(basename -- "${words[0]}")" = lux ] || say "lux runs inside a wrapper (${words[0]}); the wrapper is not touched"

target="$(readlink -f -- "$lux_path")" || die "cannot resolve $lux_path"
if [ "$target" != "$lux_path" ]; then say "$lux_path is a link to $target; the link stays, the file behind it is replaced"; fi
[ "$(basename -- "$target")" = lux ] || die "$lux_path resolves to $target, which is not named lux"
[ -f "$target" ] && [ ! -L "$target" ] || die "$target is not a regular file"
[ -x "$target" ] || die "$target is not executable"
is_elf "$target" || die "$target is not a compiled program (no ELF header)"
old_help="$("$target" publish --help 2>&1 || true)"
grep -q -- '--broker' <<<"$old_help" || die "$target does not answer 'publish --help' the way lux does"
say "binary: $target (sha256 $(sha "$target"), $(stat -c '%y' "$target" | cut -d. -f1))"

pid="$(p MainPID)"
if [ "$pid" -gt 0 ] && [ -r "/proc/$pid/cmdline" ]; then
	argv0=""
	IFS= read -r -d '' argv0 <"/proc/$pid/cmdline" || true
	exe="$(readlink "/proc/$pid/exe" 2>/dev/null || echo "unreadable")"
	if [ "$(basename -- "$argv0")" = lux ]; then
		[ "$(readlink -f -- "$argv0")" = "$target" ] || die "the running process ($pid) was started as $argv0, not $lux_path"
		say "running: pid $pid, started as $argv0"
		case "$exe" in *" (deleted)") say "note: pid $pid runs a lux file that has since been replaced on disk ($exe)" ;; esac
	else
		say "running: pid $pid is $(basename -- "$argv0") (the wrapper)"
	fi
else
	warn "cannot see the unit's main process; the check that it runs $lux_path is skipped"
fi

# The settings: Environment=, then EnvironmentFile= files, then the flags on
# the command line, which win as they do in lux. ${VAR} in a flag is
# resolved from the files, the way the unit's shell or systemd resolves it.
declare -A fenv=()
while IFS= read -r kv; do
	[[ "$kv" == *=* ]] && fenv["${kv%%=*}"]="${kv#*=}"
done < <(p Environment | tr ' ' '\n')
mapfile -t env_files < <(p EnvironmentFiles | sed 's/ (ignore_errors=[a-z]*)//g' | tr ' ' '\n' | sed '/^$/d')
for f in "${env_files[@]}"; do
	f="${f#-}"
	if [ ! -r "$f" ]; then warn "cannot read $f; settings from it are not shown"; continue; fi
	say "settings file: $f"
	while IFS= read -r line || [ -n "$line" ]; do
		line="${line#export }"
		[[ "$line" =~ ^([A-Za-z_][A-Za-z0-9_]*)=(.*)$ ]] || continue
		v="${BASH_REMATCH[2]}"; v="${v%\"}"; v="${v#\"}"; v="${v%\'}"; v="${v#\'}"
		fenv["${BASH_REMATCH[1]}"]="$v"
	done <"$f"
done
resolve() {
	if [[ "$1" =~ ^\$\{?([A-Za-z_][A-Za-z0-9_]*)\}?$ ]]; then printf '%s' "${fenv[${BASH_REMATCH[1]}]:-}"; else printf '%s' "$1"; fi
}
flagval() {
	local i w
	for ((i = 0; i < ${#words[@]}; i++)); do
		w="${words[$i]}"
		case "$w" in
		"--$1="*) resolve "${w#*=}"; return ;;
		"--$1") resolve "${words[$((i + 1))]:-}"; return ;;
		esac
	done
}
host="$(flagval host)"; [ -n "$host" ] || host="${fenv[LUX_HOST]:-}"
port="$(flagval port)"; [ -n "$port" ] || port="${fenv[LUX_PORT]:-}"
broker="$(flagval broker)"; [ -n "$broker" ] || broker="${fenv[LUX_BROKER]:-}"
prefix="$(flagval prefix)"; [ -n "$prefix" ] || prefix="${fenv[LUX_PREFIX]:-lux (the default)}"
say "dongle: ${host:-?}:${port:-8000}  broker: ${broker:-?}  topic prefix: $prefix"
mapfile -t flags_used < <(grep -oE -- '--[a-z][a-z-]+' <<<"$argv" | sort -u)
say "flags the unit passes: ${flags_used[*]:-none}"

plugin="$HOME/.local/bin/lux" plugin_target=""
if [ -e "$plugin" ] || [ -L "$plugin" ]; then
	if [ "$(readlink -f -- "$plugin")" = "$target" ]; then
		say "$plugin is the same file (a link to it); nothing extra to replace"
	elif [ -f "$plugin" ] && [ ! -L "$plugin" ] && is_elf "$plugin"; then
		plugin_target="$plugin"
		say "$plugin is a separate copy; it is replaced and backed up too"
	else
		warn "$plugin is neither $target nor a plain lux binary; it is left alone"
	fi
else
	say "no $plugin; nothing extra to replace"
fi

wsudo=()
[ -w "$(dirname "$target")" ] || { wsudo=(sudo); warn "$(dirname "$target") is not writable by you: the swap uses sudo"; }

# --- 3. Build and check --------------------------------------------------------

section "Build and check the new lux"
work="$(mktemp -d "${TMPDIR:-/tmp}/lux-upgrade.XXXXXX")"
if [ -n "$prebuilt" ]; then
	is_elf "$prebuilt" || die "$prebuilt is not a compiled program"
	cp -- "$prebuilt" "$work/lux"
	version="prebuilt $prebuilt"
else
	command -v go >/dev/null || die "no go here: build lux elsewhere and pass --binary PATH"
	version="$(git -C "$repo" describe --tags --always --dirty 2>/dev/null || echo dev)"
	[ -z "$(git -C "$repo" status --porcelain --untracked-files=no 2>/dev/null)" ] ||
		warn "the checkout has uncommitted changes; the build includes them"
	say "go vet ./..."
	(cd "$repo/go" && go vet ./...) || die "go vet failed"
	if [ "$tests" = 1 ]; then
		say "go test ./..."
		(cd "$repo/go" && CGO_ENABLED=0 go test ./... -count=1 >"$work/test.log" 2>&1) ||
			{ tail -40 "$work/test.log"; die "tests failed"; }
	else
		say "go test skipped (--skip-tests)"
	fi
	say "go build $version"
	(cd "$repo/go" && CGO_ENABLED=0 go build -ldflags "-s -w -X github.com/jefflaplante/lux/cmd.Version=$version" -o "$work/lux" .) ||
		die "go build failed"
fi
chmod 755 "$work/lux"
is_elf "$work/lux" || die "the build is not a compiled program"
"$work/lux" conduit manifest >/dev/null 2>&1 || die "the new lux does not answer 'conduit manifest'"
new_help="$("$work/lux" publish --help 2>&1)" || die "the new lux does not answer 'publish --help'"
for f in "${flags_used[@]}"; do
	grep -qE -- "(^|[ ,])$f( |=|$)" <<<"$new_help" || die "the new lux does not accept $f, which $unit passes"
done
say "new: sha256 $(sha "$work/lux"); answers its manifest; accepts all ${#flags_used[@]} flags the unit passes"
if cmp -s "$work/lux" "$target"; then
	say "$target is already this exact build; nothing to do."
	[ "$restart" = 1 ] && case "${exe:-}" in *" (deleted)") say "The service runs an older file, though: $restart_cmd" ;; esac
	exit 0
fi

rsec="$(p RestartUSec)"
rs=10
[[ "$rsec" =~ ^([0-9]+)s$ ]] && rs="${BASH_REMATCH[1]}"
wait_s="${LUX_UPGRADE_WAIT:-$((rs + 10))}"
ts="$(date +%Y%m%d-%H%M%S)"
backup="$target.prev-$ts"
plugin_backup="${plugin_target:+$plugin_target.prev-$ts}"

if [ "$dry" = 1 ]; then
	section "What a real run does next (dry run: not done)"
	say "back up:  cp -p $target $backup"
	[ -n "$plugin_target" ] && say "back up:  cp -p $plugin_target $plugin_backup"
	say "ask, then swap: install the build as $(dirname "$target")/.lux.upgrade.<pid>, mv it over $target"
	[ -n "$plugin_target" ] && say "          and the same for $plugin_target"
	if [ "$restart" = 1 ]; then
		say "ask, then: $restart_cmd"
		say "watch ${wait_s}s (restart delay $rsec + 10); check it is active, keeps one pid, runs the new file, logs 'published'"
		say "if a check fails: put $backup back and $restart_cmd"
	else
		say "no restart (--no-restart): the service runs the old binary until: $restart_cmd"
	fi
	say "not touched: the unit file, its settings files, $lux_path (the link), other units"
	exit 0
fi

# --- 4. Back up ----------------------------------------------------------------

section "Back up the current binary"
backup_one() { # backup_one FILE BACKUP
	[ ! -e "$2" ] || die "$2 already exists; not overwriting it"
	"${wsudo[@]}" cp -p -- "$1" "$2"
	cmp -s "$1" "$2" || die "the backup $2 does not match $1"
	say "$1 -> $2 (sha256 $(sha "$2"))"
}
backup_one "$target" "$backup"
[ -n "$plugin_target" ] && backup_one "$plugin_target" "$plugin_backup"

# --- 5. Swap -------------------------------------------------------------------

section "Replace the binary"
say "the service keeps running the old file until it restarts"
confirm "Replace $target with the new build?"
swap_in() { # swap_in SRC DEST: copy beside DEST, then rename over it
	local tmp mode=755
	tmp="$(dirname "$2")/.lux.upgrade.$$"
	stray+=("$tmp")
	[ -e "$2" ] && mode="$(stat -c %a -- "$2")" # keep the file's own mode
	"${wsudo[@]}" install -m "$mode" -- "$1" "$tmp"
	"${wsudo[@]}" mv -f -- "$tmp" "$2"
	cmp -s "$1" "$2" || die "after the swap $2 does not match $1"
}
hint="The old binary is kept. To put it back by hand:
  cp -p '$backup' '$target.restore' && mv -f '$target.restore' '$target'${plugin_target:+
  cp -p '$plugin_backup' '$plugin_target.restore' && mv -f '$plugin_target.restore' '$plugin_target'}
  $restart_cmd"
swap_in "$work/lux" "$target"
say "replaced $target (sha256 $(sha "$target"))"
[ "$target" != "$lux_path" ] && say "link unchanged: $lux_path -> $(readlink "$lux_path")"
if [ -n "$plugin_target" ]; then swap_in "$work/lux" "$plugin_target"; say "replaced $plugin_target"; fi

if [ "$restart" = 0 ]; then
	done_ok=1
	printf '\nNot restarted (--no-restart): %s runs the old lux until: %s\n\n%s\n' "$unit" "$restart_cmd" "$hint"
	exit 0
fi

# --- 6. Restart ----------------------------------------------------------------

section "Restart $unit"
inv0="$(p InvocationID)"
say "lux publish stops for a few seconds; retained MQTT values stay on the broker"
confirm "Run: $restart_cmd ?"
since="$(date '+%Y-%m-%d %H:%M:%S')"

rollback() {
	printf '\n   FAILED: %s\n' "$1"
	say "putting the old binary back"
	swap_in "$backup" "$target"
	[ -n "$plugin_target" ] && swap_in "$plugin_backup" "$plugin_target"
	"${ctl[@]}" restart "$unit" || true
	sleep "$wait_s"
	say "$unit is now $(p ActiveState)/$(p SubState) on the old binary (sha256 $(sha "$target"))"
	"${jc[@]}" -u "$unit" --since "$since" -n 30 --no-pager -o short 2>&1 | hide || true
	hint=""
	die "the upgrade was rolled back: $1"
}

"${ctl[@]}" restart "$unit" || rollback "$restart_cmd failed"

# --- 7. Check ------------------------------------------------------------------

section "Check $unit"
sleep 3
pid1="$(p MainPID)" nr1="$(p NRestarts)"
say "watching for ${wait_s}s (its restart delay is $rsec) ..."
sleep "$wait_s"
fails=()
st="$(p ActiveState)/$(p SubState)" pid2="$(p MainPID)" nr2="$(p NRestarts)"
[ "$(p InvocationID)" != "$inv0" ] || fails+=("the unit did not restart")
[ "$st" = active/running ] || fails+=("the unit is $st")
{ [ "$pid2" != 0 ] && [ "$pid1" = "$pid2" ]; } || fails+=("its main process changed ($pid1 -> $pid2): it is restarting")
[ "$nr1" = "$nr2" ] || fails+=("systemd restarted it $((nr2 - nr1)) times")
say "state $st, pid $pid2, automatic restarts $nr1 -> $nr2"

lpid="$pid2"
if [ "$pid2" != 0 ] && [ "$(basename -- "$(readlink "/proc/$pid2/exe" 2>/dev/null)")" != lux ]; then
	lpid="$(pgrep -P "$pid2" -x lux | head -1 || true)"
fi
if [ -n "$lpid" ] && [ -r "/proc/$lpid/exe" ]; then
	exe="$(readlink "/proc/$lpid/exe")"
	if cmp -s "/proc/$lpid/exe" "$work/lux"; then
		say "pid $lpid runs $exe, byte for byte the new build"
	else
		fails+=("pid $lpid runs $exe, which is not the new build")
	fi
else
	fails+=("cannot find or read the running lux process")
fi

if [[ " ${flags_used[*]} " == *" --quiet "* ]] || [ "${fenv[LUX_QUIET]:-}" = true ]; then
	say "the unit runs lux quietly; the log check for 'published' is skipped"
else
	log="$("${jc[@]}" -u "$unit" --since "$since" -o cat --no-pager 2>&1 || true)"
	np="$(grep -c 'published' <<<"$log" || true)"
	ne="$(grep -ciE 'error|panic|fatal' <<<"$log" || true)"
	say "log since the restart: $np 'published' lines, $ne error lines"
	[ "$np" -gt 0 ] || fails+=("no 'published' lines in its log since the restart")
	grep -qiE 'panic|fatal' <<<"$log" && fails+=("its log has a panic or fatal error")
fi

[ "${#fails[@]}" -eq 0 ] || rollback "$(printf '%s; ' "${fails[@]}")"

done_ok=1
section "Done"
say "$unit runs lux $version"
say "last lines of its log:"
"${jc[@]}" -u "$unit" -n 3 --no-pager -o short 2>&1 | hide | sed 's/^/     /' || true
printf '\n%s\n' "$hint"

cat <<EOF

The Conduit plugin entry for conduit.json (plugins.entries), with the
service's dongle. The gateway runs $plugin for each call, so a new binary
is used at once; restart the gateway only after adding the entry or when
lux's tools or tiles change.

{
  "name": "lux",
  "path": "~/.local/bin/lux",
  "env": {"LUX_HOST": "${host:-SET-ME}"${port:+, \"LUX_PORT\": \"$port\"}},
  "tiles": ["now", "today", "schedules"],
  "page": "Energy",
  "tick": {"tool": "sample", "every_seconds": 60},
  "timeout_seconds": 30
}
EOF
