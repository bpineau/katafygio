#!/usr/bin/env bash
# Exercise the packaged controller and verify the commits delivered over SSH.
set -euo pipefail

image=${IMAGE:-katafygio:e2e}
node=kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
chart=assets/helm-chart/katafygio
tmp=$(mktemp -d "$HOME/.katafygio-e2e.XXXXXX")
cluster="kf-e2e-$$"
server_image="katafygio-test-sshd:$$"
export KUBECONFIG="$tmp/kubeconfig"
cleanup() {
  result=$?
  if [[ -f $tmp/renew ]]; then rm "$tmp/renew"; fi
  if ((result != 0)); then
    kubectl get pods -A -o wide || true
    kubectl get events -A --sort-by=.lastTimestamp | tail -50 || true
    kubectl -n watched logs deploy/archive-katafygio --tail=80 || true
    kubectl -n git-server logs pod/archive --tail=30 || true
  fi
  kind delete cluster --name "$cluster" || true
  docker image rm "$server_image" >/dev/null 2>&1 || true
  rm -rf "$tmp"
}
trap cleanup EXIT

cat > "$tmp/policy.yaml" <<'YAML'
apiVersion: audit.k8s.io/v1
kind: Policy
rules:
  - level: Metadata
    users: ["system:serviceaccount:watched:archive-katafygio"]
YAML
cat > "$tmp/kind.yaml" <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraMounts:
      - hostPath: "$tmp/policy.yaml"
        containerPath: /etc/kubernetes/kf-policy.yaml
        readOnly: true
    kubeadmConfigPatches:
      - |
        kind: ClusterConfiguration
        apiServer:
          extraArgs:
            - {name: audit-policy-file, value: /etc/kubernetes/kf-policy.yaml}
            - {name: audit-log-path, value: /var/log/kf/audit.json}
          extraVolumes:
            - name: audit-policy
              hostPath: /etc/kubernetes/kf-policy.yaml
              mountPath: /etc/kubernetes/kf-policy.yaml
              readOnly: true
              pathType: File
            - name: audit-logs
              hostPath: /var/log/kf
              mountPath: /var/log/kf
              pathType: DirectoryOrCreate
YAML
kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" \
    --image "$node" --config "$tmp/kind.yaml" --wait 2m
docker build --build-arg "KATAFYGIO_IMAGE=$image" -t "$server_image" - <<'DOCKER'
ARG KATAFYGIO_IMAGE=katafygio:e2e
FROM $KATAFYGIO_IMAGE
USER root
WORKDIR /
RUN apk add --no-cache openssh-server \
    && adduser -D -s /bin/sh git && passwd -d git \
    && git init -q --bare --initial-branch=main /home/git/archive.git \
    && git init -q --initial-branch=main /tmp/seed \
    && git -C /tmp/seed -c user.name=fixture -c user.email=fixture@example.invalid \
           commit -q --allow-empty -m seed \
    && git -C /tmp/seed push /home/git/archive.git main \
    && rm -rf /tmp/seed && chown -R git:git /home/git/archive.git
ENTRYPOINT ["/bin/sh", "-ec", \
    "install -m 0644 /etc/test-keys/authorized_keys /etc/ssh/test_authorized_keys && \
     exec /usr/sbin/sshd -D -e -p 2222 -h /etc/test-keys/host \
       -o AuthorizedKeysFile=/etc/ssh/test_authorized_keys \
       -o PasswordAuthentication=no -o AllowUsers=git"]
DOCKER
kind load docker-image --name "$cluster" "$image" "$server_image"
kubectl create namespace git-server
kubectl create namespace watched
k() { kubectl -n watched "$@"; }

ssh-keygen -q -t ed25519 -N '' -f "$tmp/host"
ssh-keygen -q -t ed25519 -N '' -f "$tmp/deploy"
host=archive.git-server.svc
printf '[%s]:2222 %s\n' "$host" "$(cut -d' ' -f1-2 "$tmp/host.pub")" > "$tmp/known_hosts"
k create secret generic deploy-key --from-file=id_key="$tmp/deploy" \
    --from-file=known_hosts="$tmp/known_hosts"
k create secret generic private-data --from-literal=value=synthetic-secret-marker
kubectl -n git-server create secret generic ssh-keys --from-file=host="$tmp/host" \
    --from-file=authorized_keys="$tmp/deploy.pub"
kubectl -n git-server apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: archive, labels: {app: archive}}
spec:
  containers:
    - name: sshd
      image: $server_image
      imagePullPolicy: Never
      ports: [{containerPort: 2222}]
      volumeMounts: [{name: keys, mountPath: /etc/test-keys, readOnly: true}]
  volumes:
    - name: keys
      secret:
        secretName: ssh-keys
        items:
          - {key: host, path: host, mode: 0400}
          - {key: authorized_keys, path: authorized_keys, mode: 0444}
