# Operating Resources

Resources replaced the asset-pipeline Resource Board in task 10487. It shows
what is using the workshop machines:

- measured telemetry and native queues;
- the shared resource directory (installs, model trees, caches);
- the advisory work ledger.

The API is in [resources-api-contract.md](resources-api-contract.md).

## Where to look

| What | Where |
|---|---|
| Page | `http://192.168.1.5:18080/resources` (den-web, top-level **Resources**) |
| CLI | `den-tool resources status`, `… resources [ID]`, `… work`, `… run [--wait]`. `asset-resources` is a wrapper for it |
| API from the LAN | `http://192.168.1.5:18080/api/v1/resources/state` |
| Service | `den-go@resources.service` on CT106, `127.0.0.1:8103` |
| Store | `/data/services/resources/data/resources.sqlite3` on CT106 |
| Config | `/data/services/resources/config/config.yaml` (template `resources/config/config.example.yaml`) |
| Collector | `den-resources-collect.service` on den-agents (config `~/.config/den-resources-collect/config.json`, from `deployment/resources-collect/den-agents.json`) |

## How it fits together

The service does not poll hosts. When someone explicitly requests a named
Lemonade model unload from the page, it forwards that request to the selected
server synchronously; app observations are never commands.
`den-tool resources collect` runs on den-agents, which has the SSH access, and
every `poll_seconds` (20s) it does four things:

1. **Registers each configured host.** Its name, LAN address, role, access, note and page
   order come from the collector config.
2. **Probes each machine read-only:**
   - `local` and `ssh` hosts run the embedded `resources_probe/probe.py`
     through `python3 -` (over SSH stdin for `ssh` hosts), so a host needs
     nothing installed except python3.
   - `windows` hosts run a copied `probe-windows.ps1` (below).
   - `push` hosts are skipped; an external reporter sends their telemetry.
   - The probe checks the paths of that host's directory entries for
     presence.
3. **Probes apps.** For `comfy` apps it reads the ComfyUI `/queue`: running
   and queued jobs, with their node types. For `health` apps it checks HTTP
   readiness only, so their queue stays unknown. For `lemonade` apps it
   reads `/api/v1/health`, including every loaded model. A failed probe is
   unknown, not an empty model list. The always-on servers are on den-nimo and
   den-m5 (port 13305); `gpu-lab` also probes its on-demand Lemonade server over
   SSH (`probe_via_ssh` + `optional`) and reports it only while running.
4. **Mirrors Workbench request files.** Queued and running request files
   become `workbench` work rows, timestamped with the file's modification
   time. A finished file closes only a row the ledger already shows as
   active.

A failed probe records its error and keeps the last good values. After
`stale_after` (90s) a host shows `unknown`, never quiet.

Add or change a host by editing `deployment/resources-collect/den-agents.json`,
then rerun `scripts/install-resources-collect.sh`. Each `address` is a
configured LAN address, visible even if the machine is offline; update it
when a machine moves. Add or change resources
through the page, `den-tool resources register FILE`, `touch` or `maintain`.
The directory lives in the service, not the config.

## Rented machines, and taking a machine off the list

A machine marked as rented leaves the page and `den-tool resources status` by
itself two hours after its last sample (`rented_host_ttl` in the service
config). Its open work is cancelled and its directory entries go with it. A
check-in that is still renewed keeps it listed. Machines without the mark stay,
however long they are off.

Mark it when you add it, in one of two ways:

- **With telemetry:** put `"rented": true` on the host in a collector config. A
  config of its own keeps the rental out of `den-agents.json`; run
  `den-tool resources collect --config FILE` for as long as the rental lasts. The
  collector lists a rented host only once it answers, so a collector that is
  left running does not bring an ended rental back.
- **Without telemetry:** `den-tool resources add-host ID --rented --note "until 18:00"`.
  It counts from the moment it was added, so it leaves after two hours unless
  something reports samples (`report-host`) or renews a check-in there.

To take a machine off at once, rented or not:

```sh
den-tool resources remove-host rented-a
```

