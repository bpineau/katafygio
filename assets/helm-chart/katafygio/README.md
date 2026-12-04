# Katafygio Helm chart

The chart runs one Katafygio writer and stores its Git worktree on a persistent volume claim
(PVC). During an upgrade, the `Recreate` strategy stops the old Pod before starting its
replacement. Give each installation its own archive directory and Git branch.

```sh
helm repo add katafygio https://bpineau.github.io/katafygio
helm repo update
helm install archive katafygio/katafygio --namespace archive --create-namespace
```

The controller updates files as objects change and commits every `10s` by default. To change
the interval, set `commitInterval` to a positive Go duration such as `5m`. The readiness probe
uses `/readyz` and the liveness probe uses `/healthz`.

## Git credentials

Set `gitUrl` to keep a copy of the archive outside the cluster. Use a URL without credentials.
To start from an existing remote history, configure the remote at installation time and mount an
empty directory for the clone. Adding a remote to an existing local worktree publishes its local
branch and history.

For SSH, create a Secret in the Helm release namespace with a deploy key and a `known_hosts`
file. Verify the Git server's public host key or fingerprint with its administrator. The chart
enables strict host verification. It also excludes the selected SSH or HTTPS Secret from the
archive, including when `includeSecrets` is enabled. On an existing installation, review this
change to the archive's selection before applying the upgrade below.

```sh
kubectl -n archive create secret generic git-deploy-key \
  --from-file=id_key=./deploy-key --from-file=known_hosts=./known_hosts
helm upgrade archive katafygio/katafygio -n archive --reuse-values --wait \
  --set-string gitUrl=ssh://git@git.example.org/archives/cluster.git \
  --set-string gitSshSecret=git-deploy-key --set acceptScopeChange=true
helm upgrade archive katafygio/katafygio -n archive --reuse-values --set acceptScopeChange=false
```

For a fresh installation, supply `gitUrl` and `gitSshSecret` to `helm install`. For HTTPS,
create a Secret containing a `.netrc` file and set `gitHttpsSecret` to its name. Other Secrets,
including Helm release records, can contain application credentials.

## Scope and permissions

The default ClusterRole grants `get`, `list` and `watch` across API groups. Katafygio can then
watch new resources as CRDs are installed. This role can read Secrets. The quiet profile skips
Secret watches by default.

To restrict what the service account can read, match `onlyKind` to explicit RBAC rules. These
values grant access to ConfigMaps, Pods and Deployments in the existing namespace `team-a`.

```yaml
namespace: team-a
onlyKind: [configmaps, pods, deployments.apps]
rbac:
  rules:
    - apiGroups: [""]
      resources: [configmaps, pods]
      verbs: [get, list, watch]
    - apiGroups: [apps]
      resources: [deployments]
      verbs: [get, list, watch]
```

When `namespace` is set, the chart creates a Role and RoleBinding there. It grants `get` on the
`kube-root-ca.crt` ConfigMap so the controller can identify its source with namespace-only
permissions. In cluster mode, the chart grants `get` on the `kube-system` Namespace for this
check. Readiness requires the selected watches to synchronize. To supply your own permissions,
set `rbac.create: false` and set `serviceAccount.name` to the intended service account. Set
`serviceAccount.create: false` when that account already exists.

## Archive and storage values

| Value | Behavior |
| --- | --- |
| `profile` | `quiet` (default) or `legacy` |
| `onlyKind`, `includeKind`, `excludeKind` | Select resource types |
| `excludeObject`, `excludeNamespaces`, `filter` | Select objects by name, namespace or label |
| `excludeHavingOwnerRef` | Inherits the profile. Set to `false` to include owned objects. |
| `includeSecrets` | Archives Secret payloads when enabled. Defaults to `false`. |
| `noGit` | Writes files without creating Git commits |
| `persistence.enabled` | Provisions a PVC by default. Set to `false` for ephemeral storage. |
| `persistence.existingClaim` | Mounts an existing worktree PVC |
| `persistence.subPath` | Mounts a subdirectory of the volume. Defaults to the volume root. |
| `image.repository`, `image.tag` | Default to GHCR and the chart's application version |
| `localDir` | Writable archive mount. Defaults to `/var/lib/katafygio/data`. |

A fresh Git clone needs an empty directory. If the volume root contains `lost+found`, set
`persistence.subPath` to a clean subdirectory such as `archive`. For an existing worktree, use
the subdirectory that already contains it.

Probe timing, storage class, resource limits, scheduling and service account settings are listed
in [values.yaml](values.yaml).

## Upgrading from chart 0.5

Save the values you supplied and back up the existing worktree.

```sh
helm get values archive -n archive -o yaml > values.yaml
```

Use the CLI to preview adoption on a copy of the worktree. Set `adoptExisting: true` to adopt
matching legacy files after reviewing the preview. For a change to an existing archive's
selection, set `acceptScopeChange: true` for the reviewed transition and then reset it.

Move inline SSH key material into an existing Secret with verified host keys. Remove `gitSshKey`,
`gitSshConfig`, `resyncInterval` and syslog settings. Replace credential-bearing URLs with a
clean URL and an authentication Secret. Current releases use `ghcr.io/bpineau/katafygio`.
Docker Hub and Quay carry the historical image tags.

To retain the previous chart's effective resource and owner selection, include these values with
your overrides. Enable Secret payloads separately if they belong in your archive.

```yaml
profile: legacy
excludeKind: [replicasets, endpoints, events]
excludeHavingOwnerRef: false
```

Apply the reviewed values. The upgrade retains the existing Deployment selector and PVC name.

```sh
helm upgrade archive katafygio/katafygio -n archive --reset-values -f values.yaml
```