YAML
kubectl -n git-server expose pod archive --port=2222
kubectl -n git-server wait --for=condition=Ready pod/archive --timeout=2m
k create configmap settings --from-literal=color=blue
k create deployment workload --dry-run=client -o json --image="$image" -- /bin/sleep 600 |
    jq '.spec.template.spec.terminationGracePeriodSeconds = 1' | k create -f -
k rollout status deploy/workload --timeout=2m
k run standalone --image="$image" --image-pull-policy=Never --restart=Never \
    --command -- /bin/sleep 600
k wait --for=condition=Ready pod/standalone --timeout=2m

helm install archive "$chart" --namespace watched --wait --timeout 3m \
    --set-string image.repository="${image%:*}",image.tag="${image##*:}",image.pullPolicy=Never \
    --set-string namespace=watched,commitInterval=3s,gitTimeout=10s,gitSshSecret=deploy-key \
    --set-string gitUrl="ssh://git@$host:2222/home/git/archive.git"

archive() {
  kubectl -n git-server exec archive -- git -c safe.directory=/home/git/archive.git \
      --git-dir=/home/git/archive.git "$@"
}
tip() { archive rev-parse HEAD; }
eventually() {
  local deadline=$((SECONDS+120))
  until "$@"; do
    if ((SECONDS >= deadline)); then echo "Timed out waiting for $*" >&2; return 1; fi
    sleep 1
  done
}
cm=namespaces/watched/core/configmaps/settings.yaml
workload=namespaces/watched/apps/deployments/workload.yaml
standalone=namespaces/watched/core/pods/standalone.yaml
controller=namespaces/watched/apps/deployments/archive-katafygio.yaml
file_contains() { archive show "HEAD:$1" 2>/dev/null | grep -F "$2" >/dev/null; }
eventually file_contains "$cm" blue
eventually file_contains "$standalone" standalone
eventually file_contains "$controller" deploy-key
excluded='/(secrets|replicasets|leases|events|endpointslices|endpoints)/|/pods/workload-'
if archive ls-tree -r --name-only HEAD | grep -E "$excluded"; then
  echo 'Quiet profile archived a Secret or generated resource' >&2
  exit 1
fi
account=system:serviceaccount:watched:archive-katafygio
if kubectl auth can-i get secrets -n git-server --as="$account"; then exit 1; fi

baseline=$(tip)
k set env deploy/workload ROLLOUT=updated
k rollout status deploy/workload --timeout=2m
eventually file_contains "$workload" updated
rollout=$(tip)
[[ $(archive rev-list --count "$baseline..$rollout") == 1 ]]
[[ $(archive diff --name-only "$baseline" "$rollout") == "$workload" ]]

pod=$(k get pod -l app=katafygio,release=archive -o jsonpath='{.items[0].metadata.name}')
metrics() { kubectl get --raw "/api/v1/namespaces/watched/pods/$pod:8080/proxy/metrics"; }
storage_counts() {
  metrics | awk '
    $1 == "katafygio_yaml_encodes_total" || $1 == "katafygio_file_writes_total" { print; n++ }
    END { if (n != 2) exit 1 }'
}
before_noise=$(storage_counts)
# Exercise generated objects, event traffic, Leases and status-only updates.
k delete pod -l app=workload --wait --timeout=90s
k rollout status deploy/workload --timeout=2m
k create -f - <<'YAML'
apiVersion: v1
kind: Event
metadata: {name: fixture-event}
involvedObject: {apiVersion: apps/v1, kind: Deployment, namespace: watched, name: workload}
reason: Testing
message: synthetic
type: Normal
YAML
k apply -f - <<'YAML'
apiVersion: coordination.k8s.io/v1
kind: Lease
metadata: {name: fixture-lease}
spec: {holderIdentity: one}
YAML
k patch lease fixture-lease -p '{"spec":{"holderIdentity":"two"}}' --type=merge
k patch pod standalone --subresource=status --type=strategic \
    -p '{"status":{"conditions":[{"type":"Fixture","status":"True"}]}}'
sleep 7
[[ $(tip) == "$rollout" ]]
after_noise=$(storage_counts)
if [[ $after_noise != "$before_noise" ]]; then
  printf 'Storage activity during noise\nBefore:\n%s\nAfter:\n%s\n' \
      "$before_noise" "$after_noise" >&2
  exit 1
fi
echo "No YAML encodes, file writes or commits during noise."

