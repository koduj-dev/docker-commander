#!/usr/bin/env bash
# newest-release.sh [TAG] — print the highest stable vX.Y.Z among the repo's
# published releases, with TAG counted as one of them when given.
#
# The Homebrew formula, the APT archive and the image's `latest` carry one
# version each, so they publish the newest release, never simply the tag whose
# run is executing (#396):
#   - A backport tagged after a newer line (v1.6.7 after v1.7.4) must not
#     replace it.
#   - A GitHub concurrency group keeps only ONE pending run: a later run
#     replaces the waiting one. If a backport's run replaced the newest
#     version's waiting run, a job that published only its own tag would leave
#     the newest version unpublished. Every run publishing the newest release
#     makes the last run standing publish the right one.
#
# TAG covers a release that doesn't exist yet (the image job runs before the
# release is created). Drafts are not published, so they're skipped; pre-release
# and malformed tags are ignored. Exits 1 when there is no stable release.
#
# Needs gh with GH_TOKEN and GITHUB_REPOSITORY.
set -euo pipefail

stable='^v[0-9]+\.[0-9]+\.[0-9]+$'
tags=$(gh release list -R "$GITHUB_REPOSITORY" --exclude-drafts --limit 200 \
  --json tagName -q '.[].tagName')
if [ -n "${1:-}" ]; then
  tags=$(printf '%s\n%s\n' "$tags" "$1")
fi
newest=$(printf '%s\n' "$tags" | { grep -E "$stable" || true; } | sort -V | tail -n1)
if [ -z "$newest" ]; then
  echo "newest-release: no stable vX.Y.Z release found" >&2
  exit 1
fi
echo "$newest"
