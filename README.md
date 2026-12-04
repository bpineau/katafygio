# Katafygio

[![CI][ci-badge]][ci]

[ci-badge]: https://github.com/bpineau/katafygio/actions/workflows/ci.yml/badge.svg
[ci]: https://github.com/bpineau/katafygio/actions/workflows/ci.yml

Katafygio watches Kubernetes configuration and saves human-readable YAML as objects change. It
discovers new resource types, including CRDs installed while it is running. It can keep files on
disk, commit them to a local repository, or push them to a remote using native Git.

## Quick start

Preview a cluster, take a one-time filesystem snapshot, or continuously publish a namespace. Use
a separate directory for each archive.

```sh
katafygio --context kind-katafygio --dry-run --local-dir ./preview
katafygio --context kind-katafygio --dump-only --no-git --local-dir ./snapshot
katafygio --context engineering --namespace payments --local-dir ./payments \
  --git-url ssh://git@git.example.org/platform/payments.git --commit-interval 5m
```

Continuous mode writes files as changes are reconciled. The first automatic commit is due one
interval after startup. New events do not postpone it. Each commit contains the net changes
since the previous batch. An idle interval or a fully reverted change produces no commit. The
default interval is 10s. Rapid intermediate states may coalesce. A remote outage leaves commits
in the local repository and delivery retries independently. A rejected non-fast-forward push
requires the operator to resolve the divergence.

Use a persistent directory and one writer per archive. On shutdown a pending interval stays in
the worktree until the next run. A one-time Git dump commits and, if configured, pushes before
returning success. A partial dump exits with an error. Volume contents are outside the archive.

## What gets archived

The default `quiet` profile omits these resources before opening a watch:

- Events, Leases and LeaseCandidates.
- Endpoints, EndpointSlices, ReplicaSets and ControllerRevisions.
- VolumeAttachments, CSIStorageCapacities and ResourceSlices.
- Pod and Node usage from `metrics.k8s.io`.

These rules apply to the built-in API groups. A CRD named `events` in another group remains
eligible. Use `--include-kind endpoints` to capture manually managed Endpoints. The CLI lists
the qualified defaults under `--exclude-kind` in `--help`.

Standalone Pods are included. Objects with an owner reference are skipped unless you set
`--exclude-having-owner-ref=false`. Core Secrets require `--include-secrets`, including Secrets
that store Helm releases.

The archive retains ConfigMap data, RBAC rules, labels, finalizers and user annotations. It
omits status, API bookkeeping, lifecycle timestamps and kubectl's last-applied configuration. On
the relevant built-in kinds it also omits leader-election records, endpoint update timestamps,
Deployment revision and replica counters, and volume binding annotations written by controllers.
Configuration that drives behavior, such as a selected storage node or a rollout restart, is
retained.

Use `--only-kind` for an allowlist that matches a restricted service account. Resource rules
accept a plural, singular, kind, short name or a qualified name such as `deployments.apps`. An
explicit `--exclude-kind` takes precedence. Further limit selection with `--namespace`, a
server-side `--filter` label selector, `--exclude-namespaces` regexes or `--exclude-object
configmap:kube-system/leader-elector`. Use `--exclude-helm-releases` for Helm releases stored in
ConfigMaps. Other Helm-managed objects stay eligible. Namespace mode omits cluster-scoped
resources. Use `--dry-run` to see per-resource selection counts and a sample of pending file
changes against a local archive.

Katafygio lists and watches through controller-runtime. Slow initial lists continue across
discovery cycles while other types reconcile from the informer cache. Reconnects, discovery and
informer resync are internal. A missing API, including a CRD removed while Katafygio is stopped,
leaves its saved manifests in place. If that API returns, a successful initial list reconciles
the saved keys with the new contents.

## Layout and migration

A namespaced ConfigMap named `settings` in `payments` is written to
`namespaces/payments/core/configmaps/settings.yaml`. Cluster-scoped resources use
`cluster/<group>/<resource>/<name>.yaml`. Names with special characters are encoded. The
`.katafygio` directory records the source identity and individual file ownership. Keep it with
the manifests when moving or cloning the archive. Only owned paths participate in cleanup and
commits.

