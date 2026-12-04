#!/usr/bin/env bash
# Generate the existing tap Formula from the release's binary archives.
set -euo pipefail
version=$1
checksums=$2
[[ $version =~ ^[0-9][0-9A-Za-z.+~-]*$ ]] || exit 1
cat <<RUBY
class Katafygio < Formula
  desc "Continuously archive Kubernetes manifests in Git"
  homepage "https://github.com/bpineau/katafygio"
  version "$version"
  license "MIT"
RUBY
for os in darwin linux; do
  condition=on_macos
  if [[ $os == linux ]]; then condition=on_linux; fi
  printf '\n  %s do\n' "$condition"
  for arch in arm64 amd64; do
    condition=on_arm
    if [[ $arch == amd64 ]]; then condition=on_intel; fi
    name="katafygio_${version}_${os}_${arch}.tar.gz"
    sha=$(awk -v name="$name" '$2 == name {print $1}' "$checksums")
    [[ $sha =~ ^[a-f0-9]{64}$ ]] || { echo "Missing checksum for $name" >&2; exit 1; }
    printf '    %s do\n' "$condition"
    url="https://github.com/bpineau/katafygio/releases/download/v$version/$name"
    printf '      url "%s"\n' "$url"
    printf '      sha256 "%s"\n    end\n' "$sha"
  done
  echo '  end'
done
cat <<'RUBY'

  def install
    bin.install "katafygio"
    man8.install "katafygio.8.gz"
  end

  test do
    system "#{bin}/katafygio", "version"
  end
end
RUBY
