# Penguin Wings

Penguin Wings is the node daemon for **Penguin Panel** — a rebasable soft-fork of
[Pelican Wings](https://github.com/pelican-dev/wings) that replaces the Docker
container backend with **direct Proxmox LXC** provisioning driven by **embedded
OpenTofu**. AGPL-3.0-or-later.

> Read the workspace `/home/jameson/Source/CLAUDE.md` and the user tenets first.
> Go standard: SOP *Stack Standards → Go*. Tofu standard:
> SOP *Stack Standards → OpenTofu*. This file wins on Penguin specifics.

## Product shape

Penguin = **Penguin Panel** (Laravel/Filament control plane, the source of truth)
+ **Penguin Wings** (this Go daemon, the realization engine). A "server" is a
game/app server the panel declares and Wings makes real as a **persistent Proxmox
LXC**. Penguin must **stand alone** for downstream operators — no NetBox, no
dependency on any private infra.

## Core architecture (settled)

- **Central daemon, remote Proxmox.** Wings does NOT run on the hypervisor; it
  drives Proxmox over the API. v1 targets the **PVE node API**.
- **Embedded OpenTofu is the realization engine.** Wings drives `tofu` in-process
  (tfexec / terraform-exec) and owns **one Tofu workspace + state per server**.
  The upstream `environment/docker` package is replaced by an `environment/lxc`
  that renders an `LXCSpec` to HCL and reconciles it.
- **Provider: `bpg/proxmox` ONLY** — the best-maintained Proxmox provider; MPL-2.0,
  and Tofu providers are separate gRPC binaries so there is no AGPL-combination
  concern. An LXC guest is a `proxmox_virtual_environment_container`. Renderers sit
  behind a `NodeBackend` interface so a future backend drops in without touching
  callers.
- **The egg's OCI image is the container base.** Each Pelican/Pterodactyl egg
  names a `docker_image`; Wings pulls it onto storage (`oci-registry-pull`,
  idempotent, keyed on the image ref) and creates the persistent LXC **directly
  from that image** via bpg (PVE 9.1+ OCI application containers). The image's own
  runtime and non-root user apply as-is — **nothing per-egg is baked or
  configured, and there is no universal base template.** The egg's install script
  and startup command drive the game (Phase 5). No imperative bootstrapping in Go.
- **Persistent lifecycle.** An LXC is created on install and destroyed on delete.
  `Start`/`Stop`/`Restart` are **power-state changes** (PVE start/stop), never
  recreation.
- **PVE-native process visibility — no in-container agent.** Because the OCI image
  is self-sufficient, Wings needs nothing running inside the container. Console
  (PVE `termproxy`), metrics (`status/current` + `rrddata`), and run state all come
  from the same PVE API Wings already drives. (An earlier in-container
  `penguin-agent` was dropped as redundant once the egg's OCI image — not a
  hand-built base template — became the container base; PVE's metrics are
  container-wide via cgroups, more accurate than a per-process agent.)
- **Egg install runs over a scoped node channel — not root, not an agent.** The
  egg's own install script must run *inside* the freshly-created OCI container as
  container-root, which the PVE REST API cannot do — so Wings uses a **scoped
  `penguin@pam` node account**: an SSH key whose `sudo` is restricted by a wrapper
  (`/usr/local/bin/penguin-pct`) to only `pct exec`/`pct push` over Penguin's vmid
  range, alongside the PVE API token used for lifecycle. **Never hypervisor
  root.** Install sequence (`environment/lxc/install.go`): create the CT from the
  egg image → override the entrypoint to a keepalive (`sleep`) and Start so
  exec/push work → `pct push` the egg install script → `pct exec` a wrapper that
  writes `/etc/resolv.conf`, symlinks `/mnt/server`→`/home/container`, exports the
  egg variables and runs the egg's `install.sh` → chown to the `container` user →
  install the run-script (the egg `STARTUP`) and point the entrypoint at it →
  Stop. The next Start boots straight into the game. **Nothing per-egg is edited.**

## How it maps onto the existing daemon

The daemon's backend contract is `environment.ProcessEnvironment`
(`environment/environment.go`). The LXC environment implements the **same
interface** so it drops into the existing `server/` lifecycle and `router/` with
minimal disturbance (good for clean rebases). The interface cleaves in two:

| Interface methods | Realized by |
|---|---|
| `Create` `Destroy` `Exists` `IsRunning` `Start` `Stop` `WaitForStop` `Terminate` `InSituUpdate` | Embedded Tofu + bpg (infra, incl. OCI image pull) + PVE power API |
| `Attach` `SendCommand` `Readlog` `ExitState` `SetLogCallback` `Uptime` | PVE API — console via `termproxy`, uptime/state via `status/current`, exit best-effort off container state |
| `Type` `Config` `Events` `State`/`SetState` | Reused daemon plumbing (`Type()` → `"lxc"`) |

## Realization gotchas (lab-proven on lab-primus)

Hard-won specifics the create→install→run path depends on — each cost a debugging
pass, so they live here as invariants:

- **bpg `environment_variables` silently no-ops** for OCI containers. Egg
  variables reach the game only via the install wrapper's `export`s and the
  baked-in run-script — never via bpg env.
- **OCI (unmanaged) containers get no resolver from PVE** (`initialization.dns`
  does not apply), so the install wrapper writes `/etc/resolv.conf` itself before
  the egg script fetches game files. A game CT that "can't resolve host" is this.
- **Embedded tofu must not hit the public registry.** A filesystem provider
  mirror is configured via `/root/.tofurc` with `HOME=/root` — the runner env
  strips `TF_*`, so `TF_CLI_CONFIG_FILE` is unavailable.
- **Redeploying the Wings binary into its running CT:** `pct push` into a running
  CT silently fails (text-file-busy) and leaves a **stale** binary. Always
  `systemctl stop wings` → `pct push` → `systemctl start wings`, then verify the
  in-CT inode changed.
- **The lab bridge (`vmbr0`) is a LIVE `/24`, not an isolated net.** CT IPs must
  be chosen from genuinely-free addresses (ping/ARP-sweep first). A collision
  surfaces **indirectly** — as a Panel↔Wings `ConnectionException` (HTTP 500) from
  contested/stale ARP, or the game port simply never binding — **never** as an
  obvious duplicate-IP error. Current lab layout: Wings `192.168.2.231`, Panel
  `192.168.2.242`, game CTs `192.168.2.232` (the allocation IP becomes the static
  CT IP via `serverToLXCSpec`).
- **PVE does not apply the OCI image's `config.Env`** (PATH, JAVA_HOME, …) to an
  unmanaged CT's init. Wings fetches the image config from the registry
  (`ociconfig.go`, token→manifest→config-blob, ghcr.io anon) and exports it in the
  install wrapper + run-script. Without it the egg's runtime is off-PATH (e.g.
  `java` at `/opt/java/openjdk/bin` → the container exits 127 on boot).
