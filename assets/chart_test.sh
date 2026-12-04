#!/usr/bin/env bash
set -euo pipefail

chart=assets/helm-chart/katafygio
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

helm template test "$chart" > "$tmp/default.yaml"
grep -Fq -- '--commit-interval=10s' "$tmp/default.yaml"
grep -Fq 'path: /readyz' "$tmp/default.yaml"
if grep -Eq 'resync-interval|--include-secrets|--exclude-having-owner-ref' "$tmp/default.yaml"; then
  echo 'Chart overrides the default policy or renders an obsolete option' >&2
  exit 1
fi

helm template test "$chart" --set profile=legacy,excludeHavingOwnerRef=false,commitInterval=5m \
  --set gitSshSecret=deploy-identity,includeSecrets=true > "$tmp/ssh.yaml"
for arg in --profile=legacy --exclude-having-owner-ref=false --commit-interval=5m \
    --include-secrets --exclude-object=secret:default/deploy-identity StrictHostKeyChecking=yes; do
  grep -Fq -- "$arg" "$tmp/ssh.yaml"
done

for value in 'replicaCount=2' 'gitUrl=https://user:fixture@git.example/repo' \
    'gitUrl=ssh://git:fixture@git.example/repo' \
    'gitUrl=https://git.example/repo?access_token=fixture'; do
  if helm template test "$chart" --set-string "$value" > /dev/null 2>&1; then
    echo "Chart accepted an invalid ${value%%=*} value" >&2
    exit 1
  fi
done
