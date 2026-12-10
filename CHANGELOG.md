# Changelog

Newest first. What to do before an upgrade is in [Upgrade](docs/guide/upgrade.md), in the section each entry links.

## v1.8.0 (2026-12-10)

[Release](https://github.com/takodotid/tack/releases/tag/v1.8.0) · [Upgrade from v1.7.1](docs/guide/upgrade.md#v171-to-v180)

- `tack hibernate SITE` and `tack rehydrate SITE`: runs at one site that stop the workload there, so that Flux keeps it stopped, and start it again. They hibernate the Cluster and pause the Pooler through CloudNativePG's API, and check after a Flux reconcile that both stayed.
- A site-loss plan names `tack hibernate` for an old site that answers and is not hibernated.
- A run makes every site but the new primary's stream from the new primary: it sets `spec.replica.source` with `spec.replica.primary`, live and in Git. A replica no longer follows a returning old primary past the fork, and two replicas no longer stream from each other.
- A planned switchover is refused when a site's Cluster names the target in `spec.externalClusters` with no connection, object store or plugin to take WAL from. A site-loss plan warns.
- A planned switchover to a site left to rebuild counts its member as rebuilt only when created 10 s or more after the earlier run started.
- [What fencing does](docs/operations.md#what-fencing-does) says which changes by hand Flux undoes.

## v1.7.1 (2026-12-02)

[Release](https://github.com/takodotid/tack/releases/tag/v1.7.1) · [Upgrade from v1.7.0](docs/guide/upgrade.md#v170-to-v171)

- A push that the remote refuses, such as by a branch rule, stops the run with `GitPushRefused`, not `StepFailed` ([Stop reasons](docs/runbooks/stop-reasons.md#gitpushrefused)).
- Built with Kubernetes client v0.37.3, controller-runtime v0.25.3, and Flux's kustomize v1.46.0 and ssa v0.86.0.

## v1.7.0 (2026-11-24)

[Release](https://github.com/takodotid/tack/releases/tag/v1.7.0) · [Upgrade from v1.6.x](docs/guide/upgrade.md#v16x-to-v170)

- The plan shows each replica's WAL position and replay lag. A site-loss plan refuses a target behind another replica that answers, unless `--accept-behind` is passed.
- With the opt-in replay-time query, a site-loss plan says up to which commit the target's data reaches, and the ledger keeps it in `status.fork.lastCommit`.
- A site-loss run records the fork point and the old primary's WAL archive. With `cnpg.snapshot`, it snapshots the old primary before the rebuild.
- A planned switchover is refused when two sites archive WAL to one destination. After each promotion, the run checks that the new primary archives WAL.
- The ledger records when writes stopped and came back, and each step's earlier attempts. In a planned run, the wait for the promotion stops when replay stands still.
- `-o json` wherever `-o yaml` exists. Colour, symbols and tables on a terminal only. `tack completion` for bash, zsh, fish and PowerShell.
- The documentation site, [tack.tako.id](https://tack.tako.id).

## v1.6.0 (2026-11-12)

[Release](https://github.com/takodotid/tack/releases/tag/v1.6.0) · [Upgrade from v1.5.x](docs/guide/upgrade.md#v15x-to-v160)

- Tack obtains each site's credentials first, one credential plugin at a time. A site whose credentials cannot be obtained never counts as lost.
- A planned switchover is refused when a site's Cluster does not name the target in `spec.externalClusters`. A site-loss plan warns.
- `tack prune` deletes a run with a `Rebuild` follow-up once that member was created again, and keeps runs that the clocks cannot order.
- `kubectl get sfo` shows the TakenOverBy column.
- The chart's notes show `crds.install` and `crds.keep`, and warn while `crds.keep` is `false`.

## v1.5.0 (2026-11-12)

[Release](https://github.com/takodotid/tack/releases/tag/v1.5.0) · [Upgrade from v1.4.x](docs/guide/upgrade.md#v14x-to-v150)

- Each run holds a Lease. `tack abandon` and `tack run --take-over` refuse a run that a process may still run, unless `--force` is passed.
- A read that fails for a moment after a site's check is tried again. A read error at another site no longer stops a step.
- A `dev` build refuses a ledger that a release wrote.
- A `kubeContext` that YAML reads as other text, such as `on`, must be quoted.
- Run and step messages are cut to 8 KiB in the ledger.

## v1.4.0 (2026-11-10)

[Release](https://github.com/takodotid/tack/releases/tag/v1.4.0) · [Upgrade from v1.3.x](docs/guide/upgrade.md#v13x-to-v140)

- `tack prune` deletes the ledgers of old runs and keeps the newest `--keep`.
- `kubectl get sfo` shows the Abandoned column.

## v1.3.1 (2026-11-05)

[Release](https://github.com/takodotid/tack/releases/tag/v1.3.1) · [Upgrade from v1.3.0](docs/guide/upgrade.md#v130-to-v131)

- `tack status -f` names each site that gave no answer and exits with code 1. Every other search for runs names the sites it left out.
- `tack abandon` lists the held objects as the ledger records them.

## v1.3.0 (2026-11-05)

[Release](https://github.com/takodotid/tack/releases/tag/v1.3.0) · [Upgrade from v1.2.x](docs/guide/upgrade.md#v12x-to-v130)

- `tack abandon` marks a run that must never go on. `--take-over` may be repeated.
- The ledger keeps a history of each change of state, with the tack version and the user, and each write creates an Event. `kubectl get sfo` shows the Reason column.
- Each release signs `SHA256SUMS` and the chart, attests every asset, and has an SBOM per archive. Only a signed tag on `main` with green CI publishes.
- Messages link the docs at the release's tag.
- The chart can create the operators' roles.
- Ledgers are listed in pages, and sites are checked at once.

## v1.2.1 (2026-11-05)

[Release](https://github.com/takodotid/tack/releases/tag/v1.2.1) · [Upgrade from v1.0.x or v1.1.x](docs/guide/upgrade.md#v10x-or-v11x-to-v12x)

- Before the promotion, a run reads every other site, and stops with `FencedSiteIsPrimary` when one answers as primary.
- Creating a ledger never replaces another, so two runs started in the same second no longer collide.
- `tack resume` of a run that cannot resume refuses before it asks, with exit code 1.

## v1.2.0 (2026-11-04)

[Release](https://github.com/takodotid/tack/releases/tag/v1.2.0) · [Upgrade from v1.0.x or v1.1.x](docs/guide/upgrade.md#v10x-or-v11x-to-v12x)

- Only a check that gets no answer counts toward a lost site. A configuration or credential error never does.
- A site is known by its cluster's `kube-system` UID, and a context that reaches another cluster stops the run with `SiteMismatch`.
- A run that another run took over never resumes.
- The ledger's first status, with the `Rebuild` follow-up, is written before any step, in a write that an interrupt does not cancel.
- `tack run` reads the sites again after the operator confirms.
- An `http` or `https` Git URL that holds a user is refused.

## v1.1.3 (2026-11-04)

[Release](https://github.com/takodotid/tack/releases/tag/v1.1.3) · [Upgrade within v1](docs/guide/upgrade.md#upgrade-within-v1)

- Each `tack run` and `tack resume` reads a deferrable site before its first step that is not `Succeeded`. A site that answers as primary without `--fence` stops the run with `FencedSiteIsPrimary`.

## v1.1.2 (2026-11-04)

[Release](https://github.com/takodotid/tack/releases/tag/v1.1.2) · [Upgrade within v1](docs/guide/upgrade.md#upgrade-within-v1)

- `tack plan` and the searches for runs check a site up to 3 times before they count it unreachable.

## v1.1.1 (2026-11-04)

[Release](https://github.com/takodotid/tack/releases/tag/v1.1.1) · [Upgrade within v1](docs/guide/upgrade.md#upgrade-within-v1)

- A site-loss run no longer waits in Hold for a Git fetch.
- `tack run` and `tack resume` check a site again before they count it unreachable.
- The plan's summary shows the current timeline.

## v1.1.0 (2026-11-02)

[Release](https://github.com/takodotid/tack/releases/tag/v1.1.0) · [Upgrade within v1](docs/guide/upgrade.md#upgrade-within-v1)

- Windows builds for amd64 and arm64: a `.zip` with `tack.exe`.

## v1.0.0 (2026-11-02)

[Release](https://github.com/takodotid/tack/releases/tag/v1.0.0) · [Upgrade from v0.1.x](docs/guide/upgrade.md#upgrade-from-v01x)

- The CRD serves and stores `failover.tako.id/v1`, and still serves `v1alpha1`, deprecated.

## v0.1.1 (2026-10-27)

[Release](https://github.com/takodotid/tack/releases/tag/v0.1.1)

- A Helm chart for the CRD at `oci://ghcr.io/takodotid/charts/tack`, with `crds.install` and `crds.keep`.

## v0.1.0 (2026-10-27)

[Release](https://github.com/takodotid/tack/releases/tag/v0.1.0)

- The first release: `tack plan`, `run`, `resume` and `status`, the SiteFailover ledger, CloudNativePG support, the Flux hold and release, the Git change, break-glass when Git is down, and the routing check through Strait.
