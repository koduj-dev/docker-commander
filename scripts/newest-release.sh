#!/usr/bin/env bash
# newest-release.sh          — print the highest stable vX.Y.Z release.
# newest-release.sh --lines  — print "X.Y vX.Y.Z" for the newest release of
#                              every X.Y line, oldest line first.
#
# The Homebrew formula, the APT archive and the image tags `latest` and `X.Y`
# each carry one version. The publish jobs (publish.yml) set them to the newest
# release, never to the tag whose run is executing (#396):
#   - A backport tagged after a newer line (v1.6.7 after v1.7.4) must not
#     replace it.
#   - A GitHub concurrency group keeps only ONE waiting run: a later run
#     replaces the waiting one. A job that published only its own tag would
#     lose the dropped run's version. A job that brings everything to the
#     newest release makes the last run standing publish the right one.
#
# Drafts have no published assets yet and are skipped. A release marked
# pre-release on GitHub is skipped whatever its tag looks like, and so are
# pre-release and malformed tags. Exits 1 when there is no stable release.
#
# Needs gh with GH_TOKEN and GITHUB_REPOSITORY.
set -euo pipefail

mode=newest
case "${1:-}" in
  "") ;;
  --lines) mode=lines ;;
  *) echo "usage: $0 [--lines]" >&2; exit 2 ;;
esac

# A separate assignment, not inside a pipeline or $(...) in a test, so a gh
# failure (rate limit, auth) aborts here instead of reading as "no releases".
list=$(gh release list -R "$GITHUB_REPOSITORY" --exclude-drafts --exclude-pre-releases --limit 200 \
  --json tagName -q '.[].tagName')
stable=$(printf '%s\n' "$list" | { grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' || true; } | sort -V)
if [ -z "$stable" ]; then
  echo "newest-release: no stable vX.Y.Z release found" >&2
  exit 1
fi

if [ "$mode" = newest ]; then
  printf '%s\n' "$stable" | tail -n1
  exit 0
fi
# Sorted ascending, so the last tag seen for a line is its newest.
printf '%s\n' "$stable" | awk '{
  line = substr($0, 2); sub(/\.[0-9]+$/, "", line)
  if (!(line in newest)) order[n++] = line
  newest[line] = $0
} END { for (i = 0; i < n; i++) print order[i], newest[order[i]] }'