This needs no deployment and no edit of a config. Finished work stays in the
ledger; queued and running work there is cancelled. The command warns when the
host was reported within the last `stale_after` (90s): the collector that names
it can add it again, so take it out of that collector's config, restart the
collector and remove the host once more.

Removing one of our own machines also deletes its directory entries, which
people wrote by hand. The command refuses that and names them, until you add
`--with-resources`.

## Service and collector commands

```sh
# On CT106 (ssh -F ~/server-access/den-services/config target)
systemctl status den-go@resources.service
journalctl -u den-go@resources.service -n 50
curl -s http://127.0.0.1:8103/health

# On den-agents
systemctl status den-resources-collect.service
journalctl -u den-resources-collect.service -n 20
den-tool resources collect --dry-run       # one round, prints the writes instead of sending
scripts/install-resources-collect.sh       # (re)install config, service and asset-resources
```

The Windows probe is copied to den-win11 and den-oldxps once, and again whenever
it changes. The account's script policy has to allow it
(`Set-ExecutionPolicy -Scope CurrentUser RemoteSigned`):

```sh
ssh HOST 'New-Item -ItemType Directory -Force -Path C:/Users/agent/.local/share/asset-resources | Out-Null'
scp cmd/den-tool/resources_probe/probe-windows.ps1 HOST:C:/Users/agent/.local/share/asset-resources/probe.ps1
```

Other Linux hosts that run `asset-resources run` get den-tool and the wrapper
with:

```sh
scripts/install-resources-cli.sh den-nimo den-m5 "-F $HOME/server-access/gpu-lab/config target"
```

Rerun that after a den-tool release that changes `resources`.

## Queue for a machine

One job at a time belongs on a machine that takes timings, such as den-m5 or
den-win11. To wait for it:

```sh
den-tool resources run --wait --host den-m5 --owner my-session --project rusty-engine \
  --purpose "GPU timing: the page's figures, about 6 minutes" -- ssh den-m5 ./page.sh
```

Run it in the background. It books a place, starts the command by itself when
its turn comes, and exits with the command's own status. Its output names what
it waits for. On the board its row is `queued` with the note "Starts by itself
when its turn comes", and the same row then becomes the running job.

The board starts nothing; each waiting command goes by these rules:

- It starts when the board shows nothing running on the host and no place
  booked before its own, in two looks three seconds apart.
- A compiler or linker (`rustc`, `cl`, `link`) in the host's latest sample
  counts as running, so a build that nobody checked in is waited for as well.
- It starts only once the board shows its row as running. A place checked out
  before that never starts.
- It renews its place every 30 seconds. The place of one that was killed expires
  after 180 seconds; `--ttl` counts for the running job only.
- A place booked some other way (`check-in --state queued`) keeps its turn while
  it is renewed. One without a renewal for 150 seconds is passed over once the
  machine has been free for two minutes. From then on every waiting job passes
  it over at once, until its holder renews it.
- While the board does not answer, it keeps waiting and starts nothing.

To cancel, stop the command (Ctrl+C or SIGTERM: exit 130 while it waits) or
check its place out on the board. Claims stay advisory: a plain
`resources run` starts at once, whoever is waiting.

### A job that can't stand in line

`--next` and `--max-wait` are for a job that others wait for, such as a release's
build. A timing doesn't need them.

```sh
den-tool resources run --wait --next --max-wait 30m --host den-win11 --owner "GitHub Actions" \
  --project rusty-engine --purpose "Release build" -- ./build.sh
```

- `--next` waits for the running job and goes before the places already booked.
  Meanwhile the board shows a second row that keeps the turn, "Keeps the next
  turn for: …". It counts as running, so nobody else starts. Check that row out
  to send the job back to the order booked.
- When the last job to start there was the same `--owner`'s, `--next` lets one
  waiting job of someone else run first, so two of its jobs never follow each
  other while someone waits. If that job was booked later, `--next` gives up its
  place and books a new one behind it.
- `--max-wait 30m` starts the command after that time all the same, beside
  whatever runs, even when the board doesn't answer.

