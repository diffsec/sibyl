#!/bin/bash
# Pin os/Containerfile to the current digest of quay.io/fedora/fedora-bootc:<release>,
# and tools/pxe/Containerfile to the current digest of quay.io/fedora/fedora:<release>.
# Quay deletes old Fedora manifests after the tag moves, so a stale pin breaks
# the build within days. Run this, review the diff, and commit.
# Usage: scripts/bump-base-image.sh [release]
set -euo pipefail
release="${1:-45}"
cd "$(git rev-parse --show-toplevel)"

# pin <quay repository> <file>
pin() {
    local digest
    digest="$(curl -fsS "https://quay.io/api/v1/repository/fedora/$1/tag/?specificTag=${release}&onlyActiveTags=true" \
        | python3 -c 'import sys, json; print(json.load(sys.stdin)["tags"][0]["manifest_digest"])')"
    [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "unexpected digest for $1: $digest" >&2; exit 1; }
    sed -i.bak -E "s#^(FROM quay.io/fedora/$1:)[0-9]+@sha256:[0-9a-f]{64}#\1${release}@${digest}#" "$2"
    rm -f "$2.bak"
    grep -n "^FROM quay.io/fedora/$1:" "$2"
}

pin fedora-bootc os/Containerfile
pin fedora tools/pxe/Containerfile
