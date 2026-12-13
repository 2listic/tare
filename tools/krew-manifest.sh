#!/bin/sh
# Prints the krew manifest for a release, with the SHA-256 of each archive
# taken from the checksums.txt that tools/release.sh writes.
#
#   ./tools/krew-manifest.sh v0.1.0 dist/checksums.txt > dist/tare.yaml
#
# The URIs name the tag, not latest/download: krew-index refuses a manifest
# whose archive can change under the same URL.
set -eu

version=${1:?usage: $0 vX.Y.Z checksums.txt}
sums=${2:?usage: $0 vX.Y.Z checksums.txt}
base="https://github.com/2listic/tare/releases/download/$version"

sha() {
	s=$(awk -v f="$1" '$2 == f {print $1}' "$sums")
	[ -n "$s" ] || { echo "no checksum for $1 in $sums" >&2; exit 1; }
	echo "$s"
}

cat <<EOF
apiVersion: krew.googlecontainertools.github.com/v1alpha2
kind: Plugin
metadata:
  name: tare
spec:
  version: $version
  homepage: https://github.com/2listic/tare
  shortDescription: Right-size workloads from CPU pressure, not usage
  description: |
    Recommends CPU and memory requests from Prometheus history. It reads
    PSI to see whether a container is waiting for CPU, never sizes memory
    below a runtime ceiling such as -Xmx or GOMEMLIMIT, never lowers or adds
    CPU limits, and replays its changes through bin packing to report how
    many nodes they free.
    Read-only: it reads the API and an existing Prometheus through the API
    server proxy, and installs nothing in the cluster.
  caveats: |
    Needs a Prometheus with cAdvisor data, reachable through the API server
    proxy.
  platforms:
EOF

for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do
	os=${t%/*}
	arch=${t#*/}
	if [ "$os" = windows ]; then
		file="kubectl-tare_${os}_${arch}.zip"
		bin=kubectl-tare.exe
	else
		file="kubectl-tare_${os}_${arch}.tar.gz"
		bin=kubectl-tare
	fi
	cat <<EOF
  - selector:
      matchLabels:
        os: $os
        arch: $arch
    uri: $base/$file
    sha256: $(sha "$file")
    bin: $bin
EOF
done
