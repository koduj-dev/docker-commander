---
name: git-workflow
description: MANDATORY GATE — run before creating any branch, and again before any push/tag/merge, in this repo. Two checkpoints (spelled out under "Gate" in this file): (1) before branching, check whether a `release/vX.Y.Z` branch exists — dev-cycle work bases off THAT, not `main`, so `main` only ever holds what's shipped; (2) before push/merge, verify the PR's base branch is actually correct, run the diff-appropriate checks, confirm CI is green (not just started), and confirm with the user. Also captures: commit subjects start with a bracketed action (`[add]`, `[fix]`, `[docs]`) and stay terse because they feed changelog generation, with NO Co-Authored-By / Claude trailer (and none in PR bodies either); PR bodies MUST follow .github/PULL_REQUEST_TEMPLATE.md; the gofmt gate runs AFTER git add; web/dist is committed whenever web/src changes (regenerate via `make ui`, never hand-merge it); CHANGELOG accumulates under [Unreleased] then becomes [x.y.z] + a link def at release; pushing a vX.Y.Z tag on main triggers release.yml; hotfixes and Dependabot are the two exceptions that base off `main` directly; every bug fix — even one asked for in chat — is filed automatically as a meaningful GitHub bug report (template fields, cause, workaround) and the PR says `Closes #N`. Read it before touching git — every time, not just once per session.
---

# Docker Commander — git & release conventions

These are **project decisions already made**. Follow them so the maintainer
doesn't have to re-specify them every time. Anything that pushes, tags, or opens
a PR is outward-facing — **confirm with the user before doing it** unless they've
already told you to proceed.

## Gate — run this before every branch, and again before every push/merge

Don't skim it, actually run the commands. Two checkpoints, both mandatory.

### Gate 1 — before creating any branch

1. `git fetch origin --quiet`, then find the active release branch:
   `git ls-remote --heads origin 'release/v*'`.
2. **A `release/vX.Y.Z` exists** → that is the base for `feat/…`, `fix/…`,
   `docs/…`, `chore/…` work. Branch from `origin/release/vX.Y.Z`, **not**
   `origin/main`. (Exceptions — base off `main` instead — are a hotfix to an
   already-shipped version, or a Dependabot PR; see Release branches below.)
3. **No `release/vX.Y.Z` exists** → nothing is mid-cycle. Don't start feature
   work straight on `main` — cut `release/vX.Y.Z` from `origin/main` first
   (see "Starting a cycle" below), then branch off that.
4. Branch from the fetched `origin/<base>` ref, never a possibly-stale local
   branch of the same name.

### Gate 2 — before every push, tag, or merge

1. **Base check**: does the PR actually target what Gate 1 said it should?
   `gh pr view <N> --json baseRefName`. Wrong base → fix it before anything
   else: `gh api repos/koduj-dev/docker-commander/pulls/<N> -X PATCH -f
   base=<branch>` (`gh pr edit --base` hits a known GraphQL/Projects-classic
   bug in this repo — use the REST PATCH instead).
2. **Diff-appropriate checks pass** — run what the Pre-PR / pre-merge checks
   section below calls for (gofmt after `git add`, `go vet`/`go test`, `make
   ui` + commit `web/dist` if `web/src` changed, tests for new behaviour,
   CHANGELOG/docs for user-facing changes). Don't skip a category because the
   diff "probably" doesn't need it — check.
3. **CI is green**, not just started: `gh pr checks <N>`, or `gh pr checks <N>
   --watch --interval 15` to block until it resolves. Never merge on
   `pending` or `fail`. `allow_auto_merge` is on at the repo level — `gh pr
   merge <N> --auto` queues the merge for once checks pass, instead of
   manually polling.
4. **Confirm with the user** before the push/tag/merge itself — the default
   for this whole doc, not just this gate. A "yes, merge them" already given
   for a named set of PRs covers exactly those PRs, not ones opened later.
5. `main`'s ruleset (`protected-branches`) restricts merges into `main` to
   **squash**, and requires the `build` check. The maintainer's account is a
   permanent bypass actor, so `--merge` (merge commit) still works for them —
   don't assume that holds for any other account/token acting on this repo.
