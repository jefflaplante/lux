# lux

Direct control of an EG4 18kPV inverter over the LuxPower TCP protocol,
through the WiFi dongle's port 8000. No Solar Assistant, lxp-bridge or EG4
cloud in the path.

```
lux (CLI, MQTT publisher, Conduit plugin)
  └── TCP :8000 → WiFi dongle → RS485 / Modbus RTU → EG4 18kPV
```

One Go binary, `lux`, does three jobs:

| Job | Command | What it is for |
|-----|---------|----------------|
| Command line | `lux status`, `lux schedules`, `lux read`, `lux set-mode`, `lux set-schedule`, … | Reading and changing the inverter by hand. |
| MQTT service | `lux publish` | A long-running service that streams the inverter to MQTT in Solar Assistant's topic format, for Home Assistant and anything else on the broker. |
| Conduit plugin | `lux conduit` | Tools for the agent and an Energy page of tiles in Aegis. |

They share the protocol library and run side by side: the plugin and the
command line open short connections to the dongle while `lux publish` keeps
its own.

## Quick start

```bash
cd go
make build                      # bin/lux
export LUX_HOST=192.168.1.100   # the dongle
bin/lux status
bin/lux schedules
```

[go/README.md](go/README.md) has every command, flag and environment
variable, the MQTT topics, and a systemd unit for `lux publish`.

## Upgrade on the server

If `lux publish` already runs as a service, upgrade it in place from a
checkout on the server:

```bash
scripts/upgrade.sh --dry-run    # what it found and what it would do
scripts/upgrade.sh              # or: make -C go upgrade
```

It finds the running systemd unit (system or user) whose command is `lux
... publish`, also when a shell wraps it (`bash -c '...'`), and the lux
binary in that command, following symlinks to the real file. It stops if
that file is not named `lux`, is not a compiled program, or does not answer
`lux publish --help`, and if two publishers are running. It reads the
settings the unit uses (`Environment=`, `EnvironmentFile=`, and the flags,
with `${VAR}` resolved from the files), runs `go vet`, `go test` and `go
build`, and checks that the new binary accepts every flag the unit passes.
Then it backs up the binary as `<path>.prev-<timestamp>`, asks, and renames
the new one over it (symlinks are kept). It asks again, restarts the unit,
and watches it for its restart delay plus 10 seconds. The unit has to be
active on one process, running the new file byte for byte, and logging
`published`. If any of that fails, the old binary goes back and the unit
restarts on it. The unit file and its settings are not touched. Last, it
prints the Conduit entry with the dongle address the service uses.
`--binary PATH` installs a lux built elsewhere; `--unit [system:|user:]NAME`
picks the unit; `--no-restart` leaves the service on the old binary until
you restart it; `--yes` skips the questions.

## Install on the server

For a new install, from `go/`, as the user Conduit runs as, on a machine
where no unit runs `lux publish` yet:

```bash
make install            # lux to ~/.local/bin, used by you, the plugin and the service
make install-service    # the lux publish user service and ~/.config/lux/publish.env
```

`install-service` writes `publish.env` from
[deploy/publish.env.example](deploy/publish.env.example) and does not enable
the unit while that file still holds the example settings: set the dongle,
broker and prefix, then `systemctl --user enable --now lux-publish.service`.
A user unit runs at boot only with lingering on: `loginctl enable-linger
$USER`.

After that, and on a machine where lux publish already runs as a system or
user unit of its own:

```bash
make upgrade            # after a pull: scripts/upgrade.sh (make deploy is the same)
make status             # or: make logs, make restart
```

`status`, `logs` and `restart` act on the unit `scripts/upgrade.sh --find`
names: the one that runs `lux publish`, system or user, with sudo for a
system unit. They stop when no single one does. `install` and
`install-service` stop when any unit runs lux publish, so they cannot add a
second publisher or replace a running service's binary unchecked; `install`
also never replaces a symlink, and keeps the old binary as
`lux.prev-<timestamp>`. `uninstall-service` removes only the user unit
`install-service` made, and keeps its file as `lux-publish.service.removed-<timestamp>`.

## Conduit plugin