For a v0.8 archive, first run a preview on a copy of the old worktree. Review the proposed paths
and exclusions, then use `--adopt-existing` to retain matching legacy filenames. Each adopted
manifest must identify the expected group, kind, namespace and name. Old files for objects no
longer present remain unowned. After adoption, run `--dry-run --migrate-layout` to preview
renames, then `--migrate-layout` to record the layout change in a separate commit. Supply the
same selection and directory on both commands. When an existing archive's selection changes,
preview the result before passing `--accept-scope-change`. A destination bound to another source
is rejected. Cluster mode uses the UID of the `kube-system` namespace. Namespace mode records
the UIDs it can read from the namespace and its `kube-root-ca.crt` ConfigMap. A subsequent run
must match at least one recorded UID. For an older archive, run once with access to both
objects before revoking access to its original UID.

`--profile legacy` restores the broad historical resource and owner selection. Secret payloads
always require explicit opt-in. The old Helm chart also excluded ReplicaSets, Endpoints and
Events. Remove the obsolete informer resync option from scripts, environment and values. Logs
are structured JSON on stdout or stderr. Replace syslog configuration with your deployment's log
forwarding.

## Configuration and installation

Flags override `KF_*` environment variables, which override the YAML configuration. For example,
`KF_COMMIT_INTERVAL=5m` corresponds to `commit-interval: 5m`. Supply a file with `--config`.
Kubernetes authentication supports in-cluster credentials, `KUBECONFIG`, `--kubeconfig` (alias
`--kube-config`), `--context` and credential exec plugins available on the host. Configure Git
credentials through SSH or an HTTPS credential helper. Keep URLs free of tokens. Run `katafygio
--help` for the full flag reference. [Sample configuration](assets/katafygio.yaml)

Install a binary from GitHub Releases or the Homebrew tap with `brew install
bpineau/tap/katafygio`. The [Homebrew tap](https://github.com/bpineau/homebrew-tap) tracks
published stable releases and tests its bottles on macOS and Linux. The release workflow
publishes container images to GHCR. Docker Hub and Quay carry the historical images. The Helm
chart supports a persistent volume, restricted RBAC and existing authentication Secrets. [Releases](https://github.com/bpineau/katafygio/releases) ·
[Helm chart](assets/helm-chart/katafygio/README.md)

Set `--healthcheck-port` to expose `/healthz`, `/readyz` and Prometheus metrics at `/metrics`.
Readiness reports discovery and initial informer synchronization. Use
`katafygio_yaml_encodes_total` and `katafygio_file_writes_total` to check whether cluster
activity reaches storage. Metrics also report storage latency, informer registration failures by
resource, and the last successful commit and push. The legacy `/health` URL remains available.

## Development

Install Go 1.27 or newer, golangci-lint v2.15.0 and ShellCheck to run the same checks as CI.

```sh
make verify       # Go vet, lint, formatting, module consistency, workflows and shell scripts
make coverage     # race tests, 80% statement coverage gate and coverage.html
make vulncheck    # known vulnerabilities reachable from application code
make e2e          # isolated kind cluster, Helm deployment and Git over SSH
```

Set `KUBEBUILDER_ASSETS` to an envtest directory containing a Kubernetes 1.37 API server and
etcd to include the live CRD discovery tests. The end-to-end target requires Docker, kind,
kubectl and Helm. To replay a burst of synthetic status updates, run:

```sh
go test -timeout 2m ./internal/archive -run '^$' -bench BenchmarkChurn -benchmem
```

Pull requests include a downloadable HTML coverage report in their CI summary. Successful builds
of `master` publish the [coverage report][coverage] on GitHub Pages.

The controller passes normalized documents and stable keys to an archive sink. The filesystem
sink owns YAML serialization and file ownership. The Git sink adds batching and remote delivery.
Controller tests also use an in-memory sink.

[coverage]: https://bpineau.github.io/katafygio/coverage/
