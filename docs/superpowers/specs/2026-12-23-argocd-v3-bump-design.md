# Argo CD v3.6.7 for #104's platform (B14): design

- **Date:** 2026-12-23
- **Status:** design approved section by section on 2026-12-23. The implementation plan is kept outside the repo. Corrected on 2026-12-23, with the maintainer's OK, after the diagnostic run (§6.5): B15 starts after bootstrap, and two lab fixes join the delivery (§1.3, §5.3, §6.5–§6.8, §8). Each corrected place carries a dated note.
- **Part of:** M0 in `2026-12-21-homelab-lab-design.md`. Fixes defect **B14** and, inside it, finding **E2** (the metallb CA bundle). New defects **B15** and **B16** are recorded here and fixed elsewhere (§8).
- **Branches:**
  - The code goes on `feat/homelab-platform` (#104).
  - This spec goes on `feat/homelab-lab`.
  - `feat/homelab-platform` is merged into `feat/homelab-lab` afterwards, and lab phase 1 is rerun (§6).
- **Evidence:** kept outside the repo. The file names cited below are those notes: the research (`upstream.md`, `codemap.md`, `spike.md`, `synthesis.md`, `verify.md`) and the E2 design work (`e2/`). The raw lab evidence is under `spike/` and `e2/live/`. A reference implementation of the E2 change and its tests is `e2/ref/e2.patch` (against 1425c69).

## 1. Problem

### 1.1 B14

The lab's first phase 1 run ran on k0s v1.36.4 (Kubernetes 1.36), #104's default (`pkg/config/config.go:299`). The run is `<state>/runs/20261223T011434Z`.

Every Argo CD Application that contains a Deployment stayed **Sync Unknown**: adguard, argocd, cert-manager, envoy-gateway, gitea, metallb, monitoring and, later, velero. Each had this condition:

```
ComparisonError ... .status.terminatingReplicas: field not declared in schema
```

The syncs stopped before the Gateway and the MetalLB pool existed. Six phase-1 items are xfail under B14 (`e2e/lab/xfail.yaml`).

**Root cause.**
1. #104 pins Argo CD **v2.14.2** (`ArgoCDInstallVersion`, `pkg/platform/bootstrap.go:37`).
2. Every Booty Application sets `ServerSideApply=true`. For such apps, 2.14.2 diffs with structured-merge diff (SMD).
3. For built-in kinds, SMD reads gitops-engine's static schema, generated from client-go v0.31.0. That schema has no `DeploymentStatus.terminatingReplicas`.
4. Kubernetes fills that field by default since 1.35 (gate `DeploymentReplicaSetTerminatingReplicas`, beta).
5. Building the typed live object fails, so the comparison fails.
6. Auto-sync runs only on OutOfSync, so the apps never sync again.

Sources are in `synthesis.md` §1, and `verify.md` R1–R6 confirmed them.

**Fixed upstream.**
- The static schema gained the field in Argo CD 3.1.0 (gitops-engine #735). That fix was never backported to 2.14.x or 3.0.x.
- 3.6 removes SMD altogether: apps with `ServerSideApply=true` use Server-Side Diff, a dry run against the live apiserver (`upgrading/3.5-3.6.md`).
- 2.14 has been end-of-life since 2025-11-04. The critical advisories of 2026-12-15 (GHSA-43vj-mr2c-f2gw, GHSA-32j2-vqvw-hj3m) are patched only in 3.6.7, 3.5.13 and 3.4.19.

**Live check (spike, `spike.md`):**
- On 2.14.2, the per-app annotation `compare-options: ServerSideDiff=true` cleared the error, and removing it brought the error back.
- After an in-place upgrade to **v3.6.7**, every app that had failed compared. All but two then synced: monitoring's sync failed (B15, §1.3), and metallb stayed OutOfSync (E2, §1.2). The Gateway was Programmed on 10.77.0.200, the MetalLB pool existed, cert-manager was Ready, and the UI was served.

### 1.2 E2: metallb churns on its CRD's CA bundle

On v3.6.7 the metallb Application stayed **OutOfSync** on one field: the `bgppeers.metallb.io` CRD's `.spec.conversion.webhook.clientConfig.caBundle`. It self-healed every 5 minutes.

What happens on each self-heal:
- The chart (metallb 0.14.9) ships a static placeholder CA there.
- MetalLB's controller (field manager `MetalLB`, Update) replaces it with its own CA.
- Each self-heal writes the placeholder back. That breaks TLS to the conversion webhook for about 20–45 ms, until MetalLB re-injects its CA (`e2/live.md` item 4).

2.14.2 churned too:
- With Server-Side Diff it re-synced the CRD at 02:51:26Z and 02:55:02Z, and each time it was Synced again within 1 s (`spike/B-controller.log`:408/503 and :1178/1289).
- 3.6.7 makes the churn visible for two reasons:
  - it refreshes the app that owns an untracked CRD (one with no tracking label or annotation, like bgppeers) when that CRD changes;
  - self-heal backs off exponentially up to 300 s, so the app sits OutOfSync between heals (`e2/verify.md` row 17).
- The defect is in #104's Application, not in Argo CD.

### 1.3 Problems B14 was hiding (not fixed here)

Once v3.6.7 compared everything, two more #104 defects showed up:
- **B15.** The monitoring `AlertmanagerConfig` renders `routes: null` when no receiver is enabled (`pkg/alerts/manager.go:348`), and the CRD rejects it.
  - The seed commit does not have the file. Booty commits it only through `SyncAlertmanager` (`pkg/alerts/manager.go:457-497`), so it reaches Git on the first settings change, promote or receiver change after bootstrap (`pkg/server/platform.go:714`, `:111`; `manager.go:189`, `:208`).
  - In phase 1 that is `phase1/velero`'s `platform backups --enable`, then `phase1/fleet-promote`. In the diagnostic run fleet-promote made no new commit, because Gitea's UpsertFiles skips unchanged content (§8), so velero's `platform backups --enable` is the trigger in phase 1. Both run after the phase-1 items that wait on monitoring, so no phase-1 item fails on B15.
  - The first lab item it breaks is `phase7/enable-telemetry`.
  - The spike saw B15 at once because it looked at a cluster where `phase1/velero` had already committed the file.
- **B16.** The velero node-agent DaemonSet crash-loops on v3.6.7 (BackOff): "unexpected directory structure for host-pods volume". On 2.14.2 it was already unavailable ("0 of 2 updated pods are available").

Both are in §8.

**Corrected on 2026-12-23.** The approved text implied that B15 shows as soon as everything compares. The diagnostic run (`<state>/runs/20261223T232310Z`) and its triage showed that the file enters Git only at the first settings change after bootstrap. The B16 line now quotes the node-agent's error from that run (§8).

## 2. Goals and non-goals

**Goals**
- A fresh #104 install on k0s v1.36.4 runs a supported Argo CD that compares and syncs every platform Application.
- The Day-0 install and the self-managed Git copy of Argo CD always name the same version.
- The metallb Application stays Synced, and no sync writes the chart's placeholder CA.
- Tests that fail before the change and pass after it, plus guards for the Renovate path and the metallb-only scope.

**Non-goals**
- B15, B16, the failing CronJobs and the other findings in §8.
- An upgrade procedure for existing Argo CD 2.14.2 clusters. Argo CD is new in #104: `git grep -i argo` finds no Go file on main or on v1.1.0. The only #104 cluster on 2.14.2 is the lab, and each lab run installs fresh. Argo CD installs that Booty does not manage are out of scope.
- A Day-0 re-apply of a newer install.yaml over an existing Argo CD. The spike showed why this is dangerous (§7, E3).
- Changing Booty's applier, for example to send JSON bodies (§7).

## 3. Design

### 3.1 The Argo CD pin (`pkg/platform/bootstrap.go`)

Set `ArgoCDInstallVersion = "v3.6.7"`, and replace its comment:

```go
	// ArgoCDInstallVersion pins the Argo CD release that Day-0 installs and
	// that the self-managed argocd/kustomization.yaml renders
	// (core_manifests.go). It must be v3.6.0 or later: Booty's Applications use
	// ServerSideApply=true, and only 3.6+ diffs those with Server-Side Diff
	// instead of a compiled-in schema that lags Kubernetes (B14).
	ArgoCDInstallVersion = "v3.6.7"
```

`DefaultArgoCDInstallURL` (`bootstrap.go:41`) is built from the constant. So, with no other edit:
- the Day-0 fetch (`bootstrap.go:363`) installs v3.6.7 on a fresh cluster;
- `argocd/kustomization.yaml` (`core_manifests.go:34`) names the same URL in Git, so the self-managed `argocd` Application keeps v3.6.7 and never reverts it.

No other file pins an Argo CD version.

v3.6.7 meets the rest of #104's Argo CD setup as is (`synthesis.md` §2 rows S5–S15, confirmed in `verify.md`):
- Repositories use a declarative repository Secret, not argocd-cm.
- `server.insecure` is still a valid key.
- There is no RBAC or SSO config to migrate.
- Only `argocd_app_info` metrics are used.
- Status readers read only app-level sync and health.
- Day-0 and the `argocd` app already apply with SSA, which 3.3+ requires.
- Booty's applier accepts all 60 objects in the v3.6.7 install.yaml (sha256 `d66136c9…`).
- The probe names `argocd-application-controller` and `argocd-repo-server` are unchanged.
- Resource tracking moves to the `argocd.argoproj.io/tracking-id` annotation (3.0 default). No #104 code reads the old label for its own logic. Only the Z8 text in the lab plan and the lab spec needs updating (§6).

### 3.2 The metallb Application (`pkg/platform/templates.go`)

Add a metallb-only renderer after `renderMultiSourceWithDirApp`, and call it at `templates.go:149`. This follows the `renderDemocraticCSIApp` pattern (`storage_templates.go:77-90`): wrap the shared renderer, add a sync option, append a block.

```go
		files["argocd-apps/metallb.yaml"] = []byte(renderMetalLBApp(repoURL))
```

```go
// renderMetalLBApp renders the metallb Application. The chart ships a
// placeholder CA in the bgppeers CRD's conversion webhook, and MetalLB's
// controller (field manager "MetalLB") replaces it with its own CA at
// runtime. ignoreDifferences keeps that field out of the diff, so self-heal
// stops writing the placeholder back; RespectIgnoreDifferences makes every
// later sync apply the live CA instead. Only the CRD's first create applies
// the placeholder, which MetalLB then replaces.
func renderMetalLBApp(repoURL string) string {
	app := renderMultiSourceWithDirApp("metallb", "metallb-system", "https://metallb.github.io/metallb", "metallb", MetalLBChartVersion, repoURL, "metallb/values.yaml", "metallb/crs", "", false)
	app = strings.Replace(app, "      - ServerSideApply=true\n",
		"      - ServerSideApply=true\n      - RespectIgnoreDifferences=true\n", 1)
	return app + `  ignoreDifferences:
    - group: apiextensions.k8s.io
      kind: CustomResourceDefinition
      name: bgppeers.metallb.io
      jsonPointers:
        - /spec/conversion/webhook/clientConfig/caBundle
`
}
```

The rendered `argocd-apps/metallb.yaml` gains exactly 7 lines, at the end:

```yaml
    syncOptions:
      - CreateNamespace=true
      - ServerSideApply=true
      - RespectIgnoreDifferences=true
  ignoreDifferences:
    - group: apiextensions.k8s.io
      kind: CustomResourceDefinition
      name: bgppeers.metallb.io
      jsonPointers:
        - /spec/conversion/webhook/clientConfig/caBundle
```

**Why both parts.**
- `ignoreDifferences` alone stops the OutOfSync and the self-heal. But any full sync still applies the placeholder: the lab showed rv 48446 written at 04:21:47Z and restored by MetalLB 43 ms later (`e2/live.md` item 2).
- `RespectIgnoreDifferences=true` makes a sync copy the live value of each ignored path into the target before applying it (v3.6.7 `controller/sync.go:499-580`).
- On create there is no live object, so the target is applied as is. The CRD is created once with the placeholder, and MetalLB replaces it.
- With both parts, metallb stayed Synced/Healthy for 22 min with no automated sync. A forced full sync kept MetalLB's CA and the CRD generation, and a ConversionReview over TLS succeeded (`e2/live.md` C–D).
- That window ran with `skip-reconcile` on `homelab-apps` and with both parts applied by `kubectl patch`. The combination delivered from Git is untested live; L1–L7 (§5.5) test it (`e2/verify.md` row 14).

**Why it is scoped to this one object.**
- bgppeers is the only CRD in chart 0.14.9 with `strategy: Webhook`, and the only chart object with a `caBundle`. The chart's ValidatingWebhookConfiguration sets none.
- The entry names it with a jsonPointer, which is the shape tested live. Other apps are untouched.
- Rendering 490 files across five platform states shows that only `argocd-apps/metallb.yaml` changes, and only in states with a MetalLB pool.

### 3.3 How the change reaches clusters

- **Fresh install.** The gitops-seed step (`bootstrap.go:284-294`) commits the rendered repo. Day-0 installs v3.6.7. `homelab-apps` then creates the metallb Application with the fix already in it.
- **Existing cluster.** Booty writes the files to Git only when it re-renders: a bootstrap re-run (`handlePlatformBootstrapRequest` in `pkg/server/platform.go`), or `SyncConfigToGitOps` after a promotion (`handlePlatformPromoteRequest`) or a settings change (`handlePlatformConfigRequest`).
  - The write is three-way (`pkg/gitea/sync.go:75-85`). A file is skipped, and the skip is only logged (`bootstrap.go:523-525`), when it:
    - was edited by Renovate or an operator, or
    - is missing from the baseline.
  - The changed `argocd/kustomization.yaml` and `metallb.yaml` land in one Gitea commit.
  - A live `kubectl patch` of the Application does not stick: `homelab-apps` re-applies `syncOptions` from Git within 2.4 s (`e2/live.md` item 3).
- **Renovate afterwards.**
  - The in-cluster Renovate's regex manager tracks `argoproj/argo-cd` in `argocd/kustomization.yaml` (`templates.go:332-340`). It opens `needs-plan` PRs with automerge off, after a 3-day minimum release age.
  - The deploy-watchdog never reverts `argocd` or `metallb` (`defaultNoAutoRevert`, `pkg/renovate/watchdog.go:31-43`, checked at `:162`).
  - Renovate's `argocd` manager edits only `targetRevision` in `metallb.yaml`, so the ignore entry survives a chart bump.

## 4. Tests

The tests go in `pkg/platform`, in TDD order. No golden file covers Application YAML, so no golden changes. Existing tests keep passing:
- `TestCoreAppsAdoptDayZeroManifests`, which follows the constant;
- the metallb assertions in `templates_test.go` (`TestRenderGitOpsRepoModes`, `:38`, `:72`, `:103`);
- `e2e/homelab_e2e_test.go`;
- the lab's `TestExpectedApps`.

| # | Test | File | Asserts | Before → after |
|---|---|---|---|---|
| 1 | `TestArgoCDInstallVersionUsesServerSideDiff` | `bootstrap_test.go` | `ArgoCDInstallVersion` matches `^v(\d+)\.(\d+)\.(\d+)$` (no prerelease). Its major.minor is ≥ 3.6. `DefaultArgoCDInstallURL` contains `/<version>/manifests/install.yaml` | fail on v2.14.2 → pass |
| 2 | `TestRenovateTracksArgoCDInstallVersion` | `templates_test.go` | Renders the repo and decodes `renovate.json`'s `customManagers`. Requires that `fileMatch` matches `argocd/kustomization.yaml`, that `matchStrings[0]` compiles with Go's `regexp` and extracts `currentValue` = `ArgoCDInstallVersion` from the rendered kustomization, and that the dependency is `argoproj/argo-cd` with datasource `github-releases` | pass → pass (characterization) |
| 3 | `TestMetalLBAppIgnoresInjectedCABundle` | `templates_test.go` | Decodes the rendered `metallb.yaml` into a typed struct. `syncOptions` equals `[CreateNamespace=true ServerSideApply=true RespectIgnoreDifferences=true]`. `automated.prune` and `automated.selfHeal` are still true. `ignoreDifferences` deep-equals the single entry of §3.2 | fail → pass |
| 4 | `TestMetalLBChartCABundlesAreIgnored` | `templates_test.go`, using `helmTemplate`/`findObject` (`helm_render_test.go`) | Renders chart `metallb` at `MetalLBChartVersion` with Booty's values. Every ignore entry names a rendered object whose pointer resolves to a non-empty value. Every chart object with a `caBundle` at any depth is covered by an entry | fail → pass. Skips with `-short`, without helm, or offline |
| 5 | `TestOnlyMetalLBIgnoresDifferences` | `validate_test.go` | Uses `fleetState()` (`fleet_test.go:10`) with these enabled: a MetalLB pool, Prometheus monitoring, the Postgres Gitea DB, fleet telemetry, image checks, backups, and storage with a dataset and a zvol. That state renders 23 Applications. No `argocd-apps/*.yaml` other than metallb contains `ignoreDifferences` or `RespectIgnoreDifferences`, and at least 20 other Applications are checked | pass → pass. Fails if the option is put in the shared renderer |

Tests 1–2 go with the pin commit, and tests 3–5 with the metallb commit. `e2/ref/e2.patch` holds a working version of tests 3–5. Both its red and its green runs were reproduced (`e2/verify.md` rows 5–7).

## 5. Acceptance

1. **#104 local gate**, the CI-parity suite, is green:
   - `make generate-check`;
   - `go test . ./cmd/... ./pkg/... -race -timeout=5m`, with helm on PATH so that test 4 runs;
   - `go test -tags=e2e -timeout=5m ./e2e`, with the UI built;
   - `go vet` for the default, `e2e`, `lab`, `live` and `zfsintegration` tags;
   - `gofmt -l` is empty;
   - golangci-lint v2.15.0 for the same five tag sets.
2. **#104 CI** is green after the push, which needs the maintainer's yes (§6).
3. **Lab phase 1**, rerun from `checkpoints/phase0` with the merged fix, ends in `Result: PASS` with this tally:
   - phase 1: 23 items = pass 19, skip 0, xfail 4;
   - run: 30 = pass 19, skip 7, xfail 4.

   The xfail ledger is as §6 leaves it.

   **Corrected on 2026-12-23.** The approved tally was phase 1 = pass 15, skip 2, xfail 6, and run = pass 15, skip 9, xfail 6. It assumed that B15 broke `argo-apps-healthy` and `alertmanager-proxy`, and that `argo-adoption` and `ui-alerts` skipped (§6.5).
4. **In-scope checks in that run**, on node1 with `k0s kubectl`. They are saved in `b14-checks/` inside the PASS run's directory (`<state>/runs/<run>/b14-checks/`), one file per check.
   - No Application condition mentions `terminatingReplicas`.
   - The `argocd` Application is Synced/Healthy on the fresh v3.6.7. If it is not, that is a B14 finding, fixed under B14.
   - `homelab-apps` is Synced.
   - The images are argocd v3.6.7, dex v2.46.0 and redis 8.10.1.
   - The repo-server is not stuck in Init:Error.
   - Synced resources carry `argocd.argoproj.io/tracking-id`.
5. **metallb checks L1–L7**, in this order, in the same run:

   | # | Check | Pass |
   |---|---|---|
   | L1 | The Application spec came from Git | `syncOptions` = `[CreateNamespace=true, ServerSideApply=true, RespectIgnoreDifferences=true]` and the single ignore entry. The spec is owned by `argocd-controller`; there is no `kubectl-patch` manager |
   | L2 | Status | Synced/Healthy, no conditions, and every `.status.resources[]` entry is Synced |
   | L3 | Sustained: poll every 60 s for ≥ 11 min | Every poll is Synced. The CRD's `metadata.generation` and the app's `.status.operationState.startedAt` are the same at the start and the end |
   | L4 | The CA is MetalLB's | Manager `MetalLB` owns `f:caBundle`. The caBundle is not 2616 characters long (the placeholder's length), and its sha256[:12] is not `0b6b15fa2896` |
   | L5 | One forced full sync (`POST /api/v1/applications/metallb/sync`, `{"prune":false}`), after L3 | The operation's syncOptions include `RespectIgnoreDifferences=true`. The CRD generation and the caBundle hash are unchanged. `argocd-controller` and `MetalLB` both own `f:caBundle`. The app returns to Synced/Healthy |
   | L6 | Alerts, ≥ 30 min after metallb first turned Synced | Booty's `/alerts/active` has no `ArgoAppOutOfSync` with `name=metallb`. As a positive control, the alert for `monitoring` (B15) is present |
   | L7 | Controller log | After the initial create syncs, no metallb `Initiated automated sync` line |

## 6. Delivery

1. **Commits on `feat/homelab-platform`**, each signed off (`-s`) and ending with the Co-Authored-By trailer:
   - `fix(platform): pin Argo CD v3.6.7 (B14)`, with tests 1–2;
   - `fix(platform): keep MetalLB's injected CA out of the metallb app's diff and syncs (B14)`, with tests 3–5.
2. **Local gate** (§5.1).
3. **Push.** Ask the maintainer before pushing to #104. After the push, watch CI and fix any failure.
4. **Merge into the lab.** Merge `feat/homelab-platform` into `feat/homelab-lab` (`--no-ff --signoff`). The lab's PR SHA is the merge-base, so `resume` upgrades booty and bootyctl on the nodes in place. Expect `upgrade in place: PR 1425c690f435184f1d62e5ae976297d88ff50f1e -> <full fix sha>` (the lab prints full SHAs).
5. **Diagnostic run.** Run the lab as `docs/lab.md` shows:
   - run `sudo -v`;
   - start the `sudo -n -v` keep-alive loop;
   - then run `hack/lab/lab down && hack/lab/lab run --from 1`.

   Keep all six B14 entries, so each fixed item reports `unexpected-pass`. This run fails by design.

   | Item | Result in the run | Ledger action |
   |---|---|---|
   | envoy-vip | unexpected-pass. platform-ca then runs for the first time | delete the entry |
   | gitea-db-postgres-rejected | unexpected-pass | delete the entry |
   | adguard | unexpected-pass | delete it; if it fails, triage it as a lab bug, a #104 defect or a flake |
   | argo-apps-healthy | unexpected-pass. B15's file is not in Git yet (§1.3) | delete the entry |
   | alertmanager-proxy | unexpected-pass. B15's file is not in Git yet (§1.3) | delete the entry |
   | velero | fails: node-agent (B16) | re-point to B16 |
   | argo-adoption | fails on a lab bug, on its first live run: the Job controller's cleanup of a failed kured-uncordon CronJob run (§8) counted as a delete event. The adoption itself was clean | none. A `fix(lab)` leaves CronJob runs' pod cleanup out of the delete check |
   | ui-alerts | skips on a lab bug: `alertmanager-proxy` never recorded its pass | none. A `fix(lab)` records the pass |

   Any other outcome is triaged before the ledger changes.

   **Corrected on 2026-12-23.** The run (`<state>/runs/20261223T232310Z`) printed `**Result: FAIL** (6 of 23 items failed)`: five unexpected-pass and one fail (argo-adoption), with pass 12, skip 1 (ui-alerts) and xfail 4. The approved table expected `argo-apps-healthy` and `alertmanager-proxy` to fail on B15 and be re-pointed to it, and had no rows for `argo-adoption` and `ui-alerts`, which were to skip behind them. Nothing in the run pointed at B14, so it was not repeated.
6. **Ledger.** One commit per xfail edit, then `go test ./e2e/lab/labtest/ -run TestRepoXFailLoads -count=1`. Then the two lab fixes of §6.5, each a `fix(lab)` commit with its unit tests, and two `test(lab)` review follow-ups that tighten those tests (`TestDeleteEvents` and the `need()` guard). The ledger keeps four phase-1 entries: Z2, B5, Z3 and B16.

   **Corrected on 2026-12-23.** The approved step had only the ledger commits; the lab fixes and their test follow-ups came after the diagnostic run (§6.5).
7. **Pass run.** Rerun the same commands until `Result: PASS`. The run takes a new `checkpoints/phase1`; then `hack/lab/lab prune --keep 3`. Check that phase 1 has 23 items and that these end as listed:

   ```
   up-join-zfs-label=xfail/Z2 spegel-healthy=xfail/B5 default-image-not-latest=xfail/Z3 velero=xfail/B16
   ```

   Every other phase-1 item must pass, including `argo-adoption` and `ui-alerts`, which run live in full for the first time. Record §5.4 and L1–L7 as the run's evidence. L6's positive control waits for the monitoring alert, which fires 30 min after the last change to monitoring's `argocd_app_info` labels. In the diagnostic lab it fired at 2026-12-24T00:18:03Z, 38 min after monitoring went OutOfSync.

   **Corrected on 2026-12-23.** The approved list also had `argo-apps-healthy=xfail/B15 alertmanager-proxy=xfail/B15 argo-adoption=skip/ ui-alerts=skip/`.
8. **Lab amendments,** recorded with the lab's implementation plan:
   - `docs/lab.md`'s xfail table has no B14 rows. Replace the `phase1/coredns-addon` B6 row with `phase1/velero` B16. In its checklist table, row 26's note drops B6 (CoreDNS) and keeps B5 (Spegel), and row 39's empty note (Velero) names B16.
   - The sign-off run's totals: 157 items = pass 133, skip 1, xfail 23.
   - The sign-off's defect list and hand-off table drop B6 and add B16. "26 entries naming 18 defects" stays.
   - The lab plan's defect table: replace the B6 row with B16 (`phase1/velero`). "26 entries" stays.
   - The lab spec's defect table (Appendix A): add B14, B15 and B16. The B15 line names its trigger (§1.3). The lab spec's §5.2 names velero (B16) where it named CoreDNS (B6).
   - The Z8 text in the lab plan's phase 5 and `docs/lab.md` steps, in the lab spec's M0 Z8 row and in its Appendix A Z8 line. Argo CD 3.x tracks resources with the `argocd.argoproj.io/tracking-id` annotation, so find the owner by the configured tracking method (the annotation by default), not by `app.kubernetes.io/instance`. Neither 2.14.2 nor 3.6.7 writes `argocd.argoproj.io/instance`.
   - Phase 2's xfail entries go after the last phase-1 entry (already noted; B6 is gone).
   - Phase 1 counts as done after the PASS run.

   **Corrected on 2026-12-23.** The approved list also added `phase1/argo-apps-healthy` and `phase1/alertmanager-proxy` under B15 to these tables. Its totals were 157 = pass 129, skip 3, xfail 25, with 28 entries naming 19 defects. With no B15 entry and no phase-1 skip, every count is the plan-time count plus the three var-lib items of the install-layout change, and B16 takes B6's place. The approved list did not fill row 39's note.

## 7. Risks

| Risk | Handling |
|---|---|
| **Downgrade through the self-managed app (E3).** In the spike, a v3.6.7 applied ahead of Git was reverted to v2.14.2 by the `argocd` app, and the mixed SSA field managers left the repo-server in Init:Error | One constant moves Day-0 and Git together (§3.1). Never `kubectl apply` a newer install.yaml than Git names. `BOOTY_ARGOCD_INSTALL_URL` (`pkg/server/platform.go:211`) must point at the same version as the constant |
| **Fields left behind by `booty`.** Day-0 applies install.yaml as the field manager `booty`, so every later Argo CD bump is an in-place upgrade. A field that upstream drops stays owned by `booty` and lingers (E4: `ARGOCD_SERVER_LOGIN_ATTEMPTS_EXPIRATION`) | Watch for it on Renovate bumps. A Day-0 manager handoff would be separate hardening |
| **Helm 4.3.3 rejects remote JSON-schema `$ref`** (3.6.6+) | The charts the lab deploys all rendered. Not yet rendered under 4.3.3: democratic-csi, snapshot-controller, flightctl, fleet-telemetry, trivy, dex and catalog charts. If one fails, set per-app `helm.skipSchemaValidation` in a separate change |
| **Validating webhooks take part in the 3.6 diff** | While a webhook pod is down, for example during a kured reboot, an app can briefly show a diff error |
| **CronJob health (3.2).** A CronJob that has succeeded once and then fails turns its app Degraded. Degraded kured or descheduler can make the watchdog auto-revert a Renovate commit | A never-succeeded CronJob stays Healthy, so the failing kured-uncordon cannot trigger this. See §8 for the failing Jobs |
| **Open Server-Side Diff issues** (#29253, #29921, #31180, #26619, #27625) | homelab-apps and every app were Synced on 3.6.7. Escape hatch: per-app `ServerSideDiff=false`, which the two democratic-csi Apps use for defect Z5 because the server-side dry run rejects a changed StorageClass reclaimPolicy (argo-cd#29348). |
| **Applier body size.** The ApplicationSet CRD patch is about 2.84 MB, roughly 9.6% under the apiserver's 3 MiB limit | A later Argo CD could break Day-0. Sending JSON bodies is separate hardening |
| **RespectIgnoreDifferences normalization fails.** metallb syncs fail outright if Argo's schema lookup or normalization errors (`controller/sync.go:311-323`; upstream #26588, #30674) | It would show as a failed sync or OutOfSync, the same alert as E2 |
| **Fresh create writes the placeholder once** | MetalLB injects its CA within milliseconds, and Booty renders no BGPPeers |
| **Manual sync with its own syncOptions.** A UI or CLI sync that omits RespectIgnoreDifferences writes the placeholder once | Booty never triggers Argo CD syncs; MetalLB restores the CA in milliseconds |
| **CA rotation** | SSA co-ownership lets MetalLB's Update take the field back. Untested |
| **A future chart adds a conversion CRD, or drops bgppeers's webhook** | Test 4 fails on Booty's own chart bumps. In-cluster bumps are `needs-plan`, and the symptom (OutOfSync plus `ArgoAppOutOfSync`) is visible |
| **Existing clusters skip the metallb file** if it was edited or is missing from the baseline | The skip is only logged. No existing #104 cluster exists outside the lab |

## 8. Related defects found on the way (not fixed here)

- **B15 (new).** The AlertmanagerConfig `booty-receivers` renders `spec.route.routes: null` when no receiver is enabled (`pkg/alerts/manager.go:348`). The CRD rejects it, so the monitoring app is OutOfSync with a SyncError. It gets its own spec and plan.
  - Booty commits the file only through `SyncAlertmanager` (`pkg/alerts/manager.go:457-497`, with a Gitea token): on the first settings change (`pkg/server/platform.go:714`), promote (`:111`) or receiver change (`manager.go:189`, `:208`) after bootstrap. The seed commit does not have it.
  - In phase 1 the trigger is `phase1/velero`'s `platform backups --enable`, then `phase1/fleet-promote`. In the diagnostic run, velero's POST went out at 23:36:40Z, Gitea committed the file at 23:36:41Z, monitoring went OutOfSync at 23:39:55Z, and its sync ended Failed at 23:46:44Z. fleet-promote's POST at 23:46:42Z made no new commit, because the file was unchanged and Gitea's UpsertFiles skips unchanged content (`pkg/gitea/client.go:296`, `:328`).
  - `argo-apps-healthy` (passed about 23:27:42Z) and `alertmanager-proxy` (23:36:38.9Z) run before velero, so no phase-1 item fails on B15. That holds only because of item order.
  - The first lab item it breaks is `phase7/enable-telemetry`, which waits on monitoring.

  **Corrected on 2026-12-23.** The approved text said B15 blocks `argo-apps-healthy`, `alertmanager-proxy` and, after it, `ui-alerts`. In the diagnostic run both passed, and `ui-alerts` skipped on a lab bug, not on B15 (§6.5).
- **B16 (new).** The velero node-agent DaemonSet crash-loops on v3.6.7 (BackOff). On 2.14.2 it was already unavailable ("0 of 2 updated pods are available"). The velero app stays Progressing, and `phase1/velero` fails. It needs triage, then its own spec and plan.
  - The diagnostic run confirmed it. Both node-agent pods exit with "An error occurred: unexpected directory structure for host-pods volume, ensure that the host-pods volume corresponds to the pods subdirectory of the kubelet root directory".
  - Likely cause, for B16's spec to confirm: the node-agent mounts hostPath `/var/lib/kubelet/pods`, but k0s's kubelet root is `/var/lib/k0s/kubelet` (`pkg/platform/storage_templates.go:25`), and Booty's velero values set no node-agent pod path (`pkg/platform/addons_templates.go:251-252`).
- **Noted, no ID yet.** The maintainer decides later.
  - On Kubernetes 1.36, no BGPPeer can be created with metallb 0.14.9's CRD (`spec.myASN ... must be of type integer with format int32`). Booty configures L2 only.

**Corrected on 2026-12-23.** The B16 entry now quotes the node-agent's error from the diagnostic run and its likely cause, and the kured-uncordon line says how its runs tripped `phase1/argo-adoption`.

**Corrected on 2026-12-26.** The kured-uncordon note (B17) and the deploy-watchdog/descheduler note (B20) are gone from §8: B17 and B20 are fixed, and no captured run showed a deploy-watchdog failure. The references to §8 at §6.5 and §7 are kept as history.