6. **Merging into any `release/vX.Y.Z` branch is also always squash**, by
   convention (not GitHub-enforced there the way it is on `main`, so don't
   rely on the ruleset to catch a slip) — `gh pr merge <N> --squash`, never
   `--merge`, including branch-sync PRs (e.g. "merge main into
   release/vX.Y.Z").

## Branching

- **Never commit directly to `main`.** Create a branch first:
  `feat/…`, `fix/…`, `docs/…`, `chore/…`. Which branch you cut *from* is
  Gate 1 above — almost always `release/vX.Y.Z`, not `main`.
- One **frontend** PR in flight at a time — `web/dist` is a committed build
  artifact and parallel frontend branches conflict on it (see below).

## Release branches (the dev cycle lives here, not on `main`)

`main` only ever holds what's actually been released — nothing lands there
mid-cycle. All work for the next version accumulates on a long-lived
**`release/vX.Y.Z`** branch instead, so `main` never carries half-finished or
not-yet-decided work, and anyone who wants to try the next version early can
just check out that branch.

- **Starting a cycle**: cut `release/vX.Y.Z` from `main` (`X.Y.Z` = the version
  it's aiming for — bump from the last release, adjust if scope changes).
- **During the cycle**: every `feat/…`/`fix/…`/`docs/…`/`chore/…` PR targets
  `release/vX.Y.Z` as its base, **not** `main` (Gate 1 above). Everything else
  in this doc (commit style, PR template, pre-PR checks, `CHANGELOG.md` under
  `[Unreleased]`) applies unchanged — only the PR base branch changes.
- **Shipping**: on `release/vX.Y.Z`, stamp the CHANGELOG (`[Unreleased]` →
  `[x.y.z] — YYYY-MM-DD` + link def, see below), open a PR
  `release/vX.Y.Z` → `main`, merge it, then tag `vX.Y.Z` **on `main`** and
  push the tag (triggers `release.yml` — confirm first, see Releasing below).
- **Next cycle**: delete the shipped `release/vX.Y.Z` branch, cut a fresh
  `release/vX.Y.next` from the new `main`.
- **Hotfix to an already-shipped version**: bypass the release branch — branch
  from `main`, PR straight into `main`, tag directly. Don't route an urgent
  fix through whatever's mid-flight on the current release branch.
- **Dependabot**: deliberately left targeting `main` (its default, set in
  `.github/dependabot.yml`, which has no `target-branch`) — same exception as
  hotfixes. Dependency bumps are low-risk and mechanical; retargeting every
  weekly PR, or updating `target-branch` by hand every release cycle, isn't
  worth the upkeep. Leave dependabot PRs on `main`, don't move them. When one
  merges into `main`, merge `main` into the current `release/vX.Y.Z` too (a
  plain merge, not a rebase) so the release branch doesn't silently drift
  behind — expect a `web/dist` conflict if the release branch also touched
  `web/src`; resolve it by regenerating (`make ui`), never by hand-merging
  the built files (see Pre-PR / pre-merge checks below).
- `main` **is** protected, but via a **ruleset** (`protected-branches`, id
  17308131), not the classic branch-protection API — the classic endpoint
  (`gh api repos/koduj-dev/docker-commander/branches/main/protection`) 404s,
  which looks like "no protection" but isn't; check rulesets instead
  (`gh api repos/koduj-dev/docker-commander/rulesets`). Full detail on what it
  enforces is in Gate 2 above.

## Commit messages

- **Action in square brackets first, then as short a subject as possible**:
  `[add] preview_deploy for MCP`, `[fix] scope single-alert ack to the alert's host`,
  `[docs] split NEXT.md into roadmap, gotchas and dev environment`. Actions in use:
  `[add]`, `[fix]`, `[docs]`, `[wip]`, `[remove]`, `[revert]`.
  Commit subjects feed automatic changelog generation, which is why they are
  uniform and terse — no essays in the subject.
- Older history uses Conventional Commits (`feat(mcp): …`) and Dependabot still
  opens `build(deps): …` PRs. Don't "fix" those; write new commits in the bracket
  style.
- **NO `Co-Authored-By` and NO "Generated with Claude Code" trailer** — not in
  commit messages and not in PR bodies. The maintainer keeps the history clean.
- Body (optional) explains *what* and *why*, wrapped ~72 cols.

## Every bug fix gets a GitHub issue

The maintainer's rule: **every bug fix is recorded as a meaningful bug report in
GitHub Issues**, including bugs the maintainer reports to you directly in chat.
Someone who hits the same error searches issues, not PRs or the CHANGELOG, and
the issue is the lasting record of why a fix was made.

- **Open it automatically, without asking.** This is the one outward-facing step
  that has standing approval. Do it once the bug is diagnosed (you know the
  cause), before or while you branch. Pushing and opening the PR still need the
  usual confirmation.
- **Meaningful means a real bug report**, written in English and following
  `.github/ISSUE_TEMPLATE/bug_report.yml` (label `bug`):
  - **What happened**, with the exact error text, and what was expected.
  - **Steps to reproduce.**
  - **Version** and **how it's run** (package, systemd, image…), **host kind**.
  - **Cause**, once known (file/line or mechanism, not a guess).
  - **Workaround**, if there is one. A user may find it before the release.
  - **Fix**: the branch or PR, and the release branch it targets.
  Not a one-liner, and not a copy of the commit subject.
- **Link both ways.** The PR body says `Closes #N` at the top of **Summary**.
  GitHub closes issues only on a merge into the default branch, so the issue
  stays open through `release/vX.Y.Z` and closes when the release reaches
  `main`. That is the right moment, because that's when the fix ships.
- **Security vulnerabilities never go into a public issue.** They go to a private
  security advisory (see `SECURITY.md`).
- **The one exception:** a defect in code that hasn't shipped yet, found while
  its own PR is still open or the same release cycle is still running. No user
  can hit it. Fix it in that PR and mention it there.
- A broader follow-up (an audit, a "sweep the class" task) gets its own issue
  with label `enhancement` and a checklist, linked from the bug.

## Pull requests

- **The PR title is the commit subject**, same bracketed-action style
  (`[add] MCP control rate limit + remote-host projects`) — merged PRs become the
  history the changelog is generated from.
- **Always fill in `.github/PULL_REQUEST_TEMPLATE.md`** — do not invent your own
  structure. The sections are **Summary**, **Type of change**, **Checklist**,
  **Notes for reviewers**.
- Tick the **Type of change** that applies; tick **Checklist** items honestly.
  For items that don't apply, leave the box unchecked and append `— N/A (reason)`
  rather than ticking a step you didn't actually do.
- Put trade-offs, follow-ups, and any throwaway test data you created/cleaned up
  under **Notes for reviewers**. Reference screenshots for UI changes.
- No Claude trailer in the body.

## Pre-PR / pre-merge checks (run what applies to the diff)

- **Go changed** → `go test -short ./...` and `go vet ./...` must pass.
- **gofmt gate** → the CI gate only checks *tracked* files, so run it **after
  staging**: `git add -A` then `gofmt -l $(git ls-files '*.go')` must print
  nothing. (gofmt before `git add` misses newly-staged files.)
- **UI changed (`web/src`)** → `cd web && npx tsc --noEmit` type-checks, and you
  **must rebuild and commit `web/dist`** with `make ui` (it's embedded by the Go
  build so the binary works without Node). Never hand-merge a `web/dist`
  conflict — regenerate it. If the diff doesn't touch `web/src`, leave `web/dist`
  alone.
- **New/changed behaviour** → add tests (see the `feature-tests` skill).
- **User-facing change** → describe it on its `docs/*.md` page and add a
  one-line `CHANGELOG.md` entry (see CHANGELOG below).

## CHANGELOG

- Accumulate entries under `## [Unreleased]` while developing, grouped
  **Security / Added / Changed / Fixed** (Keep a Changelog + semver).
- **One line per entry, as short as possible**, ending with the issue or
  advisory (`(#123)`, `(GHSA-…)`). No explanation, rationale or behaviour
  detail: the version's section is the GitHub release text, and a patch
  release must not read like a book.
- **Detail goes elsewhere.** How a feature behaves belongs on its `docs/*.md`
  page, updated in the same PR — a CHANGELOG line never counts as documenting
  a change. What each change does and why (upgrade notes, security detail)
  goes into `docs/releases/x.y.z.md`, written at release time, and the
  version's section ends with
  `Details: [docs/releases/x.y.z.md](https://github.com/koduj-dev/docker-commander/blob/main/docs/releases/x.y.z.md)`
  (an absolute link, so it works in the GitHub release too).
  `scripts/release_notes_test.go` checks that page and link point at each
  other.
- **At release**: write `docs/releases/x.y.z.md` and the `Details:` line, rename
  `## [Unreleased]` → `## [x.y.z] — YYYY-MM-DD` and add a
  matching link definition at the **bottom** of the file, above the previous
  one: `[x.y.z]: https://github.com/koduj-dev/docker-commander/releases/tag/vx.y.z`.
  A version header without its link def is a broken release entry.

## Releasing

- The version is stamped into the binary from the git tag via ldflags
  (`-X main.version`). **Do not bump a version string in source files** — there
  isn't one to bump.
- Pushing a **`vX.Y.Z`** tag triggers `.github/workflows/release.yml`, which
  cross-compiles all platforms and publishes a GitHub release. So tagging is the
  publish action — **confirm before `git tag … && git push origin vX.Y.Z`**.
- Typical flow: `release/vX.Y.Z` branch accumulates PRs for the cycle → stamp
  CHANGELOG → PR `release/vX.Y.Z` → `main` (template) → merge → `git tag
  vX.Y.Z` on `main` → push tag. (Hotfixes to an already-shipped version skip
  the release branch: branch from `main`, PR straight into `main`, tag.)

## Screenshots (docs)

- Regenerate the manual screenshots with the generator in
  `scripts/screenshots/` (`DC_PASS=… npm run shoot`, or `ONLY=name,…`). Its
  `node_modules` / lockfile are gitignored; the PNGs land in `docs/images/` at
  2560×1440 and are committed.