### GitHub's jobs on den-win11

Rusty Engine's release builds its Windows pair on den-win11 and takes its turn
there with `C:\ci\board\den-tool.exe` and the options above (`pair-windows` in
its `pair.yml`; what that means for a release is in its
`docs/csharp-distribution.md`). GitHub's log is public, so den-tool's own
messages, which name other jobs, go to `C:\ci\board\turn.log`.

After a change to `resources run`, replace that copy while no release builds:

```sh
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o den-tool.exe ./cmd/den-tool
scp den-tool.exe den-win11:C:/ci/board/den-tool.exe
```

## Route a headless build

From den-agents, use a full Git commit SHA:

```sh
den-tool build run --repo rusty-engine --lane verify --ref "$(git -C ~/dev/rusty-engine rev-parse HEAD)"
```

The command uses [the build configuration](../deployment/build/den-agents.json)
installed at `~/.config/den-build/config.json`. To install it the first time,
run the following from the den-services checkout:

```sh
scripts/install-den-tool.sh
install -D -m 0640 deployment/build/den-agents.json ~/.config/den-build/config.json
```

Use `--config FILE` or `DEN_BUILD_CONFIG_PATH` to select a different file.
The config maps repositories and headless lanes to their scripts or CI commands,
required toolchain probes, and minimum free disk space. Engine's `verify` and
`verify-csharp` lanes select llvmpipe through `VK_DRIVER_FILES` so their Vulkan
rendering can run alongside ComfyUI on the workers that have it. llvmpipe traces
no rays for the Engine, so the `rays` lane runs those tests on the worker's GPU.
Its `ray-card` probe refuses gpu-lab: Vulkan has no driver for the RTX 5090
inside WSL. `shader-matrix` validates shaders without creating a device. The `pair` lane builds and
exercises the SDK/runtime archive on Ubuntu 26.04 LTS and prints its
worker-local output path. A lane's `os` is either an `/etc/os-release` `ID` (any
release) or `ID-VERSION_ID`. The pair lane pins `ubuntu-26.04` so published
pairs keep the LTS glibc baseline, and only den-k8 has both that release and the
lane's tools. Run the Engine's GPU lane, window and performance lanes on their
usual hosts.

The router tries quiet workers first, then workers with queued work, then
workers with running work. It uses CPU load to order workers in each group.
It then checks toolchains and free space on the worker over SSH. Use
`--host HOST` to restrict selection to one enabled worker. The installed
config sets `wait_for_worker`. When compatible workers are busy,
`den-tool build run` prints a queued message and checks again every
`queue_poll_seconds` (five seconds by default). Keep the command running to
wait for a worker, or press Ctrl+C to cancel. Use `--no-wait` for an immediate
result when capacity is unavailable. Older config files can enable waiting by
adding `"wait_for_worker": true`.

den-m5 is off build duty (`"enabled": false`) since 2026-12-23, while the Engine
campaign renders on it. A Strix Halo GPU shares memory and power with the CPU,
so a build there spoils the campaign's timings. Set it back to `true` here and
in the installed config when the campaign ends.

On den-nimo and den-m5, a pending or running ComfyUI prompt lowers the
build worker's priority. Either host can run a build alongside ComfyUI
when the preferred workers cannot take the lane. Each host still takes one
routed lane at a time. Both Strix hosts use 16 tool jobs when Resources
reports them quiet and 8 when it reports work. den-k8 uses 8 jobs and gpu-lab
16 of its 24 threads, which leaves some for Patch's desktop. The
router picks the count at launch and records it in the work log.

`jobs` is the tool parallelism setting, and optional `jobs_when_busy`
sets a smaller count when Resources reports the host queued or working.
Custom configurations that set `max_gpu_percent` require a GPU reading and
skip workers with active work reports, native queues, or GPU use above that
threshold.