The gateway runs `lux conduit manifest|call <tool>|view <name>`, built on
[aegis-plugin-sdk](https://github.com/jefflaplante/aegis-plugin-sdk).

| Tool | Who may call it | What it does |
|------|-----------------|--------------|
| `status` | agent, owner, devices | Solar, battery and grid now, and today's kWh. Answers from the last minute's reading; `fresh: true` reads the inverter. |
| `schedules` | agent, owner, devices | AC charge, charge priority and forced discharge windows, and which one is in charge now. |
| `read` | agent, owner, devices | Raw registers: `i33`, `h21`, `i28-i30`, or a register's name. |
| `sample` | the gateway's timer | Reads the inverter and keeps the reading for the tiles. |
| `paths` | anyone | Where lux keeps its files. |

Tiles: `now` (battery, solar, grid), `today` (the day's kWh, with charts of
solar and battery charge by half hour) and `schedules`. They draw only from
the kept readings, so drawing a tile never talks to the dongle.

The entry for Conduit's config is
[deploy/conduit-plugin.json](deploy/conduit-plugin.json) (`make
conduit-stanza` prints it). Put the dongle's address in `LUX_HOST`, then
check and load it:

```bash
conduit plugins list               # loads lux the way the gateway does
conduit plugins call lux status    # one tool, by hand
conduit config accept              # then restart the gateway
```

The gateway runs lux fresh for every call, so a new binary is used at once;
restart the gateway only when the tools or tiles change.

### Writes

The plugin only reads unless `LUX_PLUGIN_WRITES=1` is in the entry's `env`.
Then it also offers `set_mode` (switch a schedule kind on or off) and
`set_schedule` (one window, with power and SOC limit). Both are the owner's
own: a tap or the command line, never the agent. They go through lux's
write allowlist, refuse to clear a grid protection bit, re-read the
registers before writing and read them back after, and allow 10 writes a
minute and 30 an hour. The agent's description of the plugin does not
mention them.

Conduit lists every tool a manifest offers to the model, even one that
refuses the agent, so keep the variable off in an entry the agent uses.

## What the plugin keeps

There is no database. The plugin keeps two files in `~/.local/share/lux`
(or `$LUX_DIR`, or `--dir`):

| File | What is in it |
|------|---------------|
| `plugin.json` | The last full reading, the last failed read and its error, and one sample per timer run for the last 48 hours: time, solar W, battery W (+ charging), grid W (+ importing) and battery %. About 2,900 samples, rewritten on each run. |
| `writes.jsonl` | One line per write attempt, kept for the rate limit and as a log: time, who, which tool, each register's old and new value, and whether it worked. |

The samples are there to draw today's charts, not to keep history. For a
long time series, `lux publish` already sends every reading to MQTT, where
Home Assistant's recorder or any other store can keep it.

## Development

```bash
cd go
make ci        # build, gofmt, vet, staticcheck and the race tests, as CI runs them
```

The tests talk to a fake dongle on localhost (`internal/luxtest`) and to
temporary directories; nothing reaches an inverter. GitHub runs the same
targets on pushes and pull requests to `main`.

| Path | What is there |
|------|---------------|
| `go/cmd` | The commands. |
| `go/internal/lux` | The protocol: framing, CRC, registers, the write allowlist. |
| `go/internal/energy` | One read of the inverter as plain figures, and the paced, verified write the plugin uses. |
| `go/internal/luxplugin` | The Conduit plugin. |
| `go/internal/luxtest` | The fake dongle. |
| `python/` | Capture and decode scripts used while reverse-engineering the protocol. |

## Breaking changes

- **`lux write` / `set-mode` / `set-schedule`: a declined or non-interactive
  confirmation now exits nonzero** (`cancelled at confirmation prompt`).
  Previously `--json` with a closed stdin printed `Cancelled.` and exited 0,
  so automation could not distinguish a skipped write from a successful one.
  Scripts that rely on exit 0 must pass `--yes` explicitly.
- **The frozen-frame detector only observes input registers that feed a
  published topic.** Blocks with no topic mapping are exempt by definition.
  (`--stale-threshold 0` still disables the detector entirely.)

## Documents

- [PROTOCOL.md](PROTOCOL.md): the wire protocol.
- [REGISTERS.md](REGISTERS.md): the register map, with what can be written.
- [DESIGN.md](DESIGN.md): how the CLI is built.
- [CORRELATION.md](CORRELATION.md): register values checked against Solar Assistant.
