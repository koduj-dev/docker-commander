#!/usr/bin/env bash
# Adds a release's .deb files to a checkout of the shared koduj-dev/apt
# reprepro archive and pushes it.
#
# Usage: apt-publish.sh <apt-repo-checkout> <tag> <deb>...
#
# docker-commander and context-commander both publish into koduj-dev/apt, and
# the workflow `concurrency` group only serializes runs inside one repository.
# When the other project pushes first, our push is refused as non-fast-forward.
# A rebase can't fix that: dists/ is regenerated and signed from the whole
# pool, so the other project's index and ours conflict. Instead each attempt
# resets to origin's tip and re-runs reprepro on top of it, so the index and
# its signature cover both projects' packages.
#
# Retries only a push refused because origin moved meanwhile. A push that
# fails while origin's tip is unchanged (no write access, a rejecting hook) is
# not a race and fails at once with git's own error. Any other failure
# (reprepro, gpg, fetch) aborts at once through set -e: the loop runs at the
# top level, not in a function called from `if`, where bash would silently
# ignore set -e.
#
# Env: APT_PUBLISH_ATTEMPTS (default 5), APT_PUBLISH_DELAY seconds (default
# 15; attempt n waits n*delay).
set -euo pipefail

if [ "$#" -lt 3 ]; then
  echo "usage: $0 <apt-repo-checkout> <tag> <deb>..." >&2
  exit 2
fi
repo=$1 tag=$2
shift 2
debs=()
for d in "$@"; do debs+=("$(realpath "$d")"); done
attempts=${APT_PUBLISH_ATTEMPTS:-5}
delay=${APT_PUBLISH_DELAY:-15}

cd "$repo"
branch=$(git rev-parse --abbrev-ref HEAD)

for ((i = 1; ; i++)); do
  git fetch -q origin "$branch"
  git reset -q --hard "origin/$branch"
  git clean -qfdx
  base=$(git rev-parse HEAD)
  for d in "${debs[@]}"; do reprepro -b . includedeb stable "$d"; done
  gpg --armor --export > key.asc # publish the public key for users
  git add -A
  if git diff --cached --quiet; then
    echo "apt repo already up to date for ${tag}"
    exit 0
  fi
  git commit -q -m "dockercmd ${tag#v}"
  if git push -q origin "HEAD:${branch}"; then
    echo "published ${tag} to the apt repo"
    exit 0
  fi
  git fetch -q origin "$branch"
  if [ "$(git rev-parse "origin/${branch}")" = "$base" ]; then
    echo "push of ${tag} failed and origin/${branch} did not move: not a race, not retrying" >&2
    exit 1
  fi
  if ((i >= attempts)); then
    echo "could not publish ${tag} after ${attempts} attempts" >&2
    exit 1
  fi
  echo "push refused (attempt ${i}): origin/${branch} moved, the other project published first; retrying"
  sleep $((i * delay))
done