den-k8 fetches Git objects from the den-agents NFS mount and builds on its
own disk. The den-nimo and den-m5 entries use Git over SSH. Both machines are
provisioned identically by server-access `strix-halo/provision`, which
installs SSH access, sudo, and the Rust, .NET, Node and pnpm toolchains these
lanes probe for. Enable a worker entry after provisioning it. Both were
enabled on 2026-11-11 after provisioning. The configured job count caps Cargo, Rust test,
CMake and .NET parallelism on the worker.

gpu-lab is the WSL lab on Patch's desktop, and Patch's models fill most of its
disk. Its builds run as the user `den-build` in an Ubuntu 26.04 system of their
own, because the Engine's renderer tests fail on the older Mesa of the lab's
24.04. That system, the checkouts and the caches are all on a fixed 64 GiB
volume at `/srv/den-build`, so builds cannot take more than that. When less than
the host's `min_free_gib` is free as a lane starts, the worker deletes its
checkouts with their caches, and that lane builds from cold. It has no login to
den-agents: with `push_from`, den-tool pushes the commit to `source_root` on the
worker once the worker's toolchain and lock checks pass. Dagger lanes copy their
inputs from den-agents, so their toolchain check refuses gpu-lab. server-access
`gpu-lab/build-worker/provision` sets the worker up.

`lanes` on a host names the only lanes it takes, such as
`["rusty-engine/verify"]`. The router never connects to it for any other lane, so
it never receives another repository. A rented machine must have it: it takes
only public repositories, and never `pair`, whose archives are published. A
`pre-push` hook in its `push_from` repository can also keep single commits off
the worker.

Each worker uses `build_root/REPO/checkout` and runs one routed job at a time.
It resets the checkout to the requested commit and removes generated files
except the cache directories named in `keep` (Engine keeps `target/`). When
these take more than the repository's `keep_max_gib` as a lane starts, the
worker deletes them, and that lane builds from cold. Without it Engine's
`target/` grew to 804 GiB in six weeks. Its lanes that build a new commit each
time set `CARGO_INCREMENTAL=0`, which would only add to it.
Put retained outputs in `DEN_BUILD_OUTPUT_DIR`, which points outside the
checkout. The log streams to the caller and the command returns the lane's
exit code. The Resources ledger shows the worker, repo, lane, commit, and
completion state.

A lane that selects Rust `stable` builds with the version the commit names in
`rust-toolchain.toml`, as GitHub's checks do; rustup installs it on the worker
if it is missing. For a commit that names none, the worker checks for a newer
stable first. If that update fails, it warns and uses the installed stable. Both
happen under the worker's build lock, and the log records the compiler version.

Rusty Dagger provides `ruleset`, `ruleset-1` through `ruleset-3`,
`import-suite`, `verify` and `data`. From the Dagger checkout,
`scripts/route.py ruleset` distributes the three parts across the workers.
Dagger test lanes keep a copy of the NAS data for the commit's importer
revision beside the worker checkout. The `data` lane can publish from any
worker when the checked-out importer omits cinematics. For older revisions
that publish cinematic audio, run the lane with `--host den-k8`.

The `rusty-dagger-main-check.timer` user timer on den-agents runs
`scripts/route.py main` after boot and every half hour. Dagger handles worker
selection and records the result on the commit. Install or update the units
as `agent` from the den-services checkout.

```sh
install -d ~/.config/systemd/user
install -m 0644 deployment/build/rusty-dagger-main-check.{service,timer} ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now rusty-dagger-main-check.timer
journalctl --user -u rusty-dagger-main-check.service -n 20
```

## Deploy, data and recovery

A `looks_good` review deploys the service through `scripts/deploy.sh`, which
also rebuilds den-tool on den-agents. After that, restart the collector so it
runs the new den-tool: `sudo systemctl restart den-resources-collect.service`.

The store holds the directory and the ledger. Telemetry is rebuilt within one
poll. The daily Proxmox backup of CT106 carries the store to den-nas.

To import the old Resource Board once, copy its database to CT106 and run:

```sh
sudo -u agent env RESOURCES_CONFIG_PATH=/data/services/resources/config/config.yaml \
  /data/services/resources/bin/resources import-board /path/to/board.sqlite3
```

The import is safe to repeat: rows that already exist are left alone.
