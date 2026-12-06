#!/usr/bin/env bash
# is-newest-release.sh TAG — exit 0 when TAG is the highest stable vX.Y.Z among
# the tags read from stdin (one per line), 1 when a newer one exists, 2 when
# TAG itself is not a stable vX.Y.Z tag.
#
# The Homebrew formula and the APT archive carry one version each, so a
# backport tagged after a newer line (v1.6.7 after v1.7.4) must not replace it
# (#396). Pre-release and malformed tags on stdin are ignored.
set -euo pipefail

tag="${1:-}"
stable='^v[0-9]+\.[0-9]+\.[0-9]+$'
if ! [[ "$tag" =~ $stable ]]; then
  echo "is-newest-release: '$tag' is not a vX.Y.Z tag" >&2
  exit 2
fi

newest=$( { grep -E "$stable" || true; echo "$tag"; } | sort -V | tail -n1)
if [ "$newest" = "$tag" ]; then
  exit 0
fi
echo "is-newest-release: $tag is older than $newest" >&2
exit 1