- **The Panel resolves nothing; Wings resolves the startup `{{TOKEN}}`s.** The
  LXC install passes the invocation through `parseInvocation` (as the Docker
  entrypoint does) so the run-script execs `-jar server.jar`, not a literal
  `{{SERVER_JARFILE}}`.
- **Egg install scripts may ship with CRLF line endings** — strip `\r\n`→`\n`
  before running or bash dies on `$'\r'` / mangled `elif`.
- **`start_on_completion` launches the game after install** (backend-agnostic,
  `router_system.go`). If the game exits immediately (missing config, crash), the
  Wings crash handler restarts it — the CT then flaps, and un-timeout'd
  `pct exec` against it will hang; guard container probes with `timeout`.

## Known LXC-backend gaps (findings)

- **The LXC file layer routes to the container** (config files + file manager),
  both reusing upstream and reaching the CT over the scoped channel:
  - **Egg `config.files` at install:** `server/install.go` runs the **unchanged
    upstream parser** against a scratch file in `s.Filesystem()` and pushes each
    rewritten file into the CT (`lxc.InstallSpec.ConfigFiles` → `applyConfigFiles`;
    `pct exec cat` in, `pct push` out). Port/config templating works — **Teeworlds
    binds the allocation port `sv_port 8303`, not its default `8308`**.
  - **File-manager read/write:** `postServerWriteFile` / `getServerFileContents`
    branch to `WriteContainerFile` / `ReadContainerFile` for LXC servers. `pct`
    refuses a stopped CT, so `withRunning` briefly boots a keepalive for the op and
    restores the stopped run state — a Docker volume is writable while the
    container is off; this mirrors that (side effect: a momentary run). This is
    what lets a game needing a panel-applied file the egg does *not* declare work:
    **Minecraft now runs end to end** — create, accept the EULA via the file
    manager (`eula.txt=true`), start via the power API, bind `25565` — zero egg
    edits.
  - **Every path is confined to `/home/container`** (`containerPath`): the
    channel runs as container-root, so unlike Docker's `os.Root` nothing else
    stops `../`.
  - **File manager beyond read/write** (`environment/lxc/files.go`, branches in
    `router/router_server_files.go` and `router_download.go`): list, rename,
    delete, create-directory, upload and download reach the CT. Files Penguin
    writes are chowned to the `container` user. Writes and uploads are capped at
    `api.upload_limit` because the channel pushes whole files from memory.
    Copy and chmod run in the CT too (`environment/lxc/files_ops.go`; copy
    names follow upstream's " copy", " copy 1"…; chmod skips symlinks).
    Compress and decompress pull the selected entries into a per-operation
    scratch dir under `system.tmp_directory`, run upstream's unchanged archive
    code there (`server/files_lxc.go`), and push the result back
    (`environment/lxc/archive.go`); the decompress space check sees only the
    scratch copy, so the CT's disk size is the hard limit. Search lists each
    directory from the CT (one channel round trip per directory, bounded by
    the recursion depth). Remote pull stages the download through upstream's
    quota-checked `Write` in a scratch dir, then streams it into the CT
    (`router/downloader/downloader_lxc.go`). No file-manager operation returns
    501 for LXC any more.
  - **`config.files` re-apply on every start** (`onBeforeStart` →
    `ApplyConfigFiles`), like upstream's `UpdateConfigurationFiles`.
  - **Backups and restores** use the Wings-local server dir as a temporary
    mirror (`server/backup_lxc.go`, `environment/lxc/datasync.go`): the CT's data
    dir is tarred into it before upstream's archiver runs, and a restore is
    pushed back into the CT (a truncating restore keeps `.penguin-run.sh`). The
    mirror is emptied afterwards.
  - **SFTP reaches the CT** (`sftp/handler_lxc.go`, picked in `Handlers()`):
    upstream's permission, denylist, read-only and open-file checks, with each
    request served over the scoped channel. Reads and writes are staged in a
    scratch file under `system.tmp_directory` (a write lands in the CT when the
    client closes it). Symlink creation is not supported for LXC.
  - **Not yet proven on lab-primus** (written 2026-11-20 without lab access):
    the file ops beyond read/write (copy, chmod, compress, decompress, search
    and remote pull added 2026-12-05, SFTP 2026-12-07, also unproven), the backup/restore mirror, and start-time config re-application. Unit tests cover parsing, tar round-trip and escape
    refusal.
- **Egg self-sufficiency is real — with two operator disciplines.** A nine-egg
  sweep on lab-primus ran end to end for **Terraria, Factorio, Palworld, Velocity,
  Teeworlds, Valheim, and Minecraft** (7/9) once you (a) **select the runtime image
  the egg offers that matches the game** — Velocity needs `java_25`, not `java_21`;
  a wrong pick is `UnsupportedClassVersionError`, not a pipeline fault — and (b)
  **supply the inputs/actions a user would** (Palworld/Valheim passwords; accepting
  Minecraft's EULA via the file manager, now that the file layer reaches the CT).
  The two non-passes are egg-specific, not pipeline faults: **7 Days to Die**
  (steamcmd `AppID 294420 (Missing configuration)` anonymously — no egg credential
  path; Palworld/Valheim Steam installs work) and **Mindustry** (the egg ships only
  a `java_11` image but its jar needs Java 17 — an egg-side inconsistency Wings
  can't fix).

## Source of truth

Penguin **Panel** is the source of truth for server intent. Tofu state is the
realization record — one workspace per server. **No NetBox.**

## Soft-fork discipline

- `upstream` remote = `pelican-dev/wings`. Keep the Penguin rework isolated so
  upstream rebases stay clean: prefer new packages/files over in-place rewrites.
- Go **module path stays `github.com/pelican/wings` for now** — a deep
  namespace/module rename is deferred until divergence makes rebasing moot.
- New/modified source files carry `// SPDX-License-Identifier: AGPL-3.0-or-later`.
- Relicensed MIT→AGPL; upstream MIT attribution preserved in `NOTICE` (required by
  the MIT terms — do not remove).

## Quality gates (SOP → *Code Quality and Testing*)

gofmt/goimports clean, `go vet` + `golangci-lint` clean, full `go test ./...`
green, typing/lint ratchets never regress. `--no-verify` only under the
batch-work rule (SOP → *Git and Commits*).

- **`.githooks/pre-commit`** (enable once per clone: `git config core.hooksPath
  .githooks`) runs the light checks on staged files: `git diff --check` and
  gofmt. gofmt is scoped to staged files because upstream carries files newer
  gofmt would rewrite.
- **`scripts/gate.sh`** is the full gate (build, vet, lint, `go test ./...`),
  run on the build runner, never on the desktop, with no time cap. Lint needs
  golangci-lint **2.14.0** on PATH (no `.golangci.yml`, so default linters); a
  missing or different version fails the gate instead of skipping lint. Upstream packages carry
  pre-existing `copylocks` vet findings, so the gate vets them with that one
  analyzer off and vets `environment/lxc` fully. Runner layout (operator,
  2026-11-20): `GATE_DIR=/var/cache/runner/penguin-wings` (persistent caches),
  `GATE_OUT=/var/tmp/penguin-wings` (logs and scratch, wipeable any time).

## Phase plan

0. **Fork + plumbing** — DONE: cloned with full history, `upstream` remote,
   AGPL `LICENSE` + MIT `NOTICE`, this `CLAUDE.md`, project memory. Toolchain
   verified (Go 1.25.0, OpenTofu 1.11.5).
1. **bpg spike** — DONE: embedded `tfexec` stands up + tears down one persistent
   LXC created **from an egg's OCI image**, verified on lab PVE 9.2 by
   `TestLabOCILifecycle`; `proxmox_virtual_environment_container` HCL, bpg auth,
   and the scoped `Penguin` token all nailed (see `README.md`).
2. **Wings core** — `environment/lxc` (`LXCSpec` + JSON renderer + lifecycle)
   replaces the Docker environment behind `ProcessEnvironment`. Container is
   created from the egg image (`EnsureOCIImage` → bpg). **DONE**, including the
   game-launch (see Phase 5).
3. **PVE-native process I/O** — console (`termproxy`), metrics, and exit state via
   the PVE API; no in-container agent. Console wiring is the open item.
4. **Panel changes** — see `penguin-panel/CLAUDE.md`.
5. **v1 hardening** — egg install-script + startup-command execution (the
   game-launch) **built** (`environment/lxc/install.go`, run over the scoped
   `penguin@pam` channel) and **proven end to end on lab-primus** via the Panel
   application API: create → Wings pull+create+install → `start_on_completion`
   boots the run-script entrypoint → the game binds its port. Remaining: PVE
   console wiring, a broader compatibility pass across eggs, and tests/docs.

## Open / parked decisions

- **Penguin git remote/hosting** — `origin` =
  `github.com/JamesonRGrieve/penguin-wings` (push target); `upstream` =
  `pelican-dev/wings` for clean rebases.
- **Game-launch (Phase 5)** — **DONE.** The egg's install script and startup
  command run in the OCI container with no agent, over the scoped `penguin@pam`
  node channel (`environment/lxc/install.go`): the install path writes game files
  into the rootfs and installs the run-script as the entrypoint; the run path is
  that entrypoint (the egg `STARTUP`), booted by `start_on_completion`. Proven end
  to end on lab-primus through the Panel application API.
- **PVE console (termproxy)** — WIRED 2026-12-07, unproven on the lab
  (`environment/lxc/console.go`). `Start` attaches through `termproxy` +
  `vncwebsocket` with the API token; output lines go to the log callback and
  `SendCommand` types into the console (Enter = `\r`, control characters
  refused). A console that closes while the container still runs is reattached
  (3 in a row at most); one that closes on a stopped container marks the server
  offline, which is how a crash is noticed. To prove on a node: that an API
  token may open `vncwebsocket`, and that the proxy's console shows the game's
  output for the OCI app container (its console mode). The console is a
  terminal, so typed commands are echoed back. `ExitState` is best-effort (a
  stopped container reports a clean exit).
- **PDM (Proxmox Datacenter Manager)** — documented target, **PARKED**, not built
  in v1. Its guest-create API surface is unverified; if it can't create guests the
  eventual PDM backend routes to the resolved PVE node API. Keep the `NodeBackend`
  seam so a PDM backend (and/or an in-house PDM provider) slots in later.
- **Deep module/namespace rename** and **user-visible rebrand** — deferred until
  after the Phase 1 technical proof (rebranding an unproven fork is premature).
- **Pre-commit gates** — wired 2026-11-20 (see *Quality gates*).
