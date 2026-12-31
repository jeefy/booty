# `bootyctl up`/`join` on read-only /usr hosts: design

- **Date:** 2026-12-22
- **Status:** design approved section by section on 2026-12-22. The implementation plan is kept outside the repo.
- **Part of:** M0 in `2026-12-21-homelab-lab-design.md`. Fixes defects **B12** and **B13**. Defects S7 and Z13 are recorded here but fixed elsewhere (§7).
- **Branches:**
  - The code goes on `feat/homelab-platform` (#104).
  - This spec goes on `feat/homelab-lab`.
  - `feat/homelab-platform` is merged into `feat/homelab-lab` afterwards (§6).

## 1. Problem

The lab's install-to-disk spike (M2 in the lab spec) put Bluefin Server 26.12.4748 on a disk. The disk was inspected over SSH across two boots. The evidence is in the spike's lab run, `<state>/runs/p2-spike/`, and in the assessment that followed it.

On that disk:

- `/usr` is an erofs image under dm-verity and is read-only.
- `/usr/local`, `/opt` and `/var/usrlocal` do not exist.
- `/`, `/etc` and `/var` are writable (xfs).
- `awk`, `find` and `smartctl` are missing. `bash`, `sed`, `grep` and `curl` are present.
- SELinux is not present.

#104's host commands assume a writable `/usr/local`. That breaks them in two ways.

**B12 (high).**
- `bootyctl up` installs k0s to `/usr/local/bin/k0s` by default, so it fails on this disk.
- `bootyctl join` always fails. It writes `/usr/local/lib/booty/node-health.sh`, a path with no flag to override it. It also writes that file only after `client.enroll` has used up the single-use enrollment token. Every attempt therefore burns a token and leaves a half-joined host behind.
- `--k0s-bin` and `--booty-bin` work around `up`, but nothing works around `join`.

**B13 (med).** The node-health script uses `awk` to list failed systemd units. On a host without `awk`, the pipeline fails inside `|| true`, so `failedUnits` is always empty and Booty never sees a failed unit.

These commands are new in #104 and absent from v1.1.0, so no host has the old paths and nothing needs migrating.

## 2. Goals and non-goals

Goals:
- `sudo bootyctl up` and `sudo bootyctl join` work with default flags on hosts with a read-only `/usr`: Bluefin Server, Flatcar and similar image-based hosts.
- Ubuntu, Debian, Fedora, RHEL and Fedora CoreOS keep `/usr/local/bin`. Fedora CoreOS reaches it through its `/var/usrlocal` symlink. SELinux labels on those hosts stay correct.
- `join` never consumes a token on a host that cannot take the install.
- Node health reports failed units without `awk`.

Non-goals:
- Moving `/opt/booty/cni-apply.sh` and `/opt/bin/cilium`. `/opt` can be created on Bluefin Server's writable root, and the spike confirmed it works.
- Token loss when `join` fails after enrolling for another reason (a failed k0s download, a systemd error). Behaviour there is unchanged.
- SELinux policy or relabelling. The guard in §3.3 refuses the one case that cannot work.
- Shipping `smartctl` (Z13) and the local-path exposure (S7). See §7.

## 3. Design

### 3.1 Install layouts (`pkg/platform/layout.go`, new)

```go
// Layout is where bootyctl installs host binaries and the node-health script.
type Layout struct {
	Name         string // "usr-local" or "var-lib"
	BinDir       string
	HealthScript string
}

func (l Layout) K0sBin() string      // BinDir + "/k0s"
func (l Layout) BootyBin() string    // BinDir + "/booty"
func (l Layout) BootyctlBin() string // BinDir + "/bootyctl"

var (
	UsrLocal = Layout{Name: "usr-local", BinDir: "/usr/local/bin", HealthScript: "/usr/local/lib/booty/node-health.sh"}
	VarLib   = Layout{Name: "var-lib", BinDir: "/var/lib/booty/bin", HealthScript: "/var/lib/booty/libexec/node-health.sh"}
)

// DetectLayout returns VarLib when /usr/local/bin or /usr/local/lib/booty
// would land on a read-only filesystem, else UsrLocal.
func DetectLayout() Layout

// OnReadOnlyFS reports whether dir, or else its nearest existing
// ancestor, is on a filesystem mounted read-only (statfs ST_RDONLY).
func OnReadOnlyFS(dir string) bool
```

**How the nearest existing ancestor is found.** Walk up from `dir` with `filepath.Dir` until `os.Stat` succeeds. `os.Stat` follows symlinks, so Fedora CoreOS's `/usr/local -> ../var/usrlocal` resolves to `/var`.

**Read-only probe.** Use `unix.Statfs` and check the `ST_RDONLY` flag. If `Statfs` returns an error, report the path as not read-only. Detection then picks `UsrLocal`, and §3.4's check reports the real problem.

**Why statfs.** The probe looks only at the mount flags. It does not depend on who runs it, so `--dry-run` as a normal user picks the same layout as the real run under root.

**Testability.** `DetectLayout` is a thin wrapper around an unexported `detectLayout(readOnly func(string) bool) Layout`, which tests drive directly.

**Portability.** `bootyctl` is also released for darwin (amd64 and arm64), and darwin has no `unix.ST_RDONLY`.
- The statfs probe lives in `layout_linux.go`.
- `layout_other.go` (`//go:build !linux`) reports nothing as read-only, so detection there gives `UsrLocal`.
- `up` and `join` refuse non-Linux hosts in preflight anyway. The stub exists only so the build keeps compiling.

**Expected results:**

| Host | `/usr/local/bin` resolves to | Layout |
|---|---|---|
| Ubuntu, Debian, Fedora, RHEL | `/usr` (rw) | `UsrLocal` |
| Fedora CoreOS | `/var/usrlocal/bin` (rw) | `UsrLocal` |
| Bluefin Server | `/usr` (erofs, ro) | `VarLib` |
| Flatcar | `/usr` (ro) | `VarLib` |

**Constant changes.**
- Remove `DefaultK0sBin`, `DefaultBootyBin`, `DefaultBootyctlBin` and `NodeHealthScript`.
- `SoloControllerUnit`, `WorkerUnit`, `RenderBootyService` and `RenderNodeHealthUnits` stop falling back to them. An empty path argument now falls back to `UsrLocal`'s path, so the existing render tests keep their expected output.
- `DefaultDataDir` and `DefaultEnvFile` stay as they are.

### 3.2 Flags and output (`cmd/bootyctl/host.go`)

**Flag defaults.**
- `up --k0s-bin`, `up --booty-bin` and `join --k0s-bin` default to `""`.
- An empty value resolves to `platform.DetectLayout().K0sBin()` or `.BootyBin()`.
- The help text names both candidates. For example: `Destination for the k0s binary (default /usr/local/bin/k0s, or /var/lib/booty/bin/k0s when /usr is read-only)`.

**Health script.** `join` writes it to the detected layout's `HealthScript` and renders its service unit with that path.

**Layout line.** `up` and `join` print one line after the `Preflight:` line, in real runs and in `--dry-run`:

```
Install layout: usr-local (/usr/local/bin)
Install layout: var-lib (/var/lib/booty/bin; /usr is read-only)
```

**Missing booty binary.** `up`'s existing note, `NOTE: <bootyBin> not found; install booty binary there ...`, now names the resolved path.

**`/fleet/join.sh`.** `RenderJoinScript` appends `platform.VarLib.BinDir` to `PATH` before `command -v bootyctl`. The one-line join then finds a `bootyctl` placed in `/var/lib/booty/bin` on a read-only-/usr host. This is the only addition not in the approved section previews; it is called out for review.

### 3.3 SELinux guard

Under an enforcing SELinux policy, `/var/lib` is labelled `var_lib_t`, and systemd (`init_t`) cannot execute files with that label. This was tested on a Fedora host with SELinux enforcing:
- A `var_lib_t` `ExecStart=` binary fails with `203/EXEC` and the denial `avc: denied { execute } ... tcontext=...:var_lib_t`.
- `/bin/bash <script>` with a `var_lib_t` script works.

**Check.** A preflight check, `execLabelErrors(enforcePath string, bins ...binFlag) []string`, applies when the file at `enforcePath` (`/sys/fs/selinux/enforce` in production) reads `1`. Each `binFlag` pairs a binary's path with the flag that sets it. In that case, every binary whose cleaned path is under `/var/lib/` produces this error, which names that binary's own flag and an example path:

```
<path> is under /var/lib, which SELinux labels var_lib_t; systemd cannot execute it while SELinux is enforcing. Pass <flag> with a bin_t path such as /usr/local/bin/<name>.
```

For example: `/var/lib/booty/bin/k0s is under /var/lib, ... Pass --k0s-bin with a bin_t path such as /usr/local/bin/k0s.`

*Amended 2026-12-22, after the final review.* The first version used one message, `Pass --k0s-bin/--booty-bin with a bin_t path such as /usr/local/bin.`, for every binary. `join` has no `--booty-bin`, so the hint pointed `join` users at a flag that does not exist.

**Which binaries are checked:**
- `up` checks `k0sBin` (`--k0s-bin`) and `bootyBin` (`--booty-bin`).
- `join` checks `k0sBin` (`--k0s-bin`).
- The health script is not checked, because §3.6 runs it through `/bin/bash`.

**Enforcement.** The errors join `report.Errors`, so the existing rules apply: `FAIL:` lines, a non-zero exit, and `--skip-preflight` overrides. A missing or unreadable enforce file means SELinux is not enforcing.

### 3.4 Destination check before any change

`checkWritable(dirs ...string) []string` returns one error per directory that root could not create files in:

1. Find the nearest existing ancestor, as in §3.1.
2. If that ancestor is not a directory, report `cannot create <dir>: <ancestor> is not a directory`.
3. Otherwise call `unix.Access(ancestor, unix.W_OK)`. On failure, report `cannot write <dir>: <ancestor>: <errno text>`, for example `read-only file system`.

The input is de-duplicated after `filepath.Clean`, and the output keeps the input order.

**What each command checks.**
- `upDestinations(k0sBin, dataDir, cniName string) []string` returns:
  - `dir(k0sBin)`
  - `/etc/k0s`
  - `/var/lib/k0s/pki`
  - `/var/lib/k0s/manifests/booty`
  - `/etc/booty`
  - `/etc/systemd/system`
  - `dataDir`
  - `dir(cni.ScriptPath)`, only when `k0s.Custom(cniName)`
- `joinDestinations(k0sBin string, l platform.Layout) []string` returns:
  - `dir(k0sBin)`
  - `/etc/k0s`
  - `/etc/systemd/system`
  - `dir(l.HealthScript)`

**When it runs.** Both commands run the check during preflight, only when `report.IsRoot` is true. A non-root run already fails with `must run as root`, and extra lines would be noise.
- For `up`, the check runs before platform state, PKI or k0s are touched.
- For `join`, it runs before `client.enroll`. A host that cannot take the install therefore stops with `FAIL:` lines while the token is still valid.

**Enforcement.** Errors follow the same rules as §3.3.

**Platform split.** As in §3.1, the `unix.Access` probe lives in `preflight_paths_linux.go`. `preflight_paths_other.go` (`//go:build !linux`) returns no errors.

**Test seams.** Two package-level function variables are swapped in tests:
- `preflightHost`, which defaults to `runPreflight`;
- `checkDestinations`, which defaults to `checkWritable`.

### 3.5 Data-dir deny entries (`pkg/config/config.go`)

Booty serves its data directory without authentication, at `/data/` over HTTP and over TFTP.
- Under the default `--data-dir /var/lib/booty`, `VarLib`'s directories are `bin/` and `libexec/` inside it.
- The files there hold no secrets: public binaries, and a script that holds only the Booty URL, MAC and hostname. They were still never meant to be served.

**Change.** `DeniedDataPathFor` adds `bin` and `libexec` to its denied top-level directories, next to `registry`, `cluster`, `platform` and `auth`.

**Docs.** `docs/trust-model.md`, which lists what is never served, adds both. The CHANGELOG `Unreleased` section notes that `data/bin/` and `data/libexec/` are no longer served.

### 3.6 Node-health script (`pkg/platform/host.go`)

**The awk pipeline is replaced.** `RenderNodeHealthScript` drops the `awk | paste` pipeline. It collects failed units with bash builtins:

```bash
units=()
while read -r unit _; do
  if [[ -n "$unit" ]]; then
    units+=("$unit")
  fi
done < <(systemctl --failed --no-legend --plain 2>/dev/null || true)
```

The `if` form matters. Under `set -e`, a `[[ ]] && ...` body that ends on a blank line would make the `while` loop return 1 and abort the script.

**JSON assembly.** The JSON array is built from `units[]` with the existing escaping. It is guarded by `if (( ${#units[@]} > 0 ))`, so `set -u` stays safe on bash 4.3 and older.

**Unchanged.** The payload (`hostname`, `kernel`, `failedUnits`), the shebang and the file mode `0755` stay the same.

**Unit change.** `RenderNodeHealthUnits` renders `ExecStart=/bin/bash <script>`, so the script needs no exec permission or SELinux exec label on any layout.

### 3.7 Docs

`README.md`'s *Homelab Platform* section gains a short **Install paths** paragraph after the command block. It covers:
- the two layouts and how one is picked;
- where to put `booty` and `bootyctl` on a read-only-/usr host (`/var/lib/booty/bin`);
- the SELinux refusal.

`docs/plans/2026-11-30-homelab-platform.md` is a historical plan and is not edited.

## 4. Tests

All new tests run with `go test -race ./pkg/platform/... ./pkg/config/... ./cmd/bootyctl/...`. Each fix gets a failing test before its code. Tests of the Linux-only probes go in `_linux_test.go` files.

- **Layout.**
  - `detectLayout` with an injected probe: writable gives `UsrLocal`; read-only for either directory gives `VarLib`.
  - The nearest-ancestor walk on a temp tree: a missing child, and a symlinked directory.
  - `OnReadOnlyFS` on a temp dir is false.
- **checkWritable.**
  - A missing child of a writable temp dir passes.
  - An ancestor that is a regular file fails with `not a directory`.
  - A `0555` directory fails. This case is skipped when run as root.
  - Duplicates are reported once.
- **SELinux guard.** An injected enforce file reading `0`, `1` or missing; a `/var/lib/...` binary and a `/usr/local/bin/...` binary.
- **Destination lists.** `upDestinations` with and without a custom CNI, and `joinDestinations`, compared with exact expected slices.
- **Join ordering.** `join` runs against an `httptest` server that counts `POST /fleet/enroll`.
  - `preflightHost` is stubbed to report root and no errors.
  - When `checkDestinations` returns an error, the command fails with that `FAIL:` line and **zero** enroll calls.
  - When it returns nil, the server answers 403 and the command fails with **exactly one** enroll call. That 403 keeps the test from writing to the host.
- **Node health.** Run the rendered script under `/bin/bash`, with `PATH` set to a temp dir holding only symlinks to `bash`, `uname`, `cat` and `printf`, plus two fakes:
  - a `systemctl` that prints two failed units and a blank line;
  - a `curl` that saves its `-d` argument.

  `awk` and `paste` are not on that `PATH`. The saved payload's `failedUnits` must equal both unit names. A second run with no failed units must give `[]`.
- **Renderers.** `RenderNodeHealthUnits` contains `ExecStart=/bin/bash /var/lib/booty/libexec/node-health.sh` for `VarLib`. `RenderJoinScript` contains the `PATH` line. The existing render tests pass unchanged, because an empty path falls back to `UsrLocal`. New cases cover `VarLib` paths for the k0s units and `booty.service`.
- **Deny list.** A table test for `DeniedDataPathFor`:
  - `bin/k0s`, `bin`, `libexec/node-health.sh` and `/bin/../bin/booty` are denied;
  - `binaries/x` and `flatcar/bin/x` are still served.
- **Dry run.** `up --dry-run` and `join --dry-run` print the `Install layout:` line.

## 5. Acceptance

- The tests in §4 pass, and `make lint` and CI are green on `feat/homelab-platform`.
- `GOOS=darwin GOARCH=arm64 go build ./cmd/bootyctl` and `GOOS=darwin GOARCH=amd64 go build ./cmd/bootyctl` succeed. The release workflow builds both, and PR CI does not.
- In the lab, once it resumes after the M2 spike, `bootyctl up` and `bootyctl join` with default flags succeed on Bluefin Server 26.12.4748, with no `/usr/local` shim:
  - k0s runs from `/var/lib/booty/bin/k0s`;
  - node2's health report lists failed units, and is empty when there are none;
  - `GET /data/bin/k0s` on node1 answers 404.

## 6. Delivery

- **Commits.** Each is a signed-off commit on `feat/homelab-platform` in its worktree, with the `Co-Authored-By` trailer. Nothing is pushed until the maintainer says so.
- **Merge.** `feat/homelab-platform` is merged into `feat/homelab-lab` with `--no-ff --signoff`. The same merge commit updates the lab code that used the removed constants, so every commit builds:
  - `e2e/lab/infra/upgrade.go`
  - `e2e/lab/labenv/ssh.go`
  - `e2e/lab/vm/checkpoint_test.go`
  - `e2e/lab/vm/ready.go`

  Lab nodes run Bluefin Server, so the lab uses `platform.VarLib`.
- **Lab.** The lab resumes after the M2 spike. Its changes are recorded with the lab's implementation plan, not here:
  - upstream's sysext activation sequence;
  - helpers that do not need `awk`, `find` or `ping`;
  - `smartctl` reported as information;
  - xfail entries for Z13 and S7.

## 7. Related defects found on the way (not fixed here)

- **Z13 (med).** Bluefin Server has no `smartctl`, so the ZFS agent's SMART health, self-tests and SMR guard were blind on those nodes. M0 first made a missing `smartctl` report `SMARTAvailable=False` with reason `NotInstalled`, and Z4 reads serial and WWN from udev. The agent image's own `smartctl` fixes it (#121), so `phase3/smart` passes; the `list-devices` serial check passes since Z4 (serials from udev).
- **S7 (med).** `bootyctl up` keeps local-path PersistentVolumes in `/var/lib/booty/local-path`, which is inside the default data dir and is not denied. PV contents are therefore readable without authentication over `/data/` and TFTP by anyone who knows the path. The path includes a random PVC UID, which makes it hard to guess. This predates the fix. Its own plan fixed it (#164): `/data/`, TFTP and the template editor deny `local-path/`, new homelab hosts keep their volumes in `/var/lib/booty-local-path`, and the startup temp sweep skips `local-path/` (S9, #165); `phase4/local-path-not-served` checks the deny list.
