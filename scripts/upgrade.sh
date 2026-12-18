#!/usr/bin/env bash
# Upgrade lux in place on the server, keeping the service as it is.
#
# It finds the systemd unit that runs `lux publish` (a system unit or a
# user unit), reads the binary, flags and LUX_* settings it already uses,
# builds this checkout, swaps the new binary in where the unit runs it
# (and into ~/.local/bin/lux, where the Conduit plugin runs it), restarts
# the unit, and puts the old binary back if the unit does not come up.
# The unit file and its settings are not changed.
#
# Then it prints the Conduit plugins entry with the dongle address the
# service uses. It does not edit Conduit's config: that is the owner's.
#
# With no lux unit at all it says so and points at `make install-service`.
#
# Usage: scripts/upgrade.sh [--dry-run] [--no-restart] [--unit NAME] [--binary PATH]
#   --dry-run     say what would happen and change nothing
#   --no-restart  install the binary but leave the service running the old one
#   --unit NAME   the unit to upgrade, when the search finds none or several
#   --binary PATH install this lux instead of building one (no Go needed)

set -euo pipefail

repo="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
dry=0 restart=1 unit="" prebuilt=""
while [ $# -gt 0 ]; do
	case "$1" in
	--dry-run) dry=1 ;;
	--no-restart) restart=0 ;;
	--unit) unit="${2:?--unit needs a name}"; shift ;;
	--binary) prebuilt="${2:?--binary needs a path}"; shift ;;
	-h | --help) sed -n '2,21p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
	*) echo "upgrade: unknown argument $1 (see --help)" >&2; exit 2 ;;
	esac
	shift
done

say() { printf '%s\n' "$*"; }
run() {
	if [ "$dry" = 1 ]; then say "  would run: $*"; else "$@"; fi
}

command -v systemctl >/dev/null || { echo "upgrade: no systemctl here: this script is for the Linux server" >&2; exit 1; }

# --- Find the unit -----------------------------------------------------------

# A unit is "system <name>" or "user <name>". sctl runs systemctl in its scope.
sctl() {
	local scope="$1"; shift
	if [ "$scope" = user ]; then systemctl --user "$@"; else systemctl "$@"; fi
}

# runs_lux_publish SCOPE UNIT: its ExecStart runs `lux ... publish`.
runs_lux_publish() {
	sctl "$1" show -p ExecStart --value "$2" 2>/dev/null | grep -Eq 'argv\[\]=[^;]*lux[^;]* publish'
}

found=()
if [ -n "$unit" ]; then
	for scope in system user; do
		if sctl "$scope" cat "$unit" >/dev/null 2>&1; then found+=("$scope $unit"); fi
	done
else
	for scope in system user; do
		while read -r name _; do
			[ -n "$name" ] || continue
			if runs_lux_publish "$scope" "$name"; then found+=("$scope $name"); fi
		done < <(sctl "$scope" list-unit-files --type=service --no-legend 2>/dev/null)
	done
fi

if [ "${#found[@]}" -eq 0 ]; then
	say "No systemd unit runs lux publish here${unit:+ (looked for $unit)}."
	say "For a new install: make -C \"$repo/go\" install-service"
	exit 1
fi
if [ "${#found[@]}" -gt 1 ]; then
	say "More than one unit runs lux publish:"
	printf '  %s\n' "${found[@]}"
	say "Both publish to the broker. Pick one with --unit NAME, and disable the other."
	exit 1
fi
read -r scope unit <<<"${found[0]}"

# --- Read what it uses -------------------------------------------------------

exec_start="$(sctl "$scope" show -p ExecStart --value "$unit")"
bin="$(sed -n 's/.*path=\([^ ;]*\).*/\1/p' <<<"$exec_start" | head -1)"
argv="$(sed -n 's/.*argv\[\]=\([^;]*\);.*/\1/p' <<<"$exec_start" | head -1)"
[ -n "$bin" ] || { echo "upgrade: cannot read the binary from $unit's ExecStart: $exec_start" >&2; exit 1; }

# The LUX_* settings: Environment= lines, then EnvironmentFile= files,
# then the flags on the command line (which win, as they do in lux).
declare -A env=()
while read -r kv; do
	case "$kv" in LUX_*=*) env["${kv%%=*}"]="${kv#*=}" ;; esac
done < <(sctl "$scope" show -p Environment --value "$unit" | tr ' ' '\n')

env_files=()
while read -r f; do
	[ -n "$f" ] && env_files+=("$f")
done < <(sctl "$scope" show -p EnvironmentFiles --value "$unit" | sed 's/ (ignore_errors=[a-z]*)//g' | tr ' ' '\n')
for f in "${env_files[@]}"; do
	f="${f#-}"
	[ -r "$f" ] || { say "note: cannot read $f; its settings are left out of what is shown below"; continue; }
	while IFS= read -r line; do
		line="${line#export }"
		case "$line" in
		LUX_*=*)
			v="${line#*=}"; v="${v%\"}"; v="${v#\"}"; v="${v%\'}"; v="${v#\'}"
			env["${line%%=*}"]="$v" ;;
		esac
	done <"$f"
done