# Keep a noisy resource changing until the remote contains the meaningful edit.
# A timer reset by every event would defer the commit for the entire loop.
touch "$tmp/renew"
(
  n=0
  while [[ -f $tmp/renew ]]; do
    n=$((n+1))
    k patch lease fixture-lease --type=merge -p "{\"spec\":{\"holderIdentity\":\"$n\"}}" >/dev/null
    sleep 0.3
  done
) &
renewer=$!
worktree=/var/lib/katafygio/data
local_value() {
  k exec deploy/archive-katafygio -- git -C "$worktree" show "HEAD:$cm" 2>/dev/null |
      grep -Fx "  color: $1" >/dev/null
}
for sample in $(seq 1 20); do
  value="sample-$sample"
  k patch configmap settings --type=merge -p "{\"data\":{\"color\":\"$value\"}}" >/dev/null
  ack=$SECONDS
  eventually local_value "$value"
  echo "$((SECONDS-ack))" >> "$tmp/latencies"
done
p95=$(sort -n "$tmp/latencies" | sed -n '19p')
echo "p95 API acknowledgement to observed local commit: ${p95}s (20 samples, 3s commit interval)"
((p95 <= 12))
eventually file_contains "$cm" sample-20
rm "$tmp/renew"
wait "$renewer"
edit=$(tip)
[[ $(archive rev-list --count "$rollout..$edit") == 20 ]]
[[ $(archive diff --name-only "$rollout" "$edit") == "$cm" ]]

# Disconnect the Git service and repeatedly edit the same keys. Local snapshots continue;
# reconnecting the service must publish every outstanding commit on an otherwise idle cluster.
kubectl -n git-server patch service archive \
    -p '{"spec":{"selector":{"fixture-disconnected":"true"}}}'
disconnected() {
  local addresses
  addresses=$(kubectl -n git-server get endpointslices -l kubernetes.io/service-name=archive \
      -o jsonpath='{.items[*].endpoints[*].addresses}') || return 1
  [[ -z $addresses ]]
}
eventually disconnected
for value in outage-one outage-two green; do
  k patch configmap settings --type=merge -p "{\"data\":{\"color\":\"$value\"}}" >/dev/null
  eventually local_value "$value"
  [[ $(tip) == "$edit" ]]
  metrics | awk '$1 ~ /^(go_memstats_heap_inuse_bytes|process_resident_memory_bytes)$/ ||
                 $1 ~ /^workqueue_depth/ {print}'
done
kubectl -n git-server patch service archive -p '{"spec":{"selector":{"fixture-disconnected":null}}}'
eventually file_contains "$cm" green
[[ $(archive rev-list --count "$edit..HEAD") == 3 ]]
edit=$(tip)
sleep 7
[[ $(tip) == "$edit" ]]
metrics | awk '$1 == "process_cpu_seconds_total" || $1 == "process_resident_memory_bytes" {print}'
docker exec "$cluster-control-plane" cat /var/log/kf/audit.json |
    jq -s '[.[] | select(.stage == "RequestReceived")
            | {verb, resource: .objectRef.resource, group: .objectRef.apiGroup}]' \
    > "$tmp/requests.json"
jq -c 'group_by(.verb) | map({verb: .[0].verb, requests: length})' "$tmp/requests.json"
jq -e '
  any(.[]; .verb == "watch" and .resource == "pods" and (.group // "") == "") and
  all(.[] | select(.verb == "watch" or .verb == "list");
      .group != "metrics.k8s.io" and (.resource as $r |
          ["secrets", "events", "leases", "endpoints", "endpointslices", "replicasets",
           "controllerrevisions", "leasecandidates", "volumeattachments", "csistoragecapacities",
           "resourceslices"] | index($r) == null))
' "$tmp/requests.json" >/dev/null

# Recreate just the Pod. Changing the Deployment template would itself be archived.
k delete pod -l app=katafygio,release=archive --wait --timeout=90s
k rollout status deploy/archive-katafygio --timeout=2m
sleep 7
[[ $(tip) == "$edit" ]]
# Exercise a role limited to one resource type and the namespaced identity fallback.
cat > "$tmp/restricted.yaml" <<'YAML'
namespace: watched
onlyKind: [configmaps]
rbac:
  rules:
    - apiGroups: [""]
      resources: [configmaps]
      verbs: [get, list, watch]
persistence:
  enabled: false
noGit: true
YAML
helm install restricted "$chart" -n watched -f "$tmp/restricted.yaml" --wait --timeout 2m \
    --set-string image.repository="${image%:*}",image.tag="${image##*:}",image.pullPolicy=Never
account=system:serviceaccount:watched:restricted-katafygio
if kubectl auth can-i list secrets -n watched --as="$account"; then exit 1; fi
restricted_has_config() {
  k exec deploy/restricted-katafygio -- grep -F green "$worktree/$cm" >/dev/null
}
eventually restricted_has_config
echo "Verified SSH delivery, quiet history, PVC restart and restricted RBAC."