# Flags: --host X, --host=X and the rest map to LUX_<FLAG>.
read -r -a words <<<"$argv"
for ((i = 0; i < ${#words[@]}; i++)); do
	w="${words[$i]}"
	case "$w" in
	--*=*) k="${w%%=*}"; v="${w#*=}" ;;
	--host | --port | --broker | --prefix | --username | --password | --client-id)
		k="$w"; v="${words[$((i + 1))]:-}"; i=$((i + 1)) ;;
	*) continue ;;
	esac
	case "${k#--}" in
	username) name=LUX_MQTT_USER ;;
	password) name=LUX_MQTT_PASS ;;
	client-id) name=LUX_MQTT_CLIENT_ID ;;
	*) name="LUX_$(tr 'a-z-' 'A-Z_' <<<"${k#--}")" ;;
	esac
	env["$name"]="$v"
done

say "Unit:     $unit ($scope)"
say "Runs:     $argv"
old="$("$bin" conduit manifest 2>/dev/null | sed -n 's/.*"version":"\([^"]*\)".*/\1/p' || true)"
say "Binary:   $bin (${old:-a version from before lux conduit})"
[ "${#env_files[@]}" -gt 0 ] && say "Settings: ${env_files[*]}"
for k in $(printf '%s\n' "${!env[@]}" | sort); do
	case "$k" in *PASS*) say "  $k=(set)" ;; *) say "  $k=${env[$k]}" ;; esac
done
[ -n "${env[LUX_HOST]:-}" ] || say "note: no LUX_HOST found for the unit; it may come from a file this script could not read."

# --- Build -------------------------------------------------------------------

work="$(mktemp -d "${TMPDIR:-/tmp}/lux-upgrade.XXXXXX")"
trap 'rm -rf "$work"' EXIT
if [ -n "$prebuilt" ]; then
	cp "$prebuilt" "$work/lux"
else
	command -v go >/dev/null || { echo "upgrade: no go here: build lux elsewhere and pass --binary PATH" >&2; exit 1; }
	version="$(git -C "$repo" describe --tags --always --dirty 2>/dev/null || echo dev)"
	say "Building lux $version from $repo"
	(cd "$repo/go" && CGO_ENABLED=0 go build -ldflags "-s -w -X github.com/jefflaplante/lux/cmd.Version=$version" -o "$work/lux" .)
fi
chmod 755 "$work/lux"
"$work/lux" conduit manifest >/dev/null || { echo "upgrade: the new lux does not answer its manifest" >&2; exit 1; }

# --- Install -----------------------------------------------------------------

# put SRC DEST: swap DEST for SRC, keeping DEST.prev; sudo when DEST's
# directory is not ours.
put() {
	local src="$1" dest="$2" sudo=() dir
	dir="$(dirname "$dest")"
	while [ ! -d "$dir" ]; do dir="$(dirname "$dir")"; done
	[ -w "$dir" ] || sudo=(sudo)
	run "${sudo[@]}" mkdir -p "$(dirname "$dest")"
	if [ -e "$dest" ]; then run "${sudo[@]}" cp -p "$dest" "$dest.prev"; fi
	run "${sudo[@]}" install -m 755 "$src" "$dest.new"
	run "${sudo[@]}" mv -f "$dest.new" "$dest"
	say "Installed $dest${sudo:+ (with sudo)}"
}

put "$work/lux" "$bin"
plugin_bin="$HOME/.local/bin/lux"
if [ "$(readlink -f "$plugin_bin" 2>/dev/null || echo "$plugin_bin")" != "$(readlink -f "$bin")" ]; then
	put "$work/lux" "$plugin_bin"
fi

# --- Restart, and roll back if it does not come up ---------------------------

if [ "$restart" = 1 ]; then
	sudo_ctl=()
	[ "$scope" = system ] && [ "$(id -u)" != 0 ] && sudo_ctl=(sudo)
	ctl() { if [ "$scope" = user ]; then run systemctl --user "$@"; else run "${sudo_ctl[@]}" systemctl "$@"; fi; }
	ctl restart "$unit"
	if [ "$dry" = 0 ]; then
		sleep "${LUX_UPGRADE_WAIT:-5}"
		if ! sctl "$scope" is-active --quiet "$unit"; then
			say "$unit did not stay up with the new lux; putting the old one back."
			if [ -w "$(dirname "$bin")" ]; then mv -f "$bin.prev" "$bin"; else sudo mv -f "$bin.prev" "$bin"; fi
			ctl restart "$unit"
			if [ "$scope" = user ]; then journalctl --user -u "$unit" -n 20 --no-pager; else journalctl -u "$unit" -n 20 --no-pager || true; fi
			exit 1
		fi
		say "$unit is running the new lux. Last lines of its log:"
		if [ "$scope" = user ]; then journalctl --user -u "$unit" -n 5 --no-pager || true; else journalctl -u "$unit" -n 5 --no-pager 2>/dev/null || true; fi
	fi
else
	say "Not restarted: $unit runs the old lux until it restarts."
fi

# --- The Conduit entry -------------------------------------------------------

cat <<EOF

The Conduit plugin entry for conduit.json (plugins.entries), with the
service's dongle. The gateway runs $plugin_bin for each call, so a new
binary is used at once; restart the gateway only after adding the entry or
when lux's tools or tiles change.

{
  "name": "lux",
  "path": "~/.local/bin/lux",
  "env": {"LUX_HOST": "${env[LUX_HOST]:-SET-ME}"${env[LUX_PORT]:+, \"LUX_PORT\": \"${env[LUX_PORT]}\"}},
  "tiles": ["now", "today", "schedules"],
  "page": "Energy",
  "tick": {"tool": "sample", "every_seconds": 60},
  "timeout_seconds": 30
}
EOF
