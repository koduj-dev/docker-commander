# Changelog

All notable changes to Docker Commander are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/), and the project uses
[semantic versioning](https://semver.org/).

## [1.7.5] — 2026-12-08

### Security

- **"Save as template" respects host scope.** Copying a project into a template
  now needs read access to the project's host, like every other way of reading
  its files (GHSA-2g43-4qpg-xf53).
- **"Allow host paths" no longer travels with a moved project.** Moving a
  project to another host with the setting kept on needs write access to Hosts,
  the same as turning it on (GHSA-j64h-39pj-r6jx).
- **MCP `list_hosts` lists only hosts the caller may see**, and a metrics series
  with no recorded host is readable only by a caller without host restrictions
  (GHSA-m23g-5jx3-jj3g).
- **Host 0 is the local host and nothing else.** Requests that don't name a host
  no longer fall back to another host when the local host was deleted. A
  second local host can't be added, and a local host always uses the default
  Docker socket (or `DOCKER_HOST`), never an address stored on its row. An
  extra local host with a `unix://` or `tcp://` address from an older database
  is converted at startup into a TCP host with that address, so it keeps
  reaching the same daemon; one with any other address, or a `tcp://` one
  while Docker TLS settings are in the environment, is converted and
  quarantined: Docker Commander makes no connection to it and the monitor
  doesn't watch it until an admin edits its connection settings so they fix
  the reason (a dialable address, or TLS of its own) or deletes it. A TCP
  host's address and TLS settings can now be changed in place through the API,
  admin only and audited. A recovery bundle keeps the quarantine. With Docker
  TLS settings in the environment, every extra local host that isn't a unix
  socket is quarantined, whatever its address looks like. A converted host is
  only made live when its address passes the same check as a new host, so one
  with a user and password in it is quarantined rather than kept with them.
  `PATCH /api/hosts/{id}` answers with `lifted` and the remaining `quarantine`,
  and the MCP `list_hosts` tool leaves stored credentials out of addresses.
  The host list flags such an address with `addressRedacted`, so Edit
  connection neither prefills it nor refuses to save it when the correction is
  exactly the address shown. Adding or editing a
  TCP host now checks its settings: the address must be `unix:///path` or
  `tcp://host:port` (a path after the port is fine) with a lowercase scheme and
  no user, password, query or fragment, so `http(s)://` addresses and `tcp://`
  without a port, which were accepted before, are refused; certificates must
  parse, a client certificate needs its key, and a unix socket takes no TLS.
  The host list (API and MCP), the logs and the audit log no longer show a
  user and password, query or fragment stored in an older host address (a
  query or fragment is shown as `?…`).
  Maintenance windows that cover the local host are listed in the log for
  review, and an address stored on the local host itself is reported by the
  diagnostics. Disabling or deleting the local host, which every user shares,
  needs an admin (GHSA-9cp3-6qrv-wpvq).
- **Revoked sessions end everywhere.** The MCP sign-in (OAuth consent) page and
  every open live connection (logs and stats, container shells, events, image
  pulls and pushes) now check that the session is still valid, so signing out,
  revoking a session, changing the password or the session expiring applies
  there too, also while the database is slow to answer (GHSA-vxg7-3xw7-pw53).
- **Browsing a volume never creates it.** The file browser refuses a volume that
  doesn't exist (GHSA-7jmp-rrpg-9372).
- **Host scope of combined roles.** A user holding a writable role on some hosts
  and a read-only role on others could change things on the read-only hosts too.
  Writes now need a writable grant on the host they target, and a role's
  sections and hosts are saved and read together. The project, alert and audit
  lists and container metrics history (in the UI and over MCP) follow their own
  section's host scope,
  and records that apply to every host (alert rules, log parsing rules, project
  templates, service blocks, compose fragments, registries, adding a host) need
  write on every host (GHSA-q958-wv77-w8v9, GHSA-8p2j-cx9q-w3xj).

### Added

- **Quarantined hosts are visible on the Hosts page**, with a badge and the
  reason, and an admin can fix a TCP host there: **Edit connection** changes
  its address and TLS certificate, client certificate and key (an empty field
  keeps the stored one, which is never shown). The server's validation message
  appears in the form, and a save that does not lift the quarantine says so.
- **Troubleshooting shows when the checks last ran**, as a fifth tile, and the
  **Run diagnostics** button keeps its spinner long enough to be seen, so a
  rerun with the same results no longer looks like it did nothing.

### Changed

- **The UI follows per-host write access.** Downloads that need write
  (export, file downloads, image save) appear only where the account can write
  on the host being viewed (the local host counts as local whichever way it
  is selected), Profile → Access says where a write applies ("change on local
  + 1 host, view elsewhere", "change on the local host only"), and every
  control that changes a record applying to every host is disabled with an
  explanation for an account that can't write it on every host: creating,
  editing, toggling, duplicating, renaming and deleting registries, alert
  rules (and importing them), log parsing rules, presets, service blocks and
  shared definitions (also from the New project builder and "Save as preset"
  in the editor), and adding a host. Presets, service blocks, shared
  definitions and alert rules open read-only instead, saying why.
- **Moving a project that allows host paths** explains, before saving, that
  keeping the setting needs write access to Hosts on the new host, and the
  refusal says to untick "Allow host paths" or ask an admin. Moving a project
  to the local daemon turns the setting off instead of asking for that access.
- Routine Go, npm and GitHub Actions dependency updates, among them the Docker
  client (moby API 1.57), the MCP Go SDK 1.9 and SQLite 1.64. The Topology
  graph moves to React Flow 13; it keeps its dark theme and the same fit
  padding. The test-only `ws` package goes to 8.23.1 (GHSA-37g9-w4hg-h9qr, a
  dev dependency, not in the shipped binary).

### Fixed

- **`--restore --force` really restores.** After a crash the old database's
  `-wal` file stays in the data dir, and SQLite replayed it over the restored
  database, which then silently opened with the old data. Restore now unpacks
  into a staging folder, moves the old database, its `-wal`/`-shm` files and the
  project folders into `pre-restore-<time>-…/` (nothing is deleted) and only
  then puts the restored copy in place. Project folders are replaced instead of
  merged, so no file of an old project ends up in a restored one. A corrupt
  archive (a bad gzip checksum included), one without the database or with an
  unreadable database, or a failed step leaves the installation as it was; the
  swap is flushed to disk step by step, and restored
  folders keep the mode (setgid/sticky included; a replaced symlink lends its
  target's) and, when run as root, the owner of the ones they replace. A
  `RESTORE-IN-PROGRESS` marker names the `pre-restore-…` folder during the swap
  (written first, also when restoring into an empty data dir);
  if the restore is killed half way, the server refuses to start and says how to
  finish or undo it (#385).
- **A backup of a running install no longer fails on a file that changes
  size** while it is read (a log a container writes into its project folder).
  Such files are stored as they were when reading began and listed at the end
  of the backup (#395).
- **A stalled SSH host no longer freezes the whole UI.** The port prober,
  diagnostics and stack file access dialled SSH while holding a lock every
  Docker call needs, and the SSH handshake itself had no time limit, so one host
  that accepted the connection and then went quiet hung every page and the
  alert monitor for all hosts. The dial now happens outside the lock and the
  handshake is bounded, and so is opening a connection to the remote Docker
  socket: a host that stops answering after the handshake has its SSH
  connection closed after 20 seconds (#386).
- **SSH connections no longer leak.** Every time a remote host's client was
  dropped (a slow health check, a host edit, shutdown) its SSH connection stayed
  open, along with a remote sshd session. It is now closed once nothing has
  used it for two minutes, so an operation still holding the old client keeps
  working. A connection dialled while its host was being edited is no longer
  kept, and a health check that fails late no longer drops the client that
  replaced it. The ssh-agent connection is closed after each login,
  and SSH diagnostics output can no longer be garbled by stdout and stderr
  arriving at once (#387).
- **Logs of containers with a TTY** (`tty: true` in compose, `docker run -t`)
  work: the live view showed `unrecognized stream: 50`, the REST and MCP log
  fetch returned nothing, and log alert rules never fired for them (#388).
- **CPU and memory alert rules no longer flap on a missed stats sample.** When
  a container's stats call failed or timed out (typically while it was pegged),
  its CPU and memory read as 0: a `>` incident announced "back to normal" and
  then fired again on the next poll, and a `<` rule fired outright. A missed
  sample now counts as no reading, and a rule's duration counts only observed
  readings: a gap restarts it, unless the incident is already open — whether
  the stats call failed or the host's container list did. A log rule that was switched off and on
  quickly could also end up with two followers and alert twice per match (#389).
- **Extracting a `.zip` no longer buffers it in the server's heap.** The upload
  was read into the process memory (up to 512 MiB, about twice that at peak),
  so a few concurrent extracts could take the server down, and a zip over
  512 MiB was cut off and reported as "not a valid .zip archive" although the
  documented limit is 4 GiB. It is now written to a temporary file in the
  system temp directory, like other uploads (on a tmpfs `/tmp` that is still
  RAM, but not the server's). An archive over the 4 GiB limit is refused with a
  413 that says so instead of "request body too large", and so is a zip with
  more than 100,000 entries or a directory over 64 MiB, whose listing alone
  would take a lot of memory (#390).
- Editing a backup job that no longer exists returns 404 instead of
  reporting success (#399).
- **A restored seed volume keeps its driver and labels.** When a failed deploy
  had removed a seeded volume, the restore recreated it as a plain local volume:
  an NFS or other driver volume came back on local disk, without its labels.
- **APT publish no longer fails when context-commander releases at the same
  time.** Both projects publish into the shared `koduj-dev/apt` repository. When
  the other one pushed first, our push was refused and the new `.deb` packages
  were missing from APT until someone re-ran the job. The publish now rebuilds
  the archive on top of the other project's commit and retries, so both
  packages end up in one signed index (#374).
- **Deploys to an SSH host use the host key trusted in Docker Commander.** A
  host trusted with **Trust this host** worked for the dashboard, but project
  deploys, builds and scans failed with *Host key verification failed*, because
  the `docker` CLI checked only `~/.ssh/known_hosts`. They now verify against
  the trusted key, like the rest of the app, and settings in the SSH client
  configuration can't accept another key or reuse an unverified connection
  (#397).
- **A backport release no longer replaces the newest version in APT, Homebrew,
  the image's `latest` tag or GitHub's "Latest" release.** The APT publish used
  whatever release was marked latest instead of the tag that triggered it, the
  Homebrew formula was rewritten for every tag, `latest` on ghcr.io moved to any
  stable tag, and GitHub marked every new release "Latest", which the update
  check reads, so tagging a patch for an older line would have downgraded
  installs or hidden the newer version. All of them, and the `X.Y` image tags,
  now follow the newest `vX.Y.Z`, even when releases land close together, and
  `latest`/`X.Y` only ever point at an image the release has signed. A new
  **Publish** workflow does this after every release (#396).
- **Failed actions say so.** Start, Stop and Restart of a container (list and
  detail, and bulk actions) show the server's error, e.g. "port is already
  allocated", and so does a failed "Ack all" of alerts or image build. A failed
  Stop/Restart/Remove of a stack, which the server reports as `{ok:false}`, and
  a busy stack (409) show an error instead of looking successful. Delete,
  revoke and toggle actions on Hosts, Registries, Backup jobs, MCP tokens,
  sessions and OAuth clients, alert rules, webhooks, maintenance windows, log
  parsing rules and Users report a failure instead of looking done (#391).
- **Project Down asks first.** The Down button in the project list and in the
  editor runs `docker compose down`, which removes every container and network
  of the project; it now asks for confirmation like every other removal
  (#392).
- **Log lines no longer appear twice after a reconnect.** When the live
  connection came back (a restart, a proxy timeout, a laptop waking up) the
  last 300 lines of a container's logs, or 100 per container in Logs, were
  added again, and a subscription made while disconnected was sent twice
  (#393).
- **An ended session goes back to the sign-in screen.** When the session
  expires or is signed out from another device, the first refused request
  signs the tab out, with a note saying why, instead of pages showing empty
  lists and actions failing silently. An open dialog is closed and none opens
  over the sign-in screen (the refused action's own error included), the live
  connection stops retrying until the next sign-in (also after signing out,
  and without a second connection when signing straight back in), the host
  chosen in the sidebar is forgotten along with the host list, and an image
  build refused for a lost session signs out too (#394).
- **The host switcher and the pages agree on the host.** When nothing usable
  was stored, the switcher showed a fallback (the first host, for an account
  that can't see the local one; or the local host, in place of a disabled one)
  while pages asked the local host or the stored one, and were refused. The
  host it shows is now the one pages use.
- **Typing while a file saves is kept.** In the project and template editors,
  text typed while Save was in flight was replaced by the saved copy, also
  when it was typed back to the original text (#398). If the saved file is
  deleted (from another tab) before the editor reloads, the editor no longer
  carries its text into the file it falls back to, where the next Save would
  have written it; text typed since the save stays open under the deleted
  file's name, and Save recreates it.
- The alert feed ignores a slow answer for filters that have since changed,
  and opening a second confirmation dialog while one is open closes the first
  as cancelled instead of leaving it waiting forever (#400).


## [1.7.4] — 2026-11-16

### Added

- **Diagnostics for Docker Commander itself.** Admins get a Docker Commander group
  on the Troubleshooting page. It shows how the instance is installed and whether
  Update & restart can run, what the systemd sandbox hides, data-directory paths
  the service can't write (e.g. root-owned after a restore), access to the local
  Docker socket, which local stacks' compose files it can't read or save, and
  whether `docker compose`, `buildx` and `trivy` are found. It runs even when the
  host checks fail, and only reads.

### Changed

- Routine Go, npm and GitHub Actions dependency updates (minor/patch only).
  The indirect OpenTelemetry modules go to 1.47.0, which fixes
  GHSA-q7gw-24fr-5p69 (an attribute length limit that could be bypassed).

### Fixed

- **Update advice in the Docker image.** When a newer release was out, the banner
  in the Docker image said the binary's directory wasn't writable and suggested
  `sudo dockercmd --self-upgrade`, which can't work there: the image has no `sudo`,
  and a binary replaced inside a container is lost when it's recreated. It now says
  the instance runs in a container and to pull the new image and recreate it, and
  the in-app install is refused there before anything is downloaded (#364).
- **Live-refreshed lists no longer jump back to an older state.** Images,
  Networks, Volumes and Containers reload on every Docker event (and Containers
  also every 4 s). When an older reload answered after a newer one, as can happen
  with a slow or remote host, it overwrote it, and a removed object could
  reappear until the next event. Only the latest answer is applied now (#367).
- **Write-access checks count a directory's execute bit.** The checks that open
  a stack read-only when its compose file can't be saved, and that hide Update &
  restart when the binary can't be replaced, asked only for write permission on
  the directory. A directory without the execute (search) bit passed, and the
  Save or update then failed with "permission denied" (#369).
- **Clearer hint for a missing stack compose file.** It used to suggest only a
  missing bind mount in a container; it now also says the file may have been moved
  or deleted since the stack was started, which is the usual case.

## [1.7.3] — 2026-11-06

### Changed

- Routine Go, npm and GitHub Actions dependency updates (minor/patch only).
  `happy-dom`, used only by the frontend tests and not shipped, goes to 21.0.4,
  which fixes GHSA-834v-8h66-3h79 (code execution through an import alias when
  parsing untrusted HTML).

### Fixed

- **Pages update when something changes outside them.** Topology, Images,
  Volumes and Networks loaded once and then stayed as they were, so a container
  started from a terminal or a compose deploy only showed up after a reload. They
  now refresh on Docker events, like the dashboard already did, and Containers
  refreshes on them too instead of waiting for its poll. Topology keeps the graph
  as it is when nothing in it changed, so dragged nodes stay put.
- **Live updates survive a restart.** When the Docker daemon or Docker Commander
  restarted, the events stream ended and views stopped updating until a page
  reload. It now reconnects (backing off up to 15 s) and refreshes the open view
  once it is back, since events from the gap are lost. All views share one
  connection instead of opening one each.
- **No "Update & restart" button that can't work.** On a .deb/.rpm install the
  in-app update always failed with "read-only file system": the packaged unit only
  makes `/usr/local/bin` writable, and the binary lives in `/usr/bin`. Docker
  Commander now checks first, without writing anything. When the install can't run,
  the banner still announces the release, but says how to update instead of
  offering the button: the `apt`/`dnf` command for a package install,
  `sudo dockercmd --self-upgrade` when the binary's directory isn't writable.
  Auto-apply stays off there instead of failing every six hours. A packaged binary
  is never replaced by self-update, from the web UI or `--self-upgrade`; the
  package manager owns it. See [Deployment](docs/deployment.md#self-update).
- **Compose file of a stack under `/home` couldn't be opened, with no hint why.**
  Under the systemd unit the server runs as `dockercmd` with `ProtectHome=true`,
  so a stack started from a home directory failed with a bare
  `open …: permission denied`. The error now says which user can't reach the file
  and why, and [Deployment](docs/deployment.md#linux-systemd) shows how to
  allow the directory. A failed save explains `ProtectSystem=strict` the same way.
- **Stacks offered an editor for a compose file it couldn't save.** A file the
  server can read but not write back (another owner, or `ProtectSystem=strict`)
  now opens clearly marked **Read-only**, with the reason, and without Save.
  Redeploy stays available.

## [1.7.2] — 2026-10-20

### Added

- **Serving under a path.** Docker Commander can now run behind a reverse proxy at
  a path of a shared host, e.g. `https://example.com/dockercmd/`, not only at the
  root of its own (sub)domain. It reads the prefix from `X-Forwarded-Prefix`
  (`DC_FORWARDED_PREFIX=0` ignores the header) or from the new `DC_BASE_PATH`.
  The page, assets, API and WebSockets all stay under it.
- **OAuth MCP connectors under a path.** Set `DC_MCP_PUBLIC_URL` to the URL with
  the path. Docker Commander then answers OAuth discovery at the root of the host,
  where clients look for it (`/.well-known/oauth-authorization-server/dockercmd`);
  the proxy has to route those paths to it. A proxy that forwards only the path
  still works with clients that try OpenID Connect discovery under it.
  `DC_MCP_PUBLIC_URL` is now checked at startup: it has to be an `http(s)` URL
  with a host and a plain path, or the server won't start.
  See [Deployment](docs/deployment.md#serving-under-a-path).

### Changed

- **Settings are checked at startup.** A value that doesn't parse used to fall
  back to its default without a word, so `DC_SELF_UPDATE=false` left self-update
  enabled and `DC_METRICS_RETENTION=1d` kept 6 hours. Such a value now stops the
  server with an error naming the setting, unless a command-line flag overrides
  it. On/off settings accept `1`/`0`, `true`/`false`, `yes`/`no` and `on`/`off`.
  `DC_ACME_DIRECTORY_URL` must be an https URL.
  See [Deployment](docs/deployment.md#configuration).
- An unknown `DC_…` key in the config file (usually a typo) and a line that isn't
  `KEY=VALUE` are logged as warnings at startup.
- Routine Go, npm and GitHub Actions dependency updates (minor/patch, plus
  `happy-dom` 21 for the frontend tests). `@codemirror/language` is now a direct
  dependency at 6.13, which `@codemirror/legacy-modes` 6.5.5 requires.

### Security

- **Webhook URLs and header values are no longer shown.** The webhook list
  returned them to anyone who could read Alerts, the built-in Viewer role
  included, and `webhook.create` wrote the URL into the audit log. The list now
  shows the name, method, host and header names only. Audit records keep just
  the host, and records written before are cleaned up on the next start.
- **Only an admin can add or delete a webhook.** A webhook picks where the server
  sends requests, and the first bytes of the reply are stored on the alert. With
  write access to Alerts it could reach internal services and read their answers.
  Anyone with Alerts can still attach an existing webhook to a rule.
- Behind a path prefix, the session cookie is scoped to that path, so other apps
  on the same host don't receive it.
- A request carrying `X-Forwarded-Prefix` counts as proxied, so it no longer
  qualifies for the localhost 2FA exemption.

## [1.7.1] — 2026-10-09

We switched on GitHub's CodeQL code scanning only after 1.7.0 had shipped, so its
first scan ran against a released version. This release fixes what that scan
found, and from now on every change is scanned before it ships.

### Security
- **The SSH host-key probe no longer authenticates.** The **Test** step of adding
  an SSH host connects to a server whose key nobody has approved yet; after
  taking the key it went on to sign in, which told that server every public key
  in the SSH agent and the default key files. It now stops right after key
  exchange. (CodeQL `go/insecure-hostkeycallback`.)
- **The logout cookie is `Secure` on HTTPS,** like the session cookie it
  replaces. (CodeQL `go/cookie-secure-not-set`.)
- **The CI and Homebrew workflows run with a read-only `GITHUB_TOKEN`.**
  (CodeQL `actions/missing-workflow-permissions`.)
- **File operations stay inside their folder even if a symlink appears
  mid-operation.** Names were already checked, symlinks included, but only
  before the file was touched; a link swapped in between the check and the use
  (by a container that has the project folder mounted, say) could still carry
  it outside. Project and template files, imports, the recovery export, backup
  and restore, and the bind folders a remote deploy copies now all go through
  Go's `os.Root`, which refuses to leave the folder at the moment of use. A
  `--restore --force` over an existing install also no longer writes through a
  symlink already in the data dir that points out of it.
  (CodeQL `go/path-injection`, `go/zipslip`.)

### Fixed
- **`--backup` now names a linked `projects/` (or template/revision) folder.**
  The manual says skipped links are listed; a link one level down was, but a
  whole folder moved to another disk and linked back was left out silently,
  and so was one whose disk was unplugged.

### Changed
- **The README is a short landing page.** What Docker Commander is for, the
  features as one-line lists linking to the manual, and a quick start. The rest
  moved into the manual: [Installing](docs/install.md),
  [Configuration](docs/configuration.md), [Docker versions](docs/compatibility.md),
  [Security model](docs/security.md) and [Architecture](docs/architecture.md).
  New screenshots of the deploy preview and deploy history (also in the README),
  project secrets, domains and Top talkers.
- Routine Go, npm and GitHub Actions dependency updates (minor/patch only).

## [1.7.0] — 2026-10-09

### Security
- **A port scan stays with the account that ran it.** The dashboard kept the last
  scan in the browser per host only, so the next account to sign in on that
  browser saw it, read-only accounts included. It is now stored per account, and
  signing out clears every stored scan.
- **The localhost 2FA exemption no longer reaches through a local reverse
  proxy that isn't in `DC_TRUSTED_PROXIES`.** Such a proxy connects from
  127.0.0.1, so with the exemption on, every request it relayed from the
  internet skipped the second factor. A loopback request that carries a proxy's
  forwarding header (`X-Forwarded-For`, `Forwarded`, `X-Real-IP`, `Via`, …) now
  counts as remote. A proxy that adds none of these can't be detected: list it
  in `DC_TRUSTED_PROXIES`, or keep the exemption off behind a proxy.
- **Unreadable policy rules no longer switch every check off.** A stored value
  that couldn't be parsed was read as "all rules off", so every deploy went
  through unchecked. Deploys now refuse and say to save the rules again; the
  Policy rules page still opens so that can be done.
- **A recovery bundle's domain mappings get the same checks as the UI.** The
  import only checked the TLS mode, so a bundle could map Docker Commander's own
  admin hostname (the embedded proxy would then serve it to a container), an
  invalid hostname, a missing service or an out-of-range port. Such rows are
  now skipped with a warning.
- **Read-only access no longer downloads raw content.** Exporting a container's
  filesystem, downloading a file from a container or a volume, and saving an
  image are GET requests, so a read-only account could do them, although it
  only ever sees lists and metadata of these. They now need write access.
  Downloads of what a reader already sees in full (project and template files,
  exported alert rules) are unchanged.
- **The Docker-socket policy check now catches a socket reached through a parent
  directory.** Binding `/`, `/var/run`, `/run` or a rootless `/run/user/<uid>`
  gives the container the socket, but only the `docker.sock` paths themselves were
  recognised.
- **A deploy writes nothing to the target host before the policy check passes.**
  This applies to the REST deploy, the MCP deploy and a revision restore.
- **OAuth refresh-token rotation is one transaction** and checks that the session
  is still alive. A revoked session can no longer refresh, and a crash can no
  longer leave a session without a valid refresh token.
- **The masked-secret fingerprint uses an HKDF-derived key** instead of the AES key
  itself.
- **Deleting a project removes its revision snapshots.** They are zips of the whole
  project directory, secrets included, and were left on disk.

### Added
- **Change your own password** in *Profile → Account* (`PUT /api/auth/me/password`).
  It needs the current password, ends every other session and keeps you signed in
  on the device that made the change. Directory (LDAP) accounts change theirs in
  the directory.
- **`-log-file` / `DC_LOG_FILE`** writes the log to a file instead of stderr,
  rotated at 10 MiB with one older copy. The Windows Scheduled Task installer
  (`install-windows.ps1`) uses it, so a task-run server keeps a log in its data
  dir like the native service does; before, the task's output went nowhere.
- **Resources page** (Observability → Resources). CPU, memory and network per
  container and per stack, refreshed every 5 s. A Network tab with the top talkers
  as an average rate over a window. A Disk tab with the size of every image,
  container, volume and build-cache record, what an image shares with others, and
  what a prune would free. See `docs/resources.md`.
- **Settings → Data retention.** The alert feed, its delivery records, the audit
  log and project revisions used to grow forever. A daily purge now deletes what
  is older than a per-area limit. It is on by default: 90 days for alert events and
  deliveries, 365 days for the audit log (30 at the minimum), and the newest 50
  revisions per project (3 at the minimum, with their snapshot files). Each area
  can be kept forever. **Purge now** runs it on demand. The page shows what the last
  run deleted. If the saved policy can't be read, nothing is deleted. On upgrade
  the first purge removes older history; see `docs/settings.md`.
- **Alerts feed.** Repeats are hidden by default (tick *Show repeats*). The row that
  started a condition shows **still firing · 27m** and the number of repeats.
  Event kind and the silenced state are icons in their own column.
- **Backup jobs keep a run history.** Output, exit code, duration and trigger of
  each run (newest 200 per job), opened from the History button or the status
  badge. A failed *Run now* opens the log.
- **Maintenance windows log when they start and end**, with scope and duration. An
  alert that a window silenced says so on its log line.
- **Embedded per-container reverse proxy (phase 2 of "Per-container domain +
  TLS").** Domain mappings (phase 1) now actually route traffic: opt-in
  (`DC_PROXY_ENABLED`, off by default — it's a second public-facing surface
  distinct from the admin UI/API), and only active when Docker Commander's
  own admin domain is already in ACME mode. The proxy shares that **same**
  listener, dispatched by SNI/Host — the admin domain goes to the existing
  UI/API, every mapped domain gets its own ACME certificate (cached
  separately from the admin one) and is reverse-proxied to the actual
  running container. **Local-host projects only** in this phase — a mapping
  for a remote-host project is recorded exactly as before but never served,
  and a mapping with no live, matching backend gets a clean `502`. Every
  resolved backend comes from Docker's own live port data for the actual
  matching container, never from the stored config directly, and a request
  whose TLS SNI disagrees with its HTTP Host is rejected outright rather
  than risk the two independent dispatch points (certificate selection vs.
  request routing) disagreeing. Only mappings in the `acme` TLS mode are
  served or issued a certificate (a recovery bundle carrying any other value
  is skipped with a warning on import), and the local host is always
  resolved by its own row — if it has been deleted the proxy refuses rather
  than fall back to whichever remote host is first. Remote-host reachability
  and polish (cert-expiry UI, HTTP→HTTPS redirect) remain open for a later
  phase.
- **Network alert rules + Top talkers.** Two new ways to act on the network
  telemetry that already shipped: an existing **resource** rule can now
  threshold on network RX/TX rate (bytes/s, same live figure the dashboard
  shows), and a new **network** rule type fires when dropped packets or
  interface errors *increase* by at least a chosen amount within a window —
  never on their absolute value, since a drops counter that has sat at a high
  total since a bad afternoon last month is not an incident. Separately, a new
  **Top talkers** dashboard widget (its full table is the **Network** tab of
  the new Resources page) ranks running containers by throughput — averaged over a
  **stored window** (5 min / 15 min / 1 hour), never a point-in-time poll
  sample, which reorders itself every poll and is unreadable.
- **Domain mappings (phase 1 of "Per-container domain + TLS").** A project
  can now record that a domain (e.g. `app.example.com`)
  should route to one of its compose services' ports — manage them from the
  new **Domains** button on a project's card. Phase 1 is the storage and UI
  (the embedded reverse proxy above is what makes a saved mapping live). A
  domain must be a real FQDN (no wildcards, no IP
  literals), is unique across every project (two projects can't fight over
  the same public hostname), can't collide with Docker Commander's own
  configured admin domain(s), and — when the `docker compose` CLI is
  available — must name a service that actually exists in the project's
  current compose file, resolved with every Compose profile enabled so a
  service gated behind one is still mappable. A domain is matched
  case-insensitively for uniqueness (`App.Example.com` and `app.example.com`
  are the same hostname) and internationalized domains using punycode
  (`xn--…`) are accepted. RBAC reuses the project's own "projects" section
  grants, the same as project secrets and drift ignores. A project's domain
  mappings are included in the portable recovery bundle, same as its secrets
  and images. Editing a mapping's service/port from the **Domains** panel is
  supported (the domain itself is immutable — delete and recreate to
  repoint a hostname).
- **Controlled image updates — detection + notification (phase 1 of the
  feature; auto-apply is a later phase).** Every project's running services
  are now checked on a schedule (every 6 hours) against what the registry
  currently reports for their compose-declared tag — the same digest-drift
  check the deploy preview already does on demand, reused here instead of
  re-derived. A newly-observed digest raises an *info* `image_update` alert
  once; the same still-unresolved drift found again on a later poll is never
  renotified, but a digest that moves again (or reverts) is. Detection and
  notification only — nothing here applies an update; that, along with
  per-image ignore controls and a minimum-age/cooldown gate, is later work.
- **Self-update auto-apply policy.** Self-update already shipped (banner +
  one-tap + `--self-upgrade`, SHA-256-verified atomic replace) — this adds an
  opt-in to apply a newer release automatically, on the same 6-hour cadence
  as the existing update check, instead of waiting for an admin to click
  **Update & restart**. Off by default; when enabled, a granularity choice
  (patch only, patch+minor, or everything including major) caps how far it's
  allowed to jump — the WordPress-style default once enabled is patch+minor,
  not "auto-apply everything". The ceiling is checked against the exact
  release resolved at the moment of install, not an earlier cached status, so
  a release published between two checks can never slip past it. Serialises
  against a concurrent manual apply through the same lock the one-tap button
  already uses, so the two can never race. Every automatic apply is recorded
  in the audit log (as `update.apply`, same as a manual one, with the detail
  noting it was automatic and which policy triggered it), and every admin
  sees a one-time "you're now on vX.Y.Z — applied automatically" notice at
  next login until they dismiss it. Configurable from **Settings →
  Security**, which explains and disables the control when the update check
  or self-update itself is unavailable (`DC_UPDATE_CHECK=0`,
  `DC_SELF_UPDATE=0`, or a platform that can't restart itself) rather than
  silently accepting a policy that could never run.
- **Project secrets.** A GitHub-Actions-secrets-style store for a project: name
  a value once (`DB_PASSWORD`, `API_TOKEN`…) and reference it from the compose
  file with plain `${NAME}` interpolation instead of inlining it. The value is
  encrypted at rest, supplied as a process environment variable at deploy time
  only (never written to `.env` or any file on disk, so it can never end up in
  a revision snapshot), and can only be replaced, never read back. Everywhere a
  resolved compose value is normally shown — the Resolved tab, deploy preview,
  revision diff — a secret renders as a redacted, stable `secret:<fingerprint>`
  placeholder instead: the same value always fingerprints the same way, so a
  diff can still show *that* it changed without ever showing *what* it is.
  RBAC reuses the project's own "projects" section grants (view lists names,
  write manages them) — no separate secrets permission. Every create/update/
  delete is audited by name, never by value.
- **Alert delivery retry.** A webhook that timed out, couldn't be reached, or
  returned `429`/`5xx`, and an e-mail that failed to send, are now retried
  automatically — up to 5 attempts, exponential backoff (1m, 2m, 4m, 8m,
  16m), then it gives up. Deliberately bounded and selective: a webhook
  returning any other `4xx`, or e-mail failing because SMTP is unconfigured
  or no recipient resolves, is a configuration problem retrying won't fix,
  so those are never queued — same as before. Every attempt, retried or not,
  still lands in the same per-alert Delivery history. A maintenance window
  that starts (or is still running) by the time a retry is due makes it wait
  the window out instead of sending, without spending one of its attempts.
- **Maintenance windows.** Suppress alert *delivery* (webhook/e-mail) for
  planned work — host, compose project/stack, container, rule and/or
  severity, one-off or weekly-recurring — without turning monitoring off:
  the alert still fires and is recorded in the feed (shown with a
  **silenced** badge), it just doesn't page. A required reason and the
  author are audited on every create/update/end/delete. A successful
  **deploy now opens a short auto-silence window** for that project's own
  host+stack (default 3 minutes, configurable via
  `-deploy-silence-grace`/`DC_DEPLOY_SILENCE_GRACE`, `0` disables) —
  containers restarting or warming up right after a deploy are expected
  noise, not a fresh incident. Manage windows from the new **Maintenance**
  tab on the Alerts page, or via MCP (`list_maintenance_windows`,
  `create_maintenance_window`, `end_maintenance_window`).
  Windows are kept as history, never pruned. One can be deleted while it is
  only scheduled or once it is over; a running window has to be ended first.
- **Volume backup jobs.** A trigger-and-status wrapper around your own backup
  command (restic, borg, or anything else already pointed at its own
  repository) — not a backup engine of our own: no repositories, retention
  policies or storage backend. A job runs its command inside a short-lived
  Docker helper container against a single named **volume** or every named
  volume a **project** actually created (found via Docker Compose's own
  `com.docker.compose.project` label, not guessed from the compose file),
  on a plain "every N minutes" interval or on demand via **Run now**, and
  records ok/failed, exit code and captured output as run history (capped at
  the 200 most recent runs per job, so a short interval can't grow the
  database unbounded). A small status badge on the volume or project shows
  the last outcome. Credentials the command needs (e.g. `RESTIC_PASSWORD`)
  go in as an environment map, encrypted at rest and never returned by the
  API once saved — and can be explicitly cleared from a job's edit form, not
  just replaced. Admin-only — configuring one is arbitrary-command execution
  plus a stored secret, the same class of surface as policy rules and the
  recovery bundle above.
- **Per-session MCP token revocation.** Revoking used to mean removing an
  entire OAuth client (a connector's registration), which also killed every
  other session that connector held. Each authorization now gets its own
  stable session id, carried across refresh-token rotation, so one specific
  connector session — "sign out just this laptop's Claude Desktop" — can be
  revoked on its own: both its live access token and its refresh token stop
  working immediately, while the client's other sessions are untouched.
  Sessions are listed and revocable from a new **Sessions** tab on the
  self-service MCP Access page (your own only) and on the admin MCP overview
  (every user's).
- **Portable recovery bundle.** Export everything Docker Commander itself
  knows — every project's compose + sidecar files, host and registry
  definitions, alert rules and webhooks, image digests, and (opt-in)
  instance settings — into one `.dcbundle` file, and import it elsewhere. No
  volume data. The exporting admin chooses, per export, whether to include
  store-managed secrets (host TLS keys, registry passwords, webhook URLs,
  SMTP/LDAP passwords). A passphrase (Argon2id-derived AES-256-GCM, the same
  scheme `dockercmd backup` already uses, now shared via `internal/passphrase`)
  is optional for a bundle carrying no projects, but **required** the moment
  any project is included — a project's own files (`.env`, keys, ...) may
  carry secrets no matter what the store-managed-secrets choice was, so
  exporting one unencrypted is never allowed. Import always **inspects**
  first — a read-only compatibility check against a chosen target host
  (missing images/volumes, hosts a project references but the bundle
  doesn't carry) — before anything is written, and never overwrites an
  existing host/registry/webhook/alert-rule/project by name: a collision is
  skipped with a warning, exactly like alert rules' existing export/import.
  Instance-wide settings only apply when explicitly opted into
  (`applySettings=true`) — a restore onto a live instance never silently
  repoints its mail relay or feature flags. A project's own secrets travel
  the same way: names are always carried (harmless metadata), values only
  when the export included secrets, and import restores them before
  validating the project so a required `${NAME:?...}` interpolation doesn't
  reject it. Admin-only.
- **Deployment plan / diff.** Before deploying a project, **Preview** shows
  exactly what would change: services added / recreated / left running as
  orphans, image and registry-digest changes (catches a mutable tag like
  `:latest` overwritten upstream since the last deploy, even when the tag
  string itself didn't move), and — for anything already running — env,
  published ports, volumes (shown as `source:target`), networks, restart
  policy, resource limits and healthcheck differences — env diffs show the
  actual values, not just which keys changed — each flagged with whether
  applying it recreates the container. Every comparison is one-directional:
  it only flags a field the compose file actually declares and disagrees
  with reality, never a field compose is silent on — knowing what compose
  has ever actually
  managed needs stored history, which the revision store below now is. A
  first-class screen (`GET /api/projects/{id}/preview`), not just the
  existing `preview_deploy` MCP tool, and it warns about unsaved editor
  changes the same way Deploy/Down/Restart already do.
- **Drift detection.** The deploy preview above doubles as this: any drift
  found — a container's actual config no longer matching the compose file —
  can be reviewed and **ignored** (scoped to the specific service, kind AND
  value, e.g. accepting today's resource-limit change on `web` never silences
  a different resource-limit change on `web` tomorrow), which keeps it
  visible but excludes it from the active count, and is fully reversible
  (**unignore**). A successful deploy clears a project's ignores, so one
  never silently outlives the state it was reviewed against. A **Reconcile
  now** button in the same view redeploys immediately (forcing a fresh image
  pull, so a mutable tag that moved on the registry actually gets fetched) to
  fix whatever's left active.
- **Deployment revisions and rollback.** Every successful project deploy is
  now recorded as an immutable revision — its compose file and every sidecar
  file, profiles, target host, the image reference *and the digest actually
  running* per service, validation state, output, author and reason — with
  a new **History** view. **Diff** compares any revision against another, or
  against what's running right now, reusing the exact same plan/diff engine
  (down to the env diff, key AND value — the same values the compose file
  and the existing Resolved preview already show at this permission level).
  **Restore** validates the old snapshot — compose resolution, deploy
  policy, and the digest-pin override that stops a mutable tag from
  quietly swapping in a different image — entirely against a staging copy;
  the live project directory is only ever touched by a single atomic swap
  once every check has passed, and any later failure (including the deploy
  itself) restores exactly what was there before. Redeploys with the
  revision's own profiles and becomes a new revision itself — history only
  grows forward, it's never rewritten. Never touches named volumes. The
  project editor picks up the restored files and profiles immediately,
  without needing to be closed and reopened.
- **A new Troubleshooting tab** runs a battery of read-only sanity checks
  against the selected Docker host and reports each as OK/warning/failed/
  skipped: overlapping Docker network subnets, duplicate host port bindings,
  containers logging without a rotation limit, and dangling (unused)
  networks/volumes. Exposed via the REST API (`POST /api/diagnostics/run`)
  and as an MCP tool (`run_diagnostics`), gated by a new `diagnostics`
  permission section.
- **Automatic HTTPS via ACME (Let's Encrypt).** `DC_ACME_DOMAINS` obtains and
  renews a browser-trusted certificate for a public host with no reverse
  proxy in front, instead of a static `DC_TLS_CERT`/`DC_TLS_KEY` pair —
  `DC_ACME_EMAIL`, `DC_ACME_CACHE_DIR` and `DC_ACME_DIRECTORY_URL` (to test
  against Let's Encrypt's staging directory) round it out. Uses the `tls-alpn-01` challenge, so no separate port-80
  listener is needed.
- **Image vulnerability scans can now be triaged.** Select one or more CVEs in
  a Trivy scan's results and **ignore** them in bulk — the decision is global
  (keyed by CVE id, not per-image), so reviewing one finding once hides it
  wherever else it turns up. Ignored rows hide by default; a "Show ignored"
  toggle brings them back with an un-ignore action.
- **Logs: download the currently-filtered view as a `.log` file** — the
  aggregated Logs page respects whatever source/level/search filter is
  active and exports exactly what's on screen, one line per entry with a
  full timestamp.
- **Troubleshooting now also checks the host itself**: a Docker network's
  subnet overlapping one of the host's real network interfaces (the
  corporate-LAN/VPN collision that prompted this feature), a bridge
  network's MTU not matching the host's default interface, and low free
  disk space where Docker actually stores its data. These probe the host
  over SSH for a remote host (adapting to whatever `ip`/`ifconfig`/`ipconfig`
  the target offers — Linux, macOS or Windows) or directly for the local
  daemon; a host reached only over plain TCP, with no shell access, reports
  these checks as **skipped** rather than guessing.
- **Policy checks before deploy.** Seven deploy-time rules — privileged
  containers, host network/PID namespace, a Docker socket mount, an unpinned
  (`:latest`) image, missing resource limits, missing healthcheck — each
  independently configurable as **off / warn / block** under the new
  **Policy rules** admin page. A **warn** violation asks the operator to
  confirm before the deploy runs; a **block** violation refuses it outright,
  with no per-deploy override — only changing that rule's mode gets past it.
  Every rule defaults to **off**: most existing compose files have no
  healthcheck or resource limits, so enabling anything by default would have
  demanded a confirmation dialog on nearly every ordinary deploy across every
  existing install. Adds zero overhead when every rule is off — the compose
  config is only resolved for evaluation once at least one rule is enabled.

### Changed
- **The user manual reads more plainly.** The pages now have a *Common tasks*
  section with short recipes for what people actually do there, followed by a
  tighter reference. Several statements that no longer matched the app were corrected
  along the way, and the Troubleshooting page has its own chapter.
- **Menu.** Policy rules, MCP Admin and Recovery bundle are now tabs in Settings
  (`/settings?tab=policy|mcp|recovery`). Backup jobs moved to Storage, next to
  Volumes. The old `/policy-rules`, `/mcp-admin` and `/recovery` URLs no longer
  work and don't redirect. The API paths are unchanged.
- **Top talkers** has no page of its own. Its table is Resources → Network, and
  the dashboard panel links there.
- **Dashboard disk tiles.** The Images tile now shows the image total with shared
  layers counted once (it used to add up every image's size). The *Layers total*
  tile is gone. Build cache leaves out records marked shared.
- **Maintenance windows and repeats.** While a window is open, the `firing` and
  `resolved` of a silenced condition are stored, but its `repeat` re-announcements
  are not (they are still logged). When the window ends and the condition is still
  true, the next check delivers it as a `firing`, not as a `repeat`. Silenced
  events no longer show a toast.
- **A closed maintenance window can't be edited.** After it has been ended or has
  expired, only Delete is left (the API returns `409`).
- **Docker SDK moved from `github.com/docker/docker` to `github.com/moby/moby/client`
  (+ `moby/moby/api`).** The old Go module is frozen at 28.5.2 and will never
  receive another fix, so every future daemon CVE would keep flagging this
  project even though only the client half of it was ever imported. The new
  modules are the maintained line. No feature change, and the documented
  minimum stays Engine API **1.43** (Engine 24) — the new SDK's own floor is
  lower (1.40), so nothing narrowed. Worth knowing: a malformed network
  **subnet** or **gateway** is now rejected by Docker Commander itself with a
  message naming the field, instead of by the daemon.
- **The Docker version compatibility matrix now also covers Engine 29** (nightly
  `compat.yml`, plus a pinned `29.7.2` patch job), following its GA. Docs updated
  to match ("Tested Engine majors", tier 6 in `docs/testing.md`).
- **`dockercmd --self-upgrade` now checks write access before downloading**,
  instead of fetching the full release asset and only then discovering it
  can't write the target directory. From an interactive terminal, a failed
  check now offers to re-exec elevated (`sudo` on Linux/macOS, a UAC prompt
  on Windows) rather than just failing.

### Fixed
- **A failed restore on a remote host puts the seeded volumes back.** The restore
  copied the revision's files into the volumes the running containers mount and
  then deployed; if anything after that failed, only the project folder was
  rolled back, and the containers kept reading the older revision's files. The
  volumes are now saved first (up to 2 GiB in all; over it the restore is
  refused before anything changes) and restored on any failure, owners
  included. A seed that failed part-way also left its helper containers
  running, which kept a new volume mounted so it couldn't be removed.
- **A project runs one operation at a time.** A restore swaps the project folder
  and deletes the old one, so an editor save made while it ran answered OK and
  was then lost. Deploy, down, restart, restore, file writes, uploads, deletes,
  settings and deleting the project now take the project in turn; the second
  one is refused with `409` and told what is running. Stack actions on a
  project's stack (start, stop, restart, remove, in Stacks or over MCP) wait
  their turn the same way.
- **A revision restore that trips a Warn-mode policy rule can be confirmed.** The
  deploy-history dialog never sent the confirmation, so such a restore was
  refused with no way past it in the UI. It now asks, like a deploy does.
- **Download buttons follow write access.** Export, file and folder downloads and
  image **Save** need write access since this release, and a refused download
  opened a bare error page. They are now shown only to accounts that may use them.
- **Maintenance windows:** **Delete** is offered only before a window starts or
  once it is over, matching the server. Past windows are folded under **Past
  windows**, 50 at a time, since they are now kept as history.
- **The MTU check says what it compared.** It compares only bridge networks that
  set their own MTU, but its OK result said every bridge network matched. It now
  counts the ones it compared and the ones left on Docker's default.
- **Sizes in the UI are labelled in binary units** (`KiB`, `MiB`, `GiB`), like the
  alert messages; they were counted in 1024s but labelled `KB`/`MB`/`GB`. The
  memory fields and a network rule's threshold now say `MiB` and `MiB/s`.
- **UI text that said the wrong thing:** the Features tab now says disabled
  sections stay reachable for admins; the container **Changes** tab compares with
  the image, not "since start"; blank limits in container **Settings** stay as
  they are rather than being "sent as 0 (unlimited)"; Stacks no longer promises
  compose deploys "coming next"; the *diagnostics* section is labelled
  **Troubleshooting** in the permission lists.
- **An account whose only second factor is a passkey is no longer sent to the
  authenticator enrolment screen at every sign-in.** The gate checked for an
  authenticator app only, so with 2FA enforced such an account couldn't reach the
  app without pairing one.
- **An account whose only second factor is a passkey can add another one.** The
  Security tab asked for the password only when an authenticator app was paired,
  while the server asks whenever any second factor is, so adding a factor was
  refused with no field to type the password in.
- **An MCP write spends one unit of the control rate limit.** `acknowledge_alert`,
  `deploy_project` and `down_project` check a second scope (the alert's or the
  project's host) and spent a unit for each check, so they used up the 30-a-minute
  ceiling twice as fast.
- **Alert messages label sizes in binary units** (`KiB`, `MiB`, `GiB`). They were
  counted in 1024s but labelled `KB`/`MB`/`GB`.
- **Backup jobs work with images that have an `ENTRYPOINT`, such as
  `restic/restic`.** The command replaced only the image's CMD, so restic's
  entrypoint ran `restic sh -c "…"` and every run of the default image failed.
  The command now replaces the entrypoint and runs as `sh -c <command>`.
- **`dockercmd --make-certs` honours `--data-dir`.** It wrote into the default
  data dir, which under `sudo` on a packaged install is root's own config dir,
  not `/var/lib/dockercmd`. Run as root, it now also prints the `chown` the
  service user needs to read the key.
- **MCP `scan_image` and `run_diagnostics` are audited**, as `mcp.image.scan`
  and `mcp.diagnostics.run`, like their REST counterparts. Both are writes (a
  scan pulls the image and runs Trivy; diagnostics run commands over SSH) but
  left no audit entry over MCP.
- **A Project's stack can no longer be edited or redeployed from Stacks.** The
  Stacks editor offered Save and Redeploy for any stack whose file it could
  reach, including the ones Projects deploy, which bypassed the project's
  revisions and policy checks. Such a stack now opens read-only with a note to
  use Projects.
- **Building an image uses the credentials stored under Registries**, so a
  Dockerfile whose `FROM` is a private image builds. The Build dialog sent no
  credentials, and such a build failed even with the registry stored. Only the
  registries the Dockerfile pulls from (`FROM`, `COPY --from=<image>`) get
  their credentials sent: the daemon, possibly a remote host, never sees the
  rest. The uploaded context is now limited to 2 GiB, like other uploads.
- **The Windows service keeps a log.** It wrote to a console the service doesn't
  have, so its log was lost, while the installer pointed at the Event Viewer,
  where nothing was written. It now writes `dockercmd.log` in the data dir,
  rotated at 10 MiB.
- **`dockercmd --backup` no longer writes to what it backs up.** It opens the
  database read-only and without migrations. A data dir with no database is now
  refused instead of backed up as a new empty one (which happened with
  `sudo dockercmd --backup` on a packaged install without `--data-dir`), and a file
  that isn't a Docker Commander database is refused and left untouched.
- **The systemd service can listen on port 443.** The unit grants
  `CAP_NET_BIND_SERVICE`, which HTTPS via Let's Encrypt on 443 needs. Packages
  (.deb/.rpm) get the new unit on upgrade. An install made with
  `--install-service` keeps its old unit until you run
  `sudo dockercmd --install-service` again and then
  `sudo systemctl restart dockercmd`.
- **Sections granted through a role show up in the menu.** The menu read only
  the account's own sections, so a page reachable through a role had no menu
  entry. The section picker for a new MCP token had the same gap.
- **Deploys pull private images with the credentials stored under Registries.**
  Project deploys, revision restores, MCP deploys and stack redeploys on the
  local daemon now give `docker compose` a temporary Docker config with those
  credentials (private to the server user, deleted when the run ends). Before,
  compose only had the server user's own `docker login`. Your existing Docker
  config is kept, and a stored credential takes precedence over a credential
  helper or `DOCKER_AUTH_CONFIG` entry for the same registry. A stored
  credential that can't be decrypted, or a Docker config that can't be read, no
  longer stops the deploy: it is skipped and named in the deploy output.
  **Exception:** a CLI stack on an SSH host runs `docker compose` on that host,
  which keeps using that host's own `docker login`; the redeploy doesn't copy
  the stored credentials there, and its output says so.
- **The Audit log shows each entry's detail and host.** Both were recorded and
  returned by the API but never displayed, so the page couldn't say how a
  sign-in happened or on which server a container was stopped. The search now
  covers them too. A host the account can't see is shown by its id.
- **Audit entries record the host an action really reached.** An action on the
  local daemon (the default, with no host chosen) used to be recorded with no
  host at all, and so did every project action and every action taken through
  MCP, even on a remote host. Entries with no host are shown to every reader of
  the audit log, so a reader limited to some hosts could see deploys and MCP
  actions on hosts outside their scope. Project actions now name the project's
  host, backup jobs their job's host, host settings and alert acknowledgements
  that host, and everything that talks to Docker the daemon it reached, including
  an MCP call refused before it got there. Something spanning several hosts (a
  maintenance window for more than one host, acknowledging all alerts across
  hosts) is shown only to readers who see every host. Entries written before 1.7.0 can't be
  corrected and keep showing no host.
- **A busy host can no longer empty a scoped reader's audit log.** The host
  scope is applied in the query, before the limit; it used to be applied to the
  newest 1,000 entries, so a reader limited to host A could get an empty list
  after 1,000 actions on host B.
- **The MCP `recent_audit` tool is limited to the hosts the caller may see.** It
  returned every host's entries to any holder of the audit section.
- **`dockercmd --backup` includes the project revision snapshots**
  (`project-revisions/`). Before, a restored database could list a revision whose
  snapshot was missing. Revision numbers are now assigned in a transaction, so two
  deploys at once can't get the same number. The recovery bundle does not carry
  revisions.
- **Image digest matching no longer reports drift that isn't there** for a
  re-tagged image, or one sharing a layer with another image, that has a single
  digest from a different repository.
- **A slow webhook can't lose its delivery record.** The send, the record and the
  retry each get their own timeout.
- **Backup job *Run now* is no longer cancelled when the browser disconnects.** A
  run can take 30 minutes. Enabling and disabling a job is now audited.
- **A redeploy preview uses the profiles of the last deploy**, so a profiled service
  is no longer shown as added or removed by mistake.
- **Build-cache "reclaimable" and the dashboard build-cache tile leave out shared
  records**, which made a prune look bigger than it is.
- **A rate below 1 B/s no longer shows as "819.2 undefined/s".**
- **Expired MCP tokens are no longer listed as active**, neither in Settings →
  MCP Admin nor in your own token list. They had already stopped working.
- **Clicking outside any modal in the app no longer also closes whatever
  modal it was opened from.** The same missing-`stopPropagation` bug as the
  Projects modals, found the same way, fixed everywhere it occurs — 26 more
  spots across 18 files, including every **confirm/prompt/alert dialog**
  (`useDialogs()`), which is the highest-impact one: it's opened from inside
  another modal far more often than not, so dismissing "are you sure?" could
  silently close the modal underneath it too.
- **The login form now works with password managers.** The username, password
  and 2FA code fields had no `name`/`autocomplete` attributes, so a password
  manager had no reliable way to recognise or fill them.

## [1.6.6] — 2026-10-05

### Changed
- Routine Go and npm dependency updates (minor/patch only), including
  `modernc.org/sqlite` 1.60.1 and `go-webauthn/webauthn`.

## [1.6.5] — 2026-09-18

### Changed
- Routine Go, npm and GitHub Actions dependency updates (minor/patch only).

## [1.6.4] — 2026-09-11

### Changed
- Routine Go and npm dependency updates (minor/patch only).

## [1.6.3] — 2026-08-31

### Fixed
- **`web/dist` builds were nondeterministic.** Tailwind's automatic
  content-detection heuristic (no explicit `@source`) would nondeterministically
  include or omit a handful of unused utility classes between otherwise
  identical builds of the same commit, which surfaced as CI intermittently
  failing its "committed `web/dist` matches `web/src`" gate on unrelated PRs.
  `src/index.css` now disables the heuristic and declares explicit `@source`
  paths instead.

### Changed
- Routine Go and npm dependency updates (minor/patch only).

## [1.6.2] — 2026-08-18

### Fixed
- **The in-app "Update & restart" button failed with "read-only file system"
  under the hardened systemd unit.** `ProtectSystem=strict` made the whole
  filesystem read-only except `/var/lib/dockercmd`, but the self-update swap
  writes its temp file into the binary's own directory and renames over it —
  so `/usr/local/bin` needed to be writable too. `deploy/dockercmd.service`
  now lists it in `ReadWritePaths`; `dockercmd --self-upgrade` from a normal
  shell was never affected, since it runs outside the service's sandbox. A
  "read-only file system" failure from any other cause now also gets a hint
  pointing at `ReadWritePaths` instead of a bare OS error string.

## [1.6.1] — 2026-08-18

### Security
- **Session tokens in the URL query string are now accepted only on a real
  WebSocket upgrade**, never on a plain REST request. The middleware fell
  back to `?token=` whenever no cookie or `Authorization` header was
  present, on every authenticated route — contrary to what its own comment
  claimed. A token in a URL routinely ends up in access logs, browser
  history, and proxies; anyone who obtained one that way could reuse it
  until it expired or was revoked.
- **Dev-mode CORS no longer reflects an arbitrary `Origin`.** `--dev` mode
  mirrored whatever `Origin` header a request carried into
  `Access-Control-Allow-Origin` while also setting
  `Access-Control-Allow-Credentials: true`, letting any same-site origin
  (e.g. another local port) read the API in the developer's session. It now
  allows only the Vite dev server's own origins.
- **SSH `known_hosts` fallback now matches by the actual host being
  connected to.** It was invoked with an empty hostname and an empty
  address, which can never match a recorded entry — a host key already
  trusted in the operator's own `~/.ssh/known_hosts` was silently treated
  as unknown instead of being honored (fails closed, but not as designed).
- **Windows: the data dir gets an explicit, locked-down ACL, on every
  startup.** The dir was only ever created with a Unix mode bit, which means
  nothing on Windows — it inherited whatever `%ProgramData%`'s own ACL
  happened to grant, potentially readable by any local account, for a dir
  holding the database, TLS private keys, and the at-rest encryption key.
  Every dockercmd startup now sets an explicit DACL (SYSTEM + Administrators,
  Full Control, no inherited access) on the resolved data dir — not just the
  one set up by `--install-service`, so a foreground run or the Scheduled Task
  installer (`deploy/install-windows.ps1`) get the same protection.
  `--install-service` additionally refuses to proceed if an *existing* dir's
  ACL already grants access beyond that — and now also checks the dir's
  **owner**, not just its ACL: a Windows object's owner can always rewrite
  its own DACL regardless of what that DACL currently says, so a directory
  someone else already owns is refused even if its ACL looks fine on paper.
  A **reparse point** (a symlink or NTFS junction) at the data dir path is
  refused outright too, and both the read and the write of the security
  descriptor happen against one already-open handle rather than two
  independent path lookups, closing the swap window a path-based
  check-then-fix would otherwise leave open.
- **Windows service: a failed stop no longer lets a reinstall proceed
  anyway.** `--install-service` re-run over a running service is supposed to
  stop it before overwriting the binary, but the stop request's own error was
  discarded and a timeout waiting for it to actually reach Stopped was
  treated as success. The reinstall now aborts (binary and service left
  untouched) if the existing service doesn't confirm it stopped.
- **Windows service: refuses to install alongside the older Scheduled Task
  installer.** Both install methods target the same binary/data paths on
  purpose, but neither checked whether the other was already running —
  installing both meant two copies of dockercmd racing over the same data
  dir and port. `--install-service` now aborts if the `DockerCommander`
  Scheduled Task exists; `install-windows.ps1` now aborts if the `dockercmd`
  SCM service exists. Both checks fail **closed**: an inconclusive result
  (access denied, the Task Scheduler/SCM being unreachable, ...) aborts the
  install rather than being read as "no conflict" and proceeding anyway —
  the previous version treated any detection error that way.
- **MCP whole-stack actions now cost one rate-limit unit per container, not one
  per call.** `restart_stack`/`stop_stack`/`start_stack` charged a flat 1 unit
  regardless of how many containers the stack actually had, while the
  narrower `restart_stack_containers`/`stop_stack_containers` (added in the
  same cycle) already charged per container and capped at 10 — so the
  cheaper, unbounded path was the whole-stack tools, the opposite of the
  intended narrowing. A 30+ container stack now costs 30+ units, same as
  acting on that many containers any other way through MCP. The underlying
  charge is also now atomic: a batch that doesn't fit the remaining budget is
  refused as a whole and spends nothing, rather than partially draining the
  bucket on a call that ultimately fails.

  The action itself now runs on the exact container ids the charge was sized
  against, not a second, independently-resolved snapshot of the stack: the
  previous version resolved the stack's containers once to size the charge,
  then called the ordinary `StackAction`, which resolves membership AGAIN
  internally — a container added to the project in the gap between those two
  resolutions (a concurrent deploy, for instance) would be acted on without
  ever having been charged for.

### Fixed
- **A deployed project's profile selection is normalized once, consistently.**
  `docker compose`'s own `--profile` flags were already trimmed and deduped
  before this, but the "last deployed profiles" persisted for the UI badge and
  the `project.deploy` audit entry kept the raw request — so
  `[" prod ", "prod", ""]` genuinely activated one profile, `prod`, while the
  stored/audited value could read as three different (and duplicate) strings.
  Normalized once in the handler now, and the same slice is reused for the
  compose command, persistence, and the audit entry.

### Added
- **MCP: `restart_stack_containers` / `stop_stack_containers`.** Restart or stop
  a caller-chosen subset (up to 10) of one Compose stack's own containers over
  MCP. Every container id is verified server-side to belong to the named
  project before anything runs — a mismatched id refuses the whole call rather
  than skipping it — and the 10-container cap keeps a single call within the
  blast radius the existing MCP control rate limit assumes (one call ≈ one
  container). Scoping to a project the caller already named keeps this no
  wider in spirit than the existing whole-stack `restart_stack`/`stop_stack`
  tools. The control rate limit now charges per container acted on, not per
  call, so a batch of up to 10 costs up to 10 units instead of 1 — and a
  `container_ids` list naming the same container twice is refused outright,
  naming the duplicate, before anything runs or is charged.
- **Bulk restart/stop for containers.** Select several containers on the
  Containers page and restart or stop them together: a preview lists exactly
  which containers are targeted, the app's own confirm dialog gates the action
  (never one click), the calls run with bounded parallelism, and a
  per-container success/failure summary follows — not just a single toast.
  Every container acted on gets its own audit entry, success or failure, with
  the daemon's error text on failures — a failed attempt leaves the same
  trace a successful one does, not a silent gap in the log.
  Reuses the existing `containers` section write permission; no new
  permission model. Per-host RBAC scoping for bulk operations is not part of
  this pass — see `NEXT.md`.
- **Bulk start for containers, and bulk pull.** The bulk toolbar's Restart/Stop
  now sits alongside **Start** (same preview/confirm/per-container-summary
  flow, reusing `BulkContainerAction` — no new plumbing) and **Pull**, which
  downloads the current image for every selected container without touching
  the container itself (no restart, no recreate). Pull resolves each selected
  container to the image it runs and pulls each **distinct** image once —
  containers sharing a base image, even spelled differently (`nginx` vs.
  `nginx:latest`), are not pulled redundantly — with live per-image, per-layer
  progress streamed over one WebSocket (`/containers/bulk-pull`), the same
  progress UI the Images page's single pull already uses. Cancelling actually
  stops the daemon from downloading the rest of the batch, not just the
  browser from listening; a pull that got cancelled mid-image is audited as
  cancelled, not silently dropped.

  Bulk pull takes container ids, never a raw image reference — sent as the
  WebSocket's first message rather than in the URL, since up to 200 full
  container ids would not reliably fit the request-line limits some reverse
  proxies enforce. Every id is verified against the host's real container
  list before anything is pulled, and an id that doesn't resolve refuses the
  **whole** request rather than pulling the ones that do. It requires **both**
  the `containers` section (to name which containers to resolve images for)
  **and** the `images` section (the pull itself attaches a stored registry
  credential and mutates the shared image store, the same capability
  `/images/pull` requires `images` write for) — a role holding only one of
  the two cannot reach it. A container whose image was untagged out from
  under it (e.g. `docker rmi -f` while it kept running) gets a clear "no tag
  left to pull" result instead of the daemon's confusing rejection of a
  bogus reference.
- **Windows native service.** `--install-service` now registers dockercmd as a
  real Service Control Manager (SCM) service on Windows — auto-restart on
  crash, `services.msc`/`sc query` visibility — instead of failing with SCM
  error 1053 (a plain console exe never speaks the service protocol). The
  Task Scheduler installer (`deploy/install-windows.ps1`) remains available as
  a dependency-free alternative.
- **Collapsible sidebar groups.** Click a group heading (Workloads, Storage,
  Network, Observability, System) to fold/unfold it; state is remembered per
  browser. A collapsed group holding the current page auto-expands, so
  navigating there directly never hides where you are.
- **Compose profiles: "deployed" vs "selected", and per-service state badges.**
  Projects now persists the profiles used on a project's last successful deploy,
  and the project editor shows them ("Deployed with: …") right next to the toggle
  chips you use to pick profiles for the *next* deploy — the two can differ until
  you redeploy. The compose summary also badges each service's real state, and a
  service left out by the deployed profile set reads **"Not in active profile"**
  rather than "Stopped" — so a compose file with several profiles doesn't read as
  half-broken just because most of it was never selected to run.

  Deploys with no profiles selected now also neutralize `COMPOSE_PROFILES` for
  the `docker compose` subprocess: without this, an operator's own environment
  or a project's `.env` file could activate profiles the deploy request never
  asked for, so a genuinely-running service would be misbadged "Not in active
  profile" — the exact bug this feature exists to fix, reintroduced by a
  side channel. A failure to persist the deployed profile set is now also
  logged server-side (it no longer fails the deploy itself, matching the
  existing best-effort behavior, but it's no longer silent either).
- **Compat matrix pins exact Engine patches, not just majors.** `docker:NN-dind`
  always floats to whatever patch of that major is newest when pulled, so the
  nightly compat workflow only ever proved the latest patch of each major
  works. It now also runs a handful of exact `docker:X.Y.Z-dind` patch tags
  (the newest published patch of the two newest majors) alongside the
  existing major and Compose-version pins, so a specific patch regression is
  caught by name instead of silently disappearing once the major tag moves
  past it.

## [1.6.0] — 2026-08-07

### Security
- **Backups no longer carry symbolic links, and say what they skipped.** A link in
  the data dir was stored as a link, while its contents were never included —
  `filepath.Walk` does not follow links — so anyone who had pointed `projects/` at
  another disk held a backup that quietly omitted it. Links are now skipped
  outright and **named in the output**, next to the total size of what did go in,
  because the moment the backup is taken is the only cheap time to learn this.

  Restoring an archive that contains a symlink entry is refused. A symlink is a
  write path out of the data dir, and the class of bug that exploits one has
  already shown up here once; not creating them at all is cheaper than jailing
  them correctly. (Hard links are unaffected: a hard link *is* the file, so its
  data is backed up like any other file's.)

- **An MFA challenge is good for exactly one attempt.** After a correct password
  the server hands out a short-lived token, and the code is checked against it —
  but the token stayed valid for its full five minutes, so one password entry
  funded a burst of guesses. The token is now spent on the *first* attempt, right
  or wrong: a rejected code costs another password round trip, which is the
  expensive half. The rate limiter bounds guesses per window; this bounds them per
  password entry.

  Signing in reflects that — a rejected code returns you to the password step,
  rather than leaving you typing into a form that can no longer succeed.

- **Pairing a new authenticator now asks for your password.** Re-pairing replaces
  the second factor, and it needed only a session — so any session takeover (a
  shared machine, a token pasted into a URL) became a permanent authenticator
  takeover: the attacker pairs their own device, satisfies 2FA from then on, and
  the owner's app quietly stops working. The password check burns the same
  rate-limit budget a login does, so the endpoint can't be used as a password
  oracle. A first-time enrolment is unchanged — there is no factor to replace, and
  the first-run wizard walks straight into it.

- **Changing a password now ends the sessions issued before it.** A JWT is
  self-contained, so nothing about a reset reached the copy a browser or a script
  already held: an attacker whose access prompted the reset kept it for the rest of
  the token's twelve hours, handed to them by the very act meant to revoke it. Each
  account carries a session generation, tokens carry the one they were minted with,
  and a mismatch is refused — so the change takes effect on the next request rather
  than at the token's expiry. A deleted account's tokens stop working the same way,
  including on the routes that carry no section and therefore never reloaded the
  user.

- **A `.tar.gz` upload can no longer be a decompression bomb.** The extraction cap
  was applied only on the `.zip` branch, while the comment claimed it covered
  everything — so a ~10 MiB gzip of repetitive data expanded to ~10 GiB written
  into the container, i.e. onto the host's filesystem, where it fills the disk out
  from under every other container. Every branch is capped now, and the refusal is
  loud rather than a silent truncation.

- **CRLF in an alert rule's name no longer injects mail headers.** The rule name
  reaches the `Subject:` line, so a name containing a line break could append a
  `Reply-To:` pointing elsewhere or a `Content-Type:` that turns the alert into
  HTML the recipient's client renders. The envelope was never injectable
  (`net/smtp` refuses CR/LF in `MAIL`/`RCPT`), so this was header and content
  forgery — enough on its own. Line breaks in header values are flattened to
  spaces, so the rule name still reads as itself.

- **A file upload is no longer buffered whole in memory.** The tar header needs
  the size up front, and the answer had been to read the entire body with a 4 GiB
  ceiling — one request could drive the process into gigabytes of RSS (`io.ReadAll`
  doubles as it grows) and a few concurrent ones could OOM-kill it on an ordinary
  host. Uploads now spool to an unlinked temp file and stream out as tar, with a
  deliberate 2 GiB ceiling instead of an accidental 4.

- **A TOTP code can only be spent once.** It was validated, not consumed, so it
  kept working for its whole ~90-second window — one code observed over a shoulder,
  captured by a phishing proxy or screenshotted by malware could be used more than
  once, and the challenge token it satisfies lives for five minutes. The time step
  a code came from is now recorded and anything at or below it is refused, with the
  same answer a wrong code gets so a replay can't be told from a typo.

- **First-run setup can no longer be raced into two admins.** It was check-then-act
  — count the users, validate, insert later — so two requests arriving together
  both passed the count and both created an administrator. The condition now lives
  in the INSERT, where SQLite settles it. Small window, permanent payoff, and a
  fresh instance is precisely the one nobody is watching yet.

- **The login rate limiter no longer grows without bound.** Entries were removed
  only when the same key returned, so every distinct client address left one behind
  for good — a botnet, an IPv6 /64, or simply uptime. The same limiter backs the
  MCP OAuth throttle, whose keys are unauthenticated client IPs. Expired windows
  are now swept, in bounded batches, on the path that creates them.

- **The dashboard's data endpoints now require the `dashboard` section.**
  `/api/stats/overview`, `/api/stats/ports` and `/api/system/df` were deliberately
  ungated "for the shell", which meant an account with **no sections at all** could
  still enumerate every running container with its resource usage, read the host's
  disk breakdown, and — through the port map — have the server dial every published
  port and fingerprint what answered. They were host-authorized already; they are
  section-authorized now too, the way MCP has always treated them.

  The port scan additionally counts as a **write**: it opens a TCP connection to
  every published port, the same category as an image vulnerability scan, so a
  read-only account cannot launch it — or repeat it.

- **Signing out no longer leaves alerts behind for the next user.**
  `resetAlertStream()` existed and was documented as "call on logout" — but had no
  call sites, and a logout is an SPA navigation rather than a page load. So on a
  shared browser the next person to sign in inherited the previous user's unread
  badge and had their pending alerts replayed as toasts, naming containers on hosts
  the new user may not be scoped to. Session teardown now lives in one function, so
  the next thing that caches per-user data gets cleared by construction.

- **A crafted backup could write anywhere on the filesystem during `--restore`.**
  The jail refused a symlink whose target climbed out with `../`, but an
  **absolute** target slipped through: `filepath.Join(dir, "/etc/cron.d")` is
  `dir/etc/cron.d` — Join treats an absolute path as a relative component — so the
  validated form looked safely inside while `os.Symlink` then stored the original
  target. A following file entry was opened with `O_CREATE|O_TRUNC`, which follows
  the link, and the bytes landed wherever it pointed, as whoever ran the restore.

  Reproduced before fixing (a two-entry archive wrote a file outside the data dir
  and `Restore` returned no error), and the guard is mutation-tested: removing it
  puts the escape back. The existing test only covered the relative spelling of the
  same class, which is how this survived.

  Consequence worth knowing: an archive containing a symlink with an absolute
  target is now **refused entirely** rather than partially restored. Such a link
  was already a bad arrangement — the backup stores the link, not what it points
  at, so its contents were never captured.

- **Project routes addressed by id now authorize against the project's host.**
  Every `/api/projects/{id}/…` route except deploy/down/restart resolved the id and
  acted on it without asking which host the project targets. The permissions
  middleware could not have caught it: with no `?host=` it authorizes against host
  0, which every grant satisfies. So a role scoped to staging could read a
  production project's compose file and sidecars — credentials, in practice — and
  rewrite them. It could not deploy, but the next deploy by someone who could would
  run what it left behind.

- **The same hole existed on `/api/hosts/{id}`**, and the sweep below is what
  found it: those routes name the host in the *path*, so a role scoped to one host
  could rename, disable or delete another — and pin a new **SSH host key** for it,
  which is the one operation the trust-on-first-use design exists to make
  deliberate.

- **A systemic sweep now enumerates this class.** `TestEveryRecordAddressedRouteDecidesItsHost`
  walks the real router and fails on any record-addressed route without a host-scope
  decision, and `TestPentestRecordRoutes_OutOfScopeHostIsRefused` drives all 23 of
  them against an out-of-scope record. MCP has had this since the equivalent bugs
  were fixed there; REST did not, which is exactly why these two survived.

  Out of reach answers **404**, like missing, so the id space can't be walked to
  learn what exists elsewhere. Visible-but-read-only still answers **403** — an
  operator who can see a project shouldn't be told it vanished.

- **The 2FA step is rate limited and audited.** Verifying a TOTP code had no
  throttle, no attempt counter and no audit entry on failure, so an attacker who
  already had the password — the exact situation the second factor exists for —
  could guess six digits at line speed and leave no trace. Failures now burn the
  same budget the password step does, keyed on the client IP **and** on the
  account, so rotating source addresses doesn't buy a fresh one.

  A correct password no longer clears the failure window either. It used to reset
  it before the login was finished, which meant an attacker could refresh their
  own budget between guesses simply by authenticating again.

- **The localhost 2FA exemption no longer applies to proxied requests.** It is
  meant for someone sitting at the machine, and a proxy cannot vouch for that. A
  reverse proxy on the same host is itself loopback, so *every* request through it
  presented a loopback peer; and unless the operator set
  `$proxy_add_x_forwarded_for`, nginx forwards the client's own header untouched,
  so a remote client could simply claim `127.0.0.1`. Either way the exemption is
  now refused — the address still resolves for rate limits and audit, but it
  cannot skip the second factor. The documented nginx block sets both forwarded
  headers now.

- **The session cookie is marked `Secure` when the connection is HTTPS** — native
  TLS, or a trusted proxy reporting `X-Forwarded-Proto: https`. Without it, one
  plaintext request to the same host hands over twelve hours of Docker control;
  `SameSite=Strict` constrains cross-site requests, not the scheme. It stays off
  for a plain-HTTP loopback install, where the browser would otherwise refuse to
  send the cookie back at all.

- **A failed webhook could write its own URL — and any token in it — into the
  alert delivery record.** The record deliberately stores a webhook's *name and
  host* rather than its URL, because webhook URLs routinely carry a secret in the
  path or query and the record is readable by anyone holding the `alerts` section.
  Transport failures slipped past that: `net/http` wraps them in a `*url.Error`
  whose message embeds the full request URL, so a refused connection stored the
  secret verbatim. The cause is now recorded without the URL, which keeps the
  diagnostic value ("connection refused") and drops the credential. Found in review
  before the feature was ever released.

- **Removing an MCP OAuth client now revokes its access immediately.** Deleting a
  client purged its authorization codes and refresh tokens, which stopped it
  obtaining a *new* access token — but an access token is a **signed** credential,
  so nothing about deleting a database row reached the copy a connected tool
  already held. It kept working until it expired: up to 15 minutes of access after
  an admin pressed Revoke. Access tokens are now bound to the client that was
  issued them (a `dc_cid` claim) and every call requires that client to still be
  registered. The window was always bounded, so this is hardening rather than a
  hole — but "revoked" should mean now, and the admin dialog said so while the
  behaviour didn't. Tokens minted before this carry no binding and simply expire
  within one lifetime; rejecting them would have forced every connector to
  re-authorize on upgrade to buy at most fifteen minutes.

- **The stack editor's backup could be redirected through a symlink.** Saving a
  CLI-discovered stack's compose file keeps the previous version beside it as
  `<name>.dc-prev`, and that backup was written with a plain write — which follows
  a symlink already sitting at the destination. Anyone able to create files in the
  stack's directory (a deploy or CI account, *not* necessarily one with Docker
  access) could pre-place `compose.yml.dc-prev` as a link to, say, `/etc/cron.d/`
  and have Docker Commander — commonly root — write through it, with content they
  also controlled, since the backup is the previous compose file. Backups are now
  written with a temporary file plus a rename, which replaces a symlink instead of
  following it; the SSH path does the same with `mktemp`, where `cat >` and `cp`
  had the same weakness. Found in a review of the release, before any tagged build
  shipped it.
- **Redeploying a stack skipped the containment check that saving enforced.** A
  compose path outside the stack's working directory was refused for writes but
  still handed to `docker compose up -d`, which would deploy whatever definition
  sat there. Both operations now answer the same question in one place, which also
  means the UI stops offering an editor whose Save could only ever fail. Exploiting
  it required direct Docker API access (to set the labels), which is already
  root-equivalent — so this hardens a boundary rather than closing a path into the
  app.

- **The SMTP config is now admin-only, and lives under Settings → Email.**
  It is a *single instance-wide* outbound mail relay with a stored credential, but
  it was gated by the **alerts** section — so any non-admin with write access to
  alerts could repoint the whole installation's mail at a server they control and
  receive its notifications. (The password was never returned by the API, so this
  was about redirecting delivery, not reading the secret.) `/api/smtp` and
  `/api/smtp/test` now require admin.

  **This narrows an existing permission:** someone who managed alerts *including*
  their e-mail delivery will now need an admin to configure the relay. The rest of
  the alerts surface — feed, rules, webhooks — is unchanged for them, and alert
  rules can still opt into e-mail.
- **Raw `inspect` no longer readable without the owning section.**
  `GET /api/inspect/{kind}` returns the **raw** Docker inspect payload, which for a
  container includes `Config.Env` — database passwords, API keys. It was ungated,
  so **any signed-in account** (no sections granted at all, even read-only) could
  read the environment of any container on **any** host via `?host=`. It is now
  gated by the section that owns the kind: container→`containers`, image→`images`,
  volume→`volumes`, network→`networks`, with an unknown kind failing closed onto
  `containers`. This matches how the UI already uses it — the Inspect dialog only
  opens from pages those sections already guard — so nothing legitimate changes.
- **MCP tokens: a scope that narrowed to nothing produced an *unrestricted*
  token.** An empty stored scope means "inherit the owner's rights", so requesting
  a scope consisting only of sections the account doesn't hold was silently turned
  into a token with the owner's **full** access — asking for less returned more.
  Such a request is now refused. Token scopes are also matched against
  **effective** sections, so access granted through a role can be scoped to (it
  would otherwise have been dropped, hitting the same widening path). This was
  reachable before roles existed, by requesting only ungranted sections.
- **Remote Projects now support bind mounts.** Deploying a managed project to a
  remote host previously refused any compose file with a host-path bind mount,
  because the remote daemon can't see Docker Commander's data dir. Each bind
  whose source lives **inside the project folder** is now copied to a named
  volume on the target host (`dcseed-<project>-<hash>`, labelled with the
  project) and the mount is repointed at it via a generated compose override, so
  sidecar configs and scripts work remotely — including single-file mounts like
  `./nginx.conf:/etc/nginx/nginx.conf`, which mount out of the volume by
  subpath. `read_only` is preserved and the project's own named volumes are left
  untouched. The copy is a **snapshot taken at deploy time, not a live mount**:
  editing the files needs a redeploy, and writes inside the container stay on the
  remote host. The deploy output says so explicitly.
- Bind mounts pointing **outside** the project folder (e.g. `/etc/localtime`,
  `/var/run/docker.sock`, or anything reached through a symlink out of the
  folder) are still **refused** on a remote deploy, now with a message naming
  them: they address paths on the remote host, which won't be mounted blind.

- **Remote deploys can opt into host paths.** Bind mounts pointing outside the
  project folder are still refused by default, but a project's Settings now has
  **Allow host paths** to mount them from the remote host's own filesystem
  instead (contents are whatever exists there; nothing is copied, and the deploy
  output names them every time). Enabling it needs **write access to the Hosts
  section** — it is authority over the host, not the project — and is audited;
  turning it back off needs only project access, so a restricted user can always
  close a hole they cannot open.
- **Deleting a project offers to remove its seeded volumes.** A remote deploy
  leaves `dcseed-*` volumes on the target host, which used to accumulate
  silently. The delete flow now lists them and asks, since they hold data;
  declining keeps them for a later redeploy. Only volumes carrying that
  project's seed label are touched.

### Added
- **Kill a container, and build args in the image build dialog.** Both were
  supported by the API and named in the documentation, and neither had a control —
  so the docs described the backend rather than the app. Kill sends SIGKILL and
  goes through the app's confirm dialog, never one click: it is for a container
  that has stopped responding to Stop, and the difference between the two is
  exactly what a confirmation is for. Build args take one `KEY=VALUE` per line,
  with a note that they can end up in the image's history and are the wrong place
  for secrets.
- **Sign in with a passkey alone.** The login screen offers it next to the password
  form: no username, no password — the browser finds a credential for this server
  and that assertion is the whole login.

  This is defensible only because such a passkey is *itself* two factors: possession
  of the authenticator, and the PIN or fingerprint that unlocks it. That second half
  is **user verification**, and it is demanded of the browser *and* checked on the
  assertion that comes back — an authenticator may ignore the request, so the answer
  is what decides. Without it the key proves possession only, and that is refused
  with an explanation rather than a generic failure.

  **Off until you ask for it**, in *Profile → Security*, and turning it on costs
  your password. A passkey you paired as a *second* factor was accepted while the
  password still stood in front of it; making it the whole login changes what the
  account rests on, and that is not a change to make on your behalf because the app
  was updated. It matters most for a passkey that **syncs** between your devices:
  the PIN or fingerprint can then be satisfied wherever that credential reaches, so
  the account effectively rests on the platform account it syncs through. Reasonable
  for many people, wrong for others — hence a choice.

  **The password still works.** This is an addition, not a replacement, and
  deliberately so: this app gives admins no way to reset someone else's second
  factor, so if a passkey were the only way in, a lost phone would be a lost
  account. Signing in with a password and a second factor remains a valid route, and
  is the recovery path.

  Newly paired passkeys ask to be *discoverable* so the browser can offer them
  before anyone has said who they are. Hardware with no room to store one keeps
  working as a second factor and simply will not appear for passwordless sign-in.

  Accounts backed by **LDAP cannot use it**: the directory is their authority — what
  they may do, whether they are still enabled — and a passkey answers none of that.

- **`dockercmd --reset-password <user>`** — a way back into an instance whose
  password is lost. An admin can reset someone else's from the UI, but the *last*
  admin locking themselves out had nobody to ask, and this app deliberately gives
  nobody a way to reset another account's second factor. That state used to be
  terminal.

  It is local, against the data directory, and never over HTTP — the server does
  not need to be stopped. The password is
  read from the terminal rather than taken as an argument, because an argument
  lands in shell history and in `/proc/<pid>/cmdline` where any local user can read
  it. Every browser session for the account is ended — a reset that leaves a stolen
  session alive is the opposite of what someone reaching for this needs — and the
  reset is written to the audit log. API and MCP tokens are *not* revoked, and it
  says so: they are not sessions, and somebody resetting after a compromise needs
  to know to review them too.

  **The second factor is left alone.** Whoever holds the files can bypass it
  anyway: the token signing secret is a row in the same database, so anyone who can
  run this command could already mint an admin session directly. That is also why
  offering it costs nothing — the capability is the filesystem, not the command.
  But it should not do it for them, so "nobody resets another account's second
  factor" stays true.

- **Passkeys.** *Profile → Security → Add a passkey* pairs whatever the device
  already has — fingerprint, face, PIN, or a plugged-in security key — as a second
  factor, and sign-in then offers it instead of typing a code.

  Two properties make it worth having over TOTP. The private key never leaves the
  device's secure hardware, so there is nothing on our side to steal and nothing on
  yours to read out to a caller. And the signature covers the **origin** the browser
  saw, so a page that looks exactly like this one gets an assertion it cannot use —
  the part of phishing resistance a server can actually verify.

  It is an option, never a requirement: a passkey needs a secure context (HTTPS or
  `localhost`), so on a plain-HTTP deployment the button explains its absence rather
  than failing when pressed. Accounts can hold both kinds at once; sign-in offers
  whichever exist. A passkey counts as a second factor everywhere the app already
  counted them — including the rule that the last one cannot be removed.

  A signature counter that goes backwards is refused and audited: it means the key
  answered from two places, and the honest device and the copy are indistinguishable
  from here.

  Passkeys are offered only where a browser will actually accept one: HTTPS, or
  `localhost`. An **IP address is not a relying party** — no browser allows a
  passkey at `https://192.0.2.10/` or `http://127.0.0.1:8470/` — so the option says
  why it is missing there instead of failing when pressed. Reach the server by a
  hostname to use them.

  `mfaEnabled` joins `totpEnabled` in the profile and the admin user list, because
  the two stopped being the same question: an account protected by a passkey alone
  reported as having no second factor.

  **Pairing is authorised by the write that creates the factor, not by a check
  before it.** Adding a factor to an account that already has one needs the
  password; adding the first needs nothing, because there is nothing yet to protect.
  Those are decided minutes apart, so a half-finished enrolment carries the
  authority it was begun under, and an unauthorised one is admitted by the insert
  itself, conditional on the account still having no factor. Anything else leaves a
  gap the client controls — the WebAuthn library reads the request body, and a
  request whose body arrives slowly holds a handler open across it.

  In practice: start pairing an authenticator, pair a passkey in another tab, and
  the first flow asks you to begin again with your password rather than reporting a
  wrong code.

- **An account can hold several authenticators.** *Profile → Security* lists every
  paired one by a name you choose, with when it was added and last used, and lets
  you add or remove them. Pairing used to *replace*: the phone in your hand stopped
  working the moment you set up a new one, which made "add my tablet too" impossible
  and losing a device a support call.

  **The last one cannot be removed** — 2FA is mandatory here and there is no admin
  reset, so an account with no authenticator is one that cannot sign in. Pair the
  replacement first.

  Removing asks for your password, exactly as pairing does: both change what it
  takes to sign in as you, and a stolen session must not be able to strip an
  account's factors one at a time.

  The replay guard is now **per authenticator**. It used to be one watermark for the
  account, which with two paired devices would have let a code from one refuse the
  same time step on the other.

  An account holds at most ten, and pairing the same secret twice is refused by the
  database itself: two rows sharing a secret would give that authenticator two
  independent replay watermarks, so each of its codes could be spent twice.

  Note what this does *not* do: pairing no longer implicitly revokes anything. If
  you are replacing a lost phone, remove its entry as well — adding the new one is
  no longer enough.

  Existing installations migrate on start, in one transaction: the single stored
  authenticator becomes the first entry in the list, keeping the same secret and
  the same replay watermark, so nobody has to re-pair. Every legacy secret is
  cleared from the old column in the process — a live secret that nothing reads and
  nobody can remove is a credential nobody knows exists.

- **Removing a factor, pairing one, and spending a code are each atomic.** Found by
  an independent adversarial review of the change above, which reproduced all three:
  sixteen parallel confirmations of one enrolment produced **five** authenticators
  sharing a single secret (and therefore five replay watermarks); two concurrent
  removals both passed the "this is your last one" check and left the account with
  **none** — which is not a lockout but 2FA silently switched off, since it is
  derived from whether any factor exists; and one TOTP code minted **two or three**
  sessions when presented simultaneously, because the watermark write reported
  "nothing to update" as success. The count now lives inside the `DELETE`, pairing
  claims its enrolment with a compare-and-swap inside a transaction, and a burn that
  moves no row is an error. Each has a concurrency test that fails without the fix.

  Step-up password checks are bucketed **per session**. Per address (the original)
  meant anyone holding a session could stop everyone behind that address from
  signing in for fifteen minutes. Per account — the first attempt at fixing that,
  and caught by a second review round — merely aimed the same weapon at the victim:
  a stolen session could burn the budget every fifteen minutes, and the owner's
  *correct* password would then be refused for exactly the two things they need to
  recover (removing the attacker's authenticator, pairing a replacement) while
  logins kept working, so nothing looked broken. Per session, the stolen session
  spends its own budget and minting another needs the password.

  A spent budget now answers **429**, not "password required" — telling someone
  their own password is wrong while they are recovering an account is both false
  and cruel.

  A session token carrying no `jti` is refused outright. `jti` is optional in a
  JWT, so a signed token without one parsed cleanly and arrived with an empty id —
  and both the revocation row and the per-session rate-limit bucket key on it, the
  second of which would have collapsed back to per-account. Minting such a token
  needs the signing key, so this makes a property that held by accident hold by
  construction.

- **See what is signed in as you, and end it.** *Profile → Security* now lists every
  live session for your account — the device, the address, when it was last used and
  when it signed in, with the one you are using marked — and lets you sign out any of
  them, or all the others at once. Each row names the client (*Firefox on Linux*,
  *Safari on iPhone*, *curl*) with an icon for the kind of device, because the
  question this screen answers is "is that me?" and a raw user-agent string does not
  answer it. An agent we cannot place is shown verbatim rather than guessed at. Until now a session could only be ended by waiting for it to expire or
  by changing your password, and there was nowhere to look to find out one existed.

  Own sessions only, deliberately: an admin view over everyone's would be a record
  of when each person works and from where, which is surveillance rather than
  administration.

  This works because a session is now a **row** as well as a token: the token
  carries an id, the row is what the middleware checks, and revoking deletes it.
  Signing out deletes it too — previously logout only cleared the cookie, so the
  token itself kept working until it expired.

  **Upgrading signs everyone out once.** Tokens issued before this release have no
  id and therefore no row, so they are refused; one sign-in fixes it per person.

- **The browser tab now names the page you are on** — `Images · Docker Commander`,
  and a container's own name on its detail page. Every screen was titled just
  "Docker Commander", which is no label at all once a few tabs are open: the app
  name is the part they all share. The page comes first for the same reason, since
  a narrow tab shows the beginning of the title and nothing else. The sign-in and
  first-run screens name themselves too.

- **MCP tokens expire by default, and admins set the rules.** New tokens last 30
  days unless another lifetime is picked, and never-expiring ones are off until
  an admin enables them. Revocation already existed, but it needs somebody to
  remember — and the tokens most worth revoking are precisely the ones everyone
  has forgotten about. An expiry date is the only control that keeps working when
  nobody is paying attention.

  There is a **ceiling** as well (a year by default), because "no never-expiring
  tokens" means nothing if the same thing can be had by asking for 99999 days. All
  three settings live in **Settings → Security**, and the creation form only
  offers lifetimes the server will accept — though the server re-checks anyway,
  since a form is not a boundary.

  It governs what may be **minted**, not what exists: tightening the policy will
  not silently cut off a running integration. Existing never-expiring tokens are
  listed on the **MCP Admin** page and can be revoked there.

- **A ceiling on how fast MCP can change things.** Every other control in MCP
  answers *is this allowed* — the token's narrowing, the user's permissions, the
  per-host scope. None answered *how much, how fast*, and that is the question
  that matters when the caller is a model stuck in a loop or a token that has been
  stolen. Both look exactly like an authorized user: every call is permitted,
  there are just suddenly thousands of them. Changes are now capped at 30 per
  minute per user, which bounds an incident to a few containers instead of an
  estate.

  **Reads are deliberately not capped.** They change nothing, and throttling them
  would push an assistant toward acting without looking — the behaviour the cap
  exists to prevent. Hitting the ceiling writes **one** audit entry per episode
  rather than one per rejected call, so a runaway loop cannot flood the audit log
  and bury the evidence of itself, and a refused call says plainly that it did
  *not* happen, because a model told only "denied" may record it as done.

- **MCP can deploy projects that target a remote host.** Previously refused,
  because MCP tokens carried no per-host authorization. They do now: a remote
  project is checked against the `hosts` section and the token's host scope, the
  same rule the web UI applies.

  It resolves its compose environment through exactly the helper the UI's deploy
  uses, not the simpler one — so a remote deploy through MCP still ships the
  project's own bind mounts to the target host and still **refuses** binds
  pointing outside the project folder unless that project is explicitly opted in.
  Using the simpler helper would have deployed successfully, passed every existing
  test, and quietly mounted paths off the remote host's filesystem; a test now
  drives that refusal through the MCP path specifically.

- **`preview_deploy` — see what a deploy would do before doing it.** Which services
  would be created, which would be recreated with a different image, and which are
  running but no longer in the compose file. It compares against the **containers
  actually running** rather than a record of the last deploy: a record says what
  someone last asked for, the containers say what is there, and those differ exactly
  when it matters. An invalid compose file comes back as a result rather than an
  error, because that is the single most useful thing a preview can report.

  Two things it is careful not to claim: a service that builds locally has no image
  until it is built, so it is never reported as an image change; and an orphaned
  service is described as *left running*, because the app does not pass
  `--remove-orphans` and saying "will be removed" would be alarming and false.

- **MCP caught up with the rest of the app.** Stack lifecycle (`start_stack`,
  `stop_stack`, `restart_stack`), `scan_image` for Trivy vulnerability scans, and
  `alert_delivery` — whether an alert actually reached anyone, which is a different
  question from whether anyone responded. Each already existed in the UI and simply
  had no MCP surface, leaving an assistant able to reason about a problem but not
  finish the thought: it could restart a container but not the stack around it.

  Stack **remove** is deliberately not offered — force-removing containers and
  networks is destruction, not safe control — and a test now fails if any
  destructive verb appears in the tool list, so adding one has to be a decision.

- **MCP diagnostic tools that don't need a shell.** `container_processes` (what is
  running inside), `container_changes` (what has been written since it started) and
  `search_logs` (find a string or regex across a host's containers, for when you
  don't yet know which one to look at). These are the questions that create pressure
  to open `exec`; answering them read-only is how that pressure goes away.
  `list_alert_rules` joins them, because an alert message cannot be judged without
  the threshold behind it — it names the channels a rule notifies through but never
  the recipients or the webhook URL.

- **MCP can see the alerting engine.** Three tools: `list_alerts` (the history,
  with the same filters as the UI), `active_alert_conditions` (what is over
  threshold right now, and for how long) and `acknowledge_alert`. The first two are
  separate on purpose — now that an alert is a condition with a lifetime, "what
  happened" and "what is wrong now" are different questions, and an assistant asking
  the first when it meant the second reports problems that resolved an hour ago.

  Host scoping goes into the query rather than filtering afterwards, so omitting
  `host_id` cannot widen the answer past what the caller may reach; a token narrows
  it further still.

- **Endpoint traffic on the network detail.** Docker reports no per-network
  counters — its stats are per *interface* with no network identity on Linux, which
  is why `docker stats` itself only shows one aggregate column. The network detail
  therefore sums the attached containers, and is explicit about the two things that
  would otherwise make it a confident wrong number: it is **endpoint** traffic, so
  container-to-container traffic counts twice (once as each side's RX and TX); and a
  container on several networks cannot have its counters split between them, so
  those are listed but excluded from the totals, with the exclusion shown rather
  than hidden. A container on exactly one network is unambiguous, which is the
  common case.

- **Network counters are kept in metric history** (`netrx` / `nettx`, cumulative),
  so rates can be derived at read time whatever the sampling interval was.

- **Network in the dashboard's resource breakdown**, beside CPU and memory — as a
  host-wide **summary over time**, not a pie and not a live ranking. CPU and memory
  divide a real whole (the host), so a pie is honest for them; network's only
  "whole" is whatever happens to be moving, which would make a container at 100% of
  2 KB/s look identical to one at 100% of 800 MB/s. A live ranking is no better:
  throughput is bursty, so the order changes on every poll. It is a time series —
  which is how Portainer's stats view and the standard cAdvisor/Grafana panels
  present it — so the per-container series lives on the container page and the
  dashboard shows current RX/TX with a short trend. Summed across containers, so
  traffic between two of them counts twice; the card says so.

- **Dropped packets and interface errors are kept in history**, as `netdrops` and
  `neterrors`. Stored RX+TX combined rather than as four series: they are near-zero
  almost always, so four would double the write volume to store zeros, and what an
  operator acts on is "this container started losing packets", not the direction.
  The live view keeps the split.

- **Network history on the container detail** — a second view in the History card,
  since throughput and percentages cannot share an axis. It derives rates with the
  same helper the live chart uses, so a counter reset and an uneven sampling
  interval behave identically in both rather than through two rules that can drift.

- **Network throughput on the container detail page.** RX/TX were already sampled
  and sent to the browser, and displayed nowhere. There is now a live throughput
  chart alongside CPU and memory, plus totals since the container started with
  packets, **dropped** and **errors** — the last two usually zero, and on the day
  they are not, frequently the only visible sign of the problem. Multi-interface
  containers get a per-interface breakdown.

  The chart plots the **derived rate**, because Docker reports cumulative counters
  and a chart of a number that only ever rises says nothing. Rates are computed
  from the elapsed time between samples rather than an assumed interval, and a
  counter reset — the container was recreated — reads as zero rather than a
  negative rate or a phantom spike. Counters stay raw end to end so history can
  derive rates at read time whatever the sampling interval was.

  Docker names interfaces (`eth0`, `eth1`…) without saying which Docker network
  each belongs to, so the container view reports the aggregate and says so instead
  of showing a per-interface split that invites a question it cannot answer.

- **The alert feed is paged, filterable, and says whether alerts were actually
  delivered.** It previously rendered every event on one page with no filters, which
  stops being usable at the point alerting starts being useful. It now pages 50 at a
  time and filters by severity, lifecycle kind, rule, container and message text,
  with an *unacknowledged only* toggle — **in the database**, so the totals and paging
  describe the whole result set rather than the page in front of you. Host scoping
  moved into the query for the same reason: filtering a page after fetching it yields
  short pages and a total that counts events the viewer isn't allowed to see.

  **Every webhook call and e-mail send is now recorded against its alert** with the
  outcome, HTTP status and an excerpt of the response. A webhook returning 500, an
  SMTP server refusing the connection, or a rule with *e-mail* ticked while no
  recipient is configured anywhere all used to fail silently — the alert appeared in
  the feed and looked handled while nothing had left the building. The webhook's
  **name and host** are stored rather than its URL, because those routinely carry a
  token and this record is readable by anyone with the alerts section; response text
  is truncated so a remote endpoint can't write unbounded data into the database.
  There is no automatic retry yet: failures are recorded, not re-attempted.

  **The sidebar badge counts problems rather than events** — unacknowledged
  warnings and criticals only. It previously counted every unacknowledged event,
  including the `resolved` ones, so the number went *up* when a condition cleared.
  A badge that grows as problems fix themselves is one people learn to ignore.

  **Resolved alerts are stored already settled**, with no Acknowledge action: there
  is nothing to do about a condition that has ended, so it never sits in the
  outstanding list waiting for a click that means nothing. One rule at the point of
  writing, rather than a special case in the badge, the filter and bulk acknowledge.

  **`/metrics` gained the alert engine's state**: `dockercmd_alert_firing` (one per
  live condition, labelled by host, container, metric, severity and rule),
  `dockercmd_alerts_firing_count` and `dockercmd_alerts_outstanding`. The firing
  gauge is the one to page on — it disappears when the condition resolves, so
  Alertmanager needs no `for:` window to guess. Also **corrects the
  `dockercmd_container_cpu_percent` help text**, which claimed *host-relative*: it
  is the docker-stats per-core figure, so any dashboard built on that description
  read four times high on a four-core host. A new `dockercmd_container_cpu_cores`
  makes normalising possible.

  **Columns are sortable** (time, severity, rule, host, container), server-side so
  it orders the whole result set rather than the visible page. Severity sorts by
  importance rather than alphabetically. The sort key is mapped through a fixed
  whitelist, because `ORDER BY` cannot be a bound parameter.

  **Clicking an alert opens its detail** — full message, measured value, how long
  the condition lasted, a link through to the container, acknowledgement, and every
  delivery attempt with the endpoint's own response. The feed row can only ever show
  a truncated view of any of that.

  **Acknowledging an alert records who did it** and when, and **Ack all** clears
  everything matching the current filters behind a confirm that names which of the
  two it will do. Filters include the **host**.

  **A toast appears when an alert arrives while the app is open**, with a countdown
  bar that pauses on hover, and can be turned off per account under
  *Profile → Preferences*. The feed, the sidebar badge and the toasts share a single
  poll: they had separate timers at first, so a row could appear in the table
  seconds before the toast announcing it.

- **Edit and redeploy a stack that wasn't created here.** Stacks started with the
  host's `docker compose` CLI have always been visible and their compose file
  readable; now it can be changed. The viewer became an editor with **Save** (write
  the file back to the host) and **Redeploy** (`docker compose up -d`) as separate
  steps, so a half-finished edit doesn't restart anything.

  **The file is edited in place, not adopted into a managed project.** That is the
  whole design rather than an implementation detail: relative paths in a compose
  file — bind mounts, `env_file`, `build.context`, `include` — resolve against the
  project's working directory, so copying the file elsewhere silently repoints
  every one of them. `./nginx.conf` would stop meaning the operator's config and
  start meaning whatever sits beside the copy, which is usually nothing — and a
  missing bind source deploys as an *empty* file instead of failing. Redeploy
  therefore runs in the stack's original working directory. For SSH hosts that
  means compose runs **on the host**, so the host needs the plugin; plain-TCP hosts
  expose no filesystem and stay read-only, and the editor says so instead of
  silently not appearing.

  Guarded, because the compose path comes from a container **label** and labels are
  set by whoever started the container: a write must land **inside the stack's own
  working directory** (symlink-resolved locally) and on a `.yml`/`.yaml` path, or
  it is refused — otherwise a `containers` grant would have become an arbitrary
  file write as the account the app runs under. The replacement is validated with
  `docker compose config` **before** anything is replaced, the previous version is
  kept as `<name>.dc-prev`, the swap is a rename so an interruption can't leave a
  half-file, and the original file's permissions are preserved. `--remove-orphans`
  is deliberately not passed, so deleting a service never silently deletes a
  container.

- **A Docker version compatibility matrix, and a README that says which versions
  are tested.** The app talks to Docker two ways — the Engine API through the Go
  SDK and the `docker compose` CLI as a subprocess — and both move, while users run
  whatever their distro ships. Until now nothing said which versions that covers.

  A [nightly workflow](.github/workflows/compat.yml) re-runs the whole Docker
  integration suite against a pinned `docker:NN-dind` for **Engine 24 through 28**
  and reports the negotiated API version. It isn't a new set of tests: pointing
  `DC_COMPAT_DOCKER` at a daemon swaps the fixture's host, so every existing test
  follows along. The README now states the floor — **Engine API 1.43 (Docker 24)** —
  and a test fails if the app negotiates below it, so the table can't quietly drift
  from reality.

  All five majors pass: Engine 24.0.9 (API 1.43), 25.0.5 (1.44), 26.1.4 (1.45),
  27.5.1 (1.47) and 28.5.2 (1.51). The matrix pins the **Engine**; the Compose
  plugin is whichever one the runner ships, so it answers "which daemons work",
  not "which Compose releases work".

  **It caught a real difference on its first run.** On Engine 24, `/containers/json`
  reports a container as `running` for ~250 ms after it has stopped, while `inspect`
  already says `exited`; newer engines are consistent immediately. The app polls, so
  a user sees the right state on the next refresh — but the stack test asserted
  instantaneous consistency and was the one failure in the Engine 24 run. It now
  polls with a bounded wait.

- **Moving a project to another host can now actually move it.** Changing a
  deployed project's target host left the stack running on the old one — the app
  kept no record that anything was there, so you ended up with two live copies and
  only one of them visible as "the project's host". The settings dialog now offers
  to bring it down on the host it is leaving, ticked by default, with a danger
  confirm that says exactly what goes: containers stopped and removed, and the
  volumes seeded there for its bind mounts deleted. **Named volumes holding your
  data are left alone.** Unticking it keeps the old behaviour, and the dialog says
  what that means too.

  The teardown runs **before** the record moves, and a failure aborts the change —
  otherwise a stack would be left running on a host the app no longer points at,
  which is the same problem made invisible. The old host needs the same permission
  as the new one, so "move it away" can't become a way to stop workloads on a host
  you were scoped away from.

- **Per-host RBAC scoping** — a role can be limited to specific Docker hosts, so
  *"may restart containers"* can mean *"on staging, not production"*. This is
  phase 2 of [design/rbac-roles-and-host-scoping.md](design/rbac-roles-and-host-scoping.md).

  **This is new authorization, not a tightened check.** Until now a non-admin
  holding a section could act on **any** daemon by passing `?host=N` — including
  hosts they couldn't see on the Hosts page, which is gated by the separate
  `hosts` section. The check now lives in the permissions middleware that every
  host-targeting route already passes through, so all ~60 call sites are covered
  at once and a route added later is covered without anyone remembering.

  It is enforced on **every** surface a host can be named on: REST (`?host=`), the
  **WebSocket** subscribe frame, **MCP** tools' `host_id`, and a managed project's
  own target host (which lives in the project record, not the URL). MCP tokens can
  now be narrowed to a host subset too, and the audit log records which host an
  action happened on.

  Nothing changes on upgrade: **an empty host list means every host**, so every
  existing role and account keeps exactly its current reach, and a section granted
  directly on an account stays unscoped. The **local daemon is always in scope** —
  making it scopeable would let a single-host install lock itself out.

  **Scoping hides as well as blocks** (phase 3, landed in the same release). A host
  outside your scope is absent from the host list, its projects aren't listed, its
  alerts don't reach the feed *or the unread badge*, its entries don't appear in the
  audit log, and a container's metrics history is refused even if you know the
  container id.

  Three dashboard endpoints — `/api/stats/overview`, `/api/system/df` and
  `/api/stats/ports` — took `?host=` while belonging to **no section**, so the check
  above returned before it ever looked at the host and they served another host's
  counts, disk usage and published ports. Ungated means "no section required", not
  "any host you like"; a named host must now be one your grants reach.

  The metrics series is keyed by container id alone, so knowing an id used to be
  enough to read its CPU/memory history from any host. The monitor already knew
  which host each sample came from and was discarding it; it's now recorded and the
  series is authorized against it. An id with nothing recorded is treated as
  **unknown**, not as the local daemon, so a scoped caller can't probe ids to learn
  what exists.

  > The **alert engine** still watches every host, by design — it's background work
  > with no user context. A rule that lists you as a recipient can therefore mail you
  > about a host you can't see in the app. That's how you configure recipients, not
  > something the app decides per viewer.

- **A fallback role for LDAP mappings.** A mapping can name a role that has since
  been deleted; until now its members simply got nothing. Nominate a fallback in
  *Settings → LDAP* and they degrade to that baseline (**Viewer** being the obvious
  choice) instead. The nominated role can't be deleted while it holds the job, and
  the two built-in roles were never deletable, so the fallback itself can't go
  stale.

  It applies only to a mapping that **matched and then failed to resolve** — never
  to a user whose groups map to no role at all. That case is "not entitled", and
  granting a baseline there would hand a role to every account in the directory that
  can authenticate.

- **LDAP groups can grant named roles**, not just raw sections. A group mapping now
  carries roles, so directory membership drives access the same way it drives
  everything else in an AD shop: put someone in `cn=deployers`, they hold
  **Deployer** on their next login; take them out, they lose it. Roles are
  re-derived on **every login**, so revocation doesn't wait for a session to
  expire. This completes phase 1 of
  [design/rbac-roles-and-host-scoping.md](design/rbac-roles-and-host-scoping.md).

  Two limits are deliberate and tested: a mapping **can never grant admin** (only
  the admin group DN does that, and role management isn't reachable through any
  role), and a role id left behind by a **deleted role grants nothing** rather than
  failing the login.

  Upgrading changes nothing on its own — roles become directory-driven only once at
  least one mapping actually grants a role, so a config written before this release
  keeps whatever roles an admin assigned by hand. Sections keep their existing,
  stricter rule: any mapping at all makes LDAP authoritative for them.

- **A profile page** (person icon beside *Sign out*) with three tabs. **Account** —
  who the installation thinks you are (username, account type, whether you sign in
  locally or through LDAP, created and last-seen), and your **alert e-mail**.
  **Security** — 2FA status and *Pair a new authenticator*. **Access** — the roles
  you hold and a table of every section you can reach, whether you can change it,
  and **which role each permission came from**, which was previously invisible to
  anyone but an admin. It replaces the small e-mail dialog.

  All of it is self-service and reads only your own account; role management stays
  admin-only.

### Changed
- **Threshold alerts are conditions with a lifetime, not lines reprinted every
  minute.** Testing the engine against a real stack produced an alert log that was
  the same seven lines repeated every 60 seconds, and three separate problems were
  behind it. Every `resource` rule was evaluated independently, so a container over
  both a *warning >5%* and a *critical >10%* memory rule emitted **two** alerts for
  one fact. Nothing tracked whether a condition was already known, so the cooldown
  expiring re-announced it as if it were new. And nothing was ever emitted when a
  problem went away, so the log could not tell you whether it was still happening.

  A threshold alert is now one **condition per container + metric**, regardless of
  how many rules notice it, and only the most severe rule speaks for it. You get an
  event when it starts, when it **escalates** or **eases** to a different severity,
  when the re-notify interval elapses (`repeat`), and when it **resolves** —
  carrying how long it lasted. Escalation updates the existing condition rather
  than opening a second one, so the incident clock keeps running. Silence now means
  "unchanged", which is the whole point.

  Conditions are stored, so they survive a restart: without that, nothing would
  ever resolve across one. `state`, `log` and `restart` rules stay edge-triggered
  and keep the plain cooldown — a container that died has no later moment at which
  it stops having died.

- **CPU thresholds can be a percentage of the whole machine.** Docker's CPU figure
  is per-core — 100% is one core — so a container busy on four cores reads ~400%
  and a `> 80%` rule fires permanently on any multi-core host. Rules gained a
  **CPU % (of all cores)** metric that normalises by the core count, the editor now
  says which basis each option uses, and existing rules keep the per-core meaning
  they were written with.

- **Alert messages say what the number measures.** `MEM 61.9% > 5%` never revealed
  whether that was of host RAM or of the container's limit (it is the limit). It
  now reads `MEM 3.0 GB / 5.0 GB (61.9% of limit) > 5%`, and CPU messages name
  their basis and the core count.

- **Settings and MCP Admin are now tabbed**, using the same shared tab bar as
  Alerts, Templates and the container detail view: Settings splits into
  **Features / Security / LDAP / Email**, and MCP Admin into **API tokens / OAuth
  clients**. The SMTP form moved from Alerts → Settings → Email (see Security
  above); Alerts keeps Feed / Rules / Webhooks.
- **Changing a deployed project's target host now warns first.** It does not tear
  the project down on the old host, so you would end up with two live copies
  while the page showed only the new one. The host picker says so inline and asks
  for confirmation before saving.

### Fixed
- **The manual's screenshots showed an idle machine, and one of them was a
  duplicate.** They were re-shot against a daemon under real load, so the pictures
  now show what the pages are for: a log stream with three colour-coded sources, an
  events feed with something in it, a network graph with seven containers on it,
  and CPU history with actual peaks. Three faults in the generator came out in the
  process. `network_detail.png` and `network_detail_graph.png` had been
  byte-identical since the file was written — the graph toggle is an icon-only
  button and the selector matched on text, so the miss went unnoticed and the shot
  was taken in the unchanged state; a `prep` that cannot find its control now fails
  the shot instead of photographing the page anyway. Alert toasts covered whatever
  was underneath on any instance busy enough to be worth photographing, so they are
  hidden during a run. And the shots that need time — the events feed, the
  dashboard's network *rate* — now wait for it rather than capturing "Collecting…".
- **A busy container broke its own history chart.** CPU is reported the way
  `docker stats` reports it — 100% is *one core* — so a container working across
  several cores legitimately reads 300%. The chart's axis was pinned to `[0, 100]`,
  which recharts treats as a hint rather than a limit: once the data overflowed it
  rendered a five-digit top label (52348%) above gridlines spaced by 80, on the
  page that exists to show exactly that workload. The axis now rounds up to whole
  cores and never drops below 100, so an idle container still reads against a
  familiar 0–100 scale. Invisible until now because the demo instance was idle;
  the alert engine had the convention right all along ("CPU 272.0% of one core,
  16 cores available").
- **Nothing checked that the committed `web/dist` still matched `web/src`.** CI
  runs `make ui` and then tests the bundle it just built, so a stale committed one
  passes every check green. Binaries cut from a tag rebuild it as well — but
  `go install` embeds whatever is in the repository, so that channel, and only that
  channel, could ship a UI built from older source. CI now compares the two and
  fails with the command to fix it. Verified by changing a component without
  rebuilding: the step catches it.
- **`make ui` rewrote `package-lock.json` behind your back.** Its install step was
  `npm install`, which resolves afresh rather than installing the locked tree, and
  an npm older than the one that wrote the lockfile drops fields it does not know —
  30 lines of `libc` platform hints, most recently — leaving an unrelated edit
  staged in the next commit. It now runs `npm ci`, which is also what makes the
  bundle comparison above reproducible.
- **The guard on the README's test counts guarded one number out of three, and
  would have missed the drift it was written for.** It checked only the Go figure,
  so the README could claim 73 frontend tests and 7 adversarial cases against real
  counts of 147 and 115 with the suite green — both verified by falsifying them. Its
  tolerance was a quarter either way, which at 700 real tests accepts anything from
  525: the "~533 for five commits" drift cited in its own comment as the thing it
  would catch would have passed. It now checks all three figures at a tenth either
  way. Doing so surfaced a fourth error — the 115 pentest cases are a *subset* of
  the Go total, not a tier alongside it, so the README's phrasing implied 830 tests
  where there are 715. The unit figure is now the disjoint 600.
- **The profile page had no manual page, and the limits were nowhere.** The page
  where you manage your own second factors, sessions and sign-in options was
  documented as a section inside *Users & roles* — findable only if you already
  knew to look there — and its **Access** tab, which answers "why can I reach
  this?", was described nowhere at all. It is now [its own
  page](docs/profile.md), linked from the index.

  Alongside it, a [Limits](docs/limits.md) page: every cap you can actually hit,
  with the reason where the number is not obvious. Session lifetime, the sign-in
  lockout (5 per 15 minutes — the number the docs had never stated), upload and
  archive caps, project file counts, scan timeouts. Hitting a limit and finding no
  page that names it is a bad way to learn the app has one.
- **The audit log now documents itself.** `docs/audit.md` named seven actions out
  of 143, as prose ("e.g. `container.stop`, `image.pull`…"), which is a poor shape
  for the one page whose readers arrive asking *what can I look for?*. The full
  set is now listed by area — and generated from the source, with a test that
  fails when an audited action has no entry, when an entry names an action the
  code never writes, and when a new verb appears in one of the runtime-assembled
  families. The same treatment the CLI flags have had.
- **Documentation that described something other than the app.** An audit compared
  every claim in the manual against the code, and in the other direction too —
  what the app does that no page mentions. Corrected: the container network panel
  shows an interface *count*, not a per-interface breakdown (the code says why);
  Probe fingerprints TCP only and leaves UDP with its passive guess, and the list
  of protocols it recognises was a third of the real one; the container file
  browser uses `docker cp` for transfers but a direct `ls`/`mkdir`/`rm` for the
  rest, so only the Console needs a shell; force-removing a volume is not a way
  past "volume is in use"; the registry list carries no indication of whether a
  secret is stored, and a stored credential cannot be edited in place; the events
  filter is one box matching four fields, not three filters, and the feed is
  live-only; `-session-ttl` is the one option with no environment variable. The
  test counts in the README were five commits stale.
- **The events feed said "Live" over a dead connection.** Its WebSocket had no
  reconnect at all — unlike the stats/logs socket next door — so a server restart,
  a proxy idle timeout or a laptop waking from sleep left the page showing a
  pulsing green badge above a list that would never move again. That is the worst
  shape for the bug: an empty feed reads as "nothing is happening", so nobody looks
  closer. It now reconnects, and the badge reports the *connection* rather than
  just the pause toggle — it says **Reconnecting…** when it is not live.
- **The admin user list called a passkey-protected account "off".** The 2FA column
  answers "is this account protected?", and an admin auditing their users acts on
  it — but it read *"does this account have an authenticator app?"*, which stopped
  being the same question the moment passkeys existed. The server had been sending
  the right field since passkeys landed; the table was not reading it. It now shows
  `enabled` for an authenticator app, `passkey` for an account protected by one,
  and `off` only when there is genuinely no second factor.

- **Error messages no longer start with `auth:`.** Go puts a package prefix on every
  error, which is right for a log line and wrong on a screen — it reached one as
  `auth: passkeys need HTTPS (or localhost)` under a greyed-out button. Stripped on
  the way out, by an allowlist of this app's own prefixes rather than "everything
  before the first colon", because messages legitimately contain colons.

- **A request body can no longer be dribbled out to hold a handler open.** The
  server set `ReadHeaderTimeout` but no `ReadTimeout`, so once the headers arrived a
  client could take as long as it liked over the body — and Go runs the handler from
  the moment the headers land, not the moment the body finishes. That is a resource
  anyone could reserve for free, and it was what let a stalled WebAuthn registration
  straddle a change in the account's protection.

  Requests now have a 60-second read timeout. The routes that legitimately take
  minutes — loading or importing an image, sending a build context, uploading and
  extracting a file into a container or a volume, importing a project — swap it for
  a *rolling* one, extended each time data arrives, so the limit is "this upload
  went quiet", not "this upload took a while". A multi-gigabyte upload over a slow
  link is unaffected; a stalled one is dropped — the two file-upload routes answer
  it with a 408 that says so, the rest report it the way they report any other
  failed upload. The profiling listener gets the same treatment.

  WebSocket streams are not on this clock: `net/http` clears deadlines when a
  handler hijacks the connection. One side effect worth knowing: an idle
  keep-alive connection now closes after 60 seconds where it previously stayed
  open, because Go falls back to the read timeout when no idle timeout is set.

- **Leaving a page mid-stream could drop the whole WebSocket.** Stats and log frames
  were written under the *subscription's* context, and the websocket library
  registers a `context.AfterFunc` on the context given to `Write` that closes the
  entire connection. So unsubscribing while a frame was in flight — clicking away
  from a container whose stats are streaming — took every other subscription on that
  socket with it, and the client saw an abrupt disconnect with no error.

  Writes now run under the connection's own context; only the stream itself is
  cancelled by an unsubscribe.

  A cancelled stream's last few frames are dropped rather than delivered.
  Subscription ids are deterministic, so leaving a container page and coming
  straight back would otherwise hand the old stream's tail to the new subscription
  — a duplicated log line, or a stats sample from before the reset.

  This is what had been failing intermittently in CI as
  `TestHubResubscribeDoesNotCancelTheNewSubscription` ("failed to read frame header:
  EOF"): a loaded runner widened the window enough to hit it, and a quiet laptop
  never did in two thousand runs. The new test reproduces it deliberately by
  unsubscribing from a stream that never stops emitting.

- **A review pass over the last few merges.** None of these were reachable as an
  attack, but each was a statement the code no longer backed up:
  - The MFA challenge is now required to carry an expiry. `exp` is optional in a
    JWT, so a challenge token without one parsed cleanly and was then dereferenced
    for the one-use window — a nil pointer on the pre-2FA endpoint. It needs the
    signing secret to reach, which is why this is a guard rather than a hole.
  - **A successful step-up clears the rate-limit budget**, as a successful login
    already did. Without it, someone else's wrong guesses from the same address
    locked the real account holder out of *their own* re-pairing for the rest of
    the window, even with the right password.
  - Re-pairing with **no request body** is a failed step-up (403), not a malformed
    request (400) — it is the shape an older client sends, and the answer should
    describe what actually happened. A genuinely broken body is still a 400.
  - **The backup size line counts the database.** It is usually the largest thing
    in the archive, and leaving it out made "1.2 MiB" mean *everything except the
    part you care about most*. The units now say `MiB`/`GiB` too, matching the
    rest of the project instead of dividing by 1024 and printing `MB`.
  - Saving in **Settings no longer shows a failure in green.** "Save failed" was
    rendered in the success colour, which said the setting was live when it wasn't;
    it now carries the reason.
  - A **2FA code rejected by the network** no longer reads as a rejected code. A
    dropped request said "That code was not accepted", sending people hunting
    through an authenticator for a problem in the wire.
  - The session list clears a stale error when a reload succeeds, and offers
    **Try again** when the first load fails — previously that was a dead end.
  - Comment corrections where the prose had drifted from the code: a doc comment
    that had slid onto the wrong function, a breadcrumb naming a test that does not
    exist, a rationale about "recycled user ids" (ids are `AUTOINCREMENT` and never
    reused), a restore note describing symlink *target* checking that is now an
    outright refusal, and an SMTP test comment that said the opposite of what the
    test pins.

- **Re-subscribing to a live stream no longer cancels the wrong one.** The
  frontend reuses deterministic subscription ids, so leaving a container page and
  coming straight back replaced a subscription while the old stream was still
  winding down — and the old one's cleanup then removed the *new* entry. The new
  stream kept running with nothing able to stop it short of closing the socket,
  and the client was told its live subscription had ended. Subscriptions are
  numbered now, so a stream can tell whether the entry under its id is still its
  own.

- **A log stream no longer ends when the first of its two readers does.** Docker
  multiplexes stdout and stderr; returning as soon as either finished dropped
  whatever the other was still emitting, which on a plain log fetch typically
  meant losing the tail of stderr. Scanner errors were discarded too, so a line
  over the 1 MiB buffer looked like a clean end — the WebSocket client saw a normal
  close and a log-following alert rule stopped silently until the next reconcile,
  missing every match in between.

- **Three slow leaks.** A log follower that ended on its own forgot its cancel
  function instead of calling it, leaving a context attached to the monitor's root
  for the life of the process; restart timestamps were pruned only when a restart
  rule happened to read them, so a host with churn accumulated them for ever with
  no such rule configured; the in-memory metric history never forgot containers
  that stopped reporting, keeping their full retention window indefinitely.

- **A non-JSON error response is reported as its status.** The API client parsed
  the body before checking whether the request succeeded, so an error page from
  something other than this app — a reverse proxy's 502 — threw a SyntaxError
  instead of the error type every caller expects. The UI showed
  `Unexpected token '<'` rather than the status, and code branching on the error
  type took the wrong path.

- **An unreachable host no longer reports its alerts as resolved.** A failed or
  timed-out container listing left that host out of the stats snapshot, and the
  resolve sweep read the absence as recovery — so every live condition on it got a
  "back to normal" event, and then started over as a fresh incident, with the
  duration reset, when the host returned. On a flaky link that produced a
  resolve/fire pair every poll; disabling a host did the same. Silence is not
  recovery: only a host that was actually observed can end a condition.

- **A host that went away stayed "unreachable" until the app was restarted.** The
  Docker client is cached per host, and an SSH one captures its SSH connection in
  the transport's dialer — so once that connection died (the machine rebooted, the
  link dropped) every later call failed against the same dead object. Nothing
  evicted it: the cache was only cleared when a host was edited, deleted or
  re-trusted. The host alerted as offline and then never recovered, which is the
  behaviour that teaches people to ignore host alerts. A failed health probe now
  drops the cached client, so the next 30-second sweep dials afresh.

- **One unreachable host no longer freezes the others.** Building a client held a
  manager-wide lock, and for SSH hosts that includes a synchronous dial whose
  handshake isn't bounded by the request context. A single sleeping laptop could
  stall every Docker call in the app — the local host included — in ten-second
  bursts. The dial now happens outside the lock, with concurrent first-time callers
  still ending up on one shared connection.

- **Acknowledging an alert is now scoped to that alert's host**, over both the
  REST route and MCP. The feed and *ack all* were already scoped; acknowledging a
  single id was not, and alert ids are sequential integers — so a role confined
  to staging could clear production's alerts. Quietly, too: an acknowledged alert
  stops being surfaced, which makes it a suppression primitive rather than a
  nuisance. A missing alert and an out-of-reach one give the same answer, so the
  route cannot be used to discover which ids exist elsewhere.

  Deliberately **not** gated behind the `hosts` section. Host reach is derived
  from grants across all sections, so a user whose `alerts` grant is scoped to a
  remote host already sees that host's alerts; demanding `hosts` as well would
  show them an alert they could neither acknowledge nor trace. (The same
  correction applies to `alert_delivery`, which had been over-tightened when it
  was first scoped.) Over-tightening is not a safe default — it is a different
  bug that looks like caution, and it now has its own test.

- **`list_managed_projects` no longer names projects on out-of-scope hosts.** The
  REST list has always filtered these out — a project names its target host, so
  listing one discloses that host's workloads, and whether they are deployed, to
  someone who cannot reach it. The MCP tool returned every project regardless.
  It now applies the same filter, and answers with a shorter list rather than an
  error, since an error would itself confirm such a project exists.

- **`alert_delivery` now authorizes against the alert's host.** It took an alert
  id and checked only the `alerts` section, so a token confined to one host could
  walk the id space — alert ids are sequential integers — and read which webhooks
  fired for another host and whether they succeeded. The REST feed never had this
  problem: it only fetches deliveries for events a host-scoped query already
  returned. A missing alert and an out-of-reach one now give the same answer, so
  the tool cannot be used to discover which ids exist elsewhere.

- **An absurd token lifetime is refused rather than silently wrapped.**
  `time.Duration` is int64 nanoseconds, so days × 24h overflows above ~106,751
  days: asking for 200,000 days produced an expiry in 1989 — a token dead the
  moment it was issued — and larger values wrapped to arbitrary dates. Only
  reachable once an admin removed the ceiling, and it failed safe, but it
  answered the wrong question without saying so.

- **`preview_deploy` now re-checks the project's host.** While remote-host
  projects were refused outright, that refusal was the only thing gating this
  tool; allowing them without a per-host check let a token scoped to one host
  read back the services and images running on another. A preview being a *read*
  does not exempt it — listing what runs on a host is exactly what the per-host
  scope exists to withhold. It now authorizes against the project's actual host,
  the same way `deploy_project` and `down_project` do. The regression test drives
  the MCP **tool** rather than the helper it forgot to call, and asserts the
  preview closure is never reached for an out-of-scope host.

- **Opening the Alerts page made the app stop responding to navigation.** The URL
  changed and the screen did not. Moving *Ack all* into the page header published
  the handler through an effect that depended on the handler itself — a new closure
  every render, so the effect re-ran every render, set state in the parent, and
  re-rendered the page. An infinite render loop, which React does not report as an
  error: it simply never gets far enough to paint. Published through a ref now, so
  the only dependency is the stable setter.

- **A role scoped to only-invalid hosts became unscoped instead of being refused.**
  Sending `hostIds: [0]` was sanitised down to an empty list, which means *every
  host* — so a request to narrow a role quietly produced an unrestricted one, with
  an audit line describing a scope that wasn't there. An explicit scope that
  survives no validation is now a 400, matching the rule already applied to MCP
  token section scopes.
- **A non-positive `?host=` is the local daemon everywhere.** The Docker layer has
  always treated `hostID <= 0` that way, but the new host-scope check took it
  literally: `?host=-1` was served by the local daemon while being authorised and
  audited as host −1, so a scoped user was refused something they were allowed.
  Normalised at all three entry points — REST, the WebSocket subscribe frame and
  MCP tool arguments.
- **Deleting the LDAP fallback role could slip through** when the LDAP settings
  could not be read (corrupt JSON, transient DB error): the guard was skipped
  rather than failing closed, which is the one situation it exists for.
- **The profile page span forever if loading permissions failed** — "still loading"
  and "failed" were the same state. It now says what went wrong and offers a retry.

- **Redeploying a stack rebuilds its image too.** The same staleness bug as the
  project deploy below, on the other code path: `StackRedeploy` ran a plain
  `docker compose up -d`, so a CLI-discovered stack declaring `build:` kept running
  the image from its first deploy however much its Dockerfile or context changed on
  the host. Found while auditing the docs against the merged code, right after the
  project half was fixed — the two deploy paths are separate code and only one of
  them had been corrected.

- **Deploying a project no longer runs a stale image.** A project with a `build:`
  section was built on its first deploy and then never again: `docker compose up -d`
  builds a service only when its image is **missing**, so every later deploy reused
  the original image no matter what changed in the Dockerfile or its build context.
  Edit a Dockerfile in the project editor, hit Deploy, and the CLI reported
  `Container Running` — a wrong answer delivered as a success. Deploy now passes
  `--build`, which is a no-op for services that only pull an image, so an image-only
  project pays nothing. `POST` a deploy with `{"build": false}` to opt out. The MCP
  `deploy` tool matches, so the same project behaves the same way from either.

  While confirming this, one roadmap item turned out to rest on a wrong premise:
  **uploading `build:` contexts to a remote host already worked.** Docker's build
  API takes the context as a tar from the client, so a remote daemon receives the
  local folder and builds the image there — unlike a bind mount, which nothing
  uploads and which the app therefore seeds into a volume. Both are now covered
  together by an end-to-end test against a second daemon.

- **Starting a 2FA re-pair no longer disables the authenticator you already have.**
  Beginning enrolment overwrote the live secret and switched 2FA off, so abandoning
  the flow silently left the account without 2FA *and* invalidated the authenticator
  in the user's hand. Harmless while first-time enrolment was the only caller;
  the profile page's *Pair a new authenticator* makes it an everyday path. The new
  secret is now held aside and only takes over once a code from the new device is
  accepted — cancel, close the tab or type the wrong code and nothing changes.
- **Alert e-mails go where you want them.** An alert rule can now carry **its own
  recipients** instead of every rule mailing the one instance-wide address. Each
  account also gets an **alert e-mail** it can set itself (the person icon beside
  Sign out), which prefills as the recipient the first time you switch e-mail on
  for a rule — so the common "tell me about my own alerts" case needs no typing.

  Recipients resolve most-specific-first: the rule's own list, then the host's
  `alert_email` override, then the instance-wide SMTP *To*. Rules created before
  this have no list, so they deliver exactly as they did. When LDAP publishes a
  `mail` attribute it is synced to the account on login; a blank attribute never
  clears an address set by hand, since silently losing it would stop alerts
  arriving.
- **Backup & restore** — `dockercmd --backup <file>` writes a complete, portable
  snapshot of the installation (database + `projects/` + `project-templates/`), and
  `dockercmd --restore <file>` puts it back. The snapshot is taken through a live
  connection with `VACUUM INTO`, so it is **safe to run while the server is up** —
  copying the `.db` yourself is not, since it runs in WAL mode.

  Both secret keys live inside the database, so a backup restores onto a fresh
  machine as-is — and, for the same reason, the archive is equivalent to the
  plaintext of every stored secret. It is written `0600`, and **`--passphrase`
  encrypts it** (AES-256-GCM with an Argon2id-derived key). The passphrase is read
  from the terminal, or from stdin when piped so scheduled backups can be encrypted
  too; it is never passed as an argument, where it would land in shell history and
  `/proc/<pid>/cmdline`. Restore refuses to overwrite an existing installation
  without `--force`, and every archive entry is jailed to the data dir.
- **Named RBAC roles** — a role is a reusable bundle of section grants, so an
  admin no longer ticks thirteen checkboxes per account. Each section in a role is
  independently **read-only or writable**, which is finer-grained than the
  account-level read-only flag. Two roles ship built in and are immutable —
  **Viewer** (every section, read-only) and **Operator** (day-to-day work, but
  deliberately not `hosts` / `registries` / `audit`) — with **Duplicate** to make
  an editable copy, mirroring project templates. A user may hold several roles and
  still have per-account sections; effective access is the union.

  Existing accounts are unaffected: with no roles assigned, permissions resolve
  exactly as before. The precedence is explicit and tested — admins bypass; grants
  union; the **account-level read-only flag caps everything** so a writable role
  cannot lift it; and an app-wide **disabled section wins over any role**. Role
  management is **admin-only** (no combination of section grants reaches it) and
  every change is audited. Changes apply on the user's next request — nothing is
  cached in the session, so revoking a role is immediate.

  **Managed from the UI:** *Users* becomes **Users & roles** with an Accounts /
  Roles tab pair. The Roles tab lists each role with its grants, how many accounts
  hold it, and a built-in/yours badge; built-ins open read-only with **Duplicate**
  to make an editable copy. The role editor sets every section to *—* / *read* /
  *write* with all thirteen visible at once — no scrolling to check you didn't
  grant `hosts`. Accounts gained **Roles** and **Access** columns, roles are
  assignable in the create/edit forms, and an account whose grants are all
  read-only is labelled *view only* even without the read-only flag.

  _This is phase 1 of [design/rbac-roles-and-host-scoping.md](design/rbac-roles-and-host-scoping.md); per-host scoping is phase 2._

### Documentation
- **`docs/hosts.md` now covers two SSH-host requirements** that produced
  confusing failures. The remote `sshd` must allow forwarding
  (`AllowTcpForwarding`) because the Docker API is tunnelled over an SSH channel
  — Alpine ships it as `no`, and `sshd` honours the *first* occurrence of a
  keyword, so appending to `sshd_config` is silently ignored. This otherwise
  yields a half-working host: `docker compose` uses its own `dial-stdio` channel
  and needs no forwarding, so **Projects deploys succeed while monitoring
  fails**. Also noted that an agent holding several keys can exhaust `sshd`'s
  `MaxAuthTries` before the right key is offered.
- **New [How it's tested](docs/testing.md) page** — the app is pointed at real
  Docker daemons, so this spells out the five test tiers (unit, adversarial
  "pentests", runtime smoke, integration against a real daemon, and multi-daemon
  end-to-end over TCP and SSH), how to run each, and — deliberately — **what is
  not covered**: CI runs only the deterministic tiers, there's no browser/UI
  suite, and coverage is unit-only. Linked from the README and CONTRIBUTING.

### Removed
- The **Go Report Card badge**, which now renders "go report: retired" since the
  service shut down. It returned HTTP 200, so it displayed a misleading grade
  rather than failing visibly as a broken image.

## [1.5.1] — 2026-07-30

### Changed
- **Release signatures are now a cosign bundle.** The release workflow moved to
  cosign v3, which writes a single Sigstore bundle instead of a detached
  signature + certificate pair, so releases now ship `SHA256SUMS.bundle` in place
  of `SHA256SUMS.sig` / `SHA256SUMS.pem`. Verify with
  `cosign verify-blob --bundle SHA256SUMS.bundle … SHA256SUMS` (needs **cosign
  v3+**); releases up to v1.5.0 keep the old pair. The workflow now also asserts
  the bundle exists before publishing, so a signing regression fails the release
  instead of silently shipping unsigned assets.
- **Dependencies updated** — Go modules (incl. `golang.org/x/crypto`,
  `modernc.org/sqlite`, `go-chi`, `go-ldap`, `go-redis`, `coder/websocket`),
  frontend packages (incl. React, Vite, Recharts, `@xyflow/react`) and the
  pinned GitHub Actions.

### Fixed
- **`CHANGELOG.md` — restored the missing `[1.5.0]` heading.** The v1.5.0 entries
  had been left sitting under `[Unreleased]` with no version heading of their own,
  which also orphaned the existing `[1.5.0]` link definition.

## [1.5.0] — 2026-06-16

### Added
- **Image vulnerability scanning** — the Images page gains a **Scan** action that
  runs [Trivy](https://trivy.dev) against an image on the selected host and shows
  a severity summary plus a CVE table (package, installed vs. fixed version,
  advisory link). Trivy is an optional dependency probed at runtime; when it's
  absent the dialog says how to install it. Scans run live (not persisted). The
  image reference is validated before it reaches the CLI (no argument injection).
- **Remote Projects** — a managed Compose project can now target a **remote
  Docker host** (added under Hosts), not just the local daemon. Pick the host at
  create time or in the project's Settings; deploy/down/restart run
  `docker compose` against that host (TCP+TLS or SSH). Host TLS certs are written
  to a private, mode-0600 temp dir only for the duration of the command and wiped
  afterwards. First cut supports **images and named volumes**: a compose file
  that bind-mounts a local host path is blocked on remote deploy with a clear
  message (the remote daemon can't see local files — file sync is a follow-up).
- **Private-registry tag autocomplete** — image-tag suggestions in the editor and
  Create-container form now also list tags from a **configured private registry**
  (the Docker Registry v2 API, with the registry's stored credentials and a Bearer
  token handshake), not just Docker Hub. Only hosts you've added under Registries
  are ever contacted; the token realm is constrained (https, no internal address)
  to avoid SSRF.
- **LDAP group → section mapping** — Settings → LDAP can now map LDAP groups to
  RBAC sections, so a user's allowed sections follow their group membership. A
  user's sections are the union across every mapping whose group they're in. When
  any mapping is configured, LDAP is authoritative for non-admin users' sections
  (recomputed from group membership on each login); group DNs match on the full
  DN case-insensitively and unknown section names are ignored. The admin role
  stays sticky once granted (no auto-demote on group removal).
- **Schema-aware Compose autocomplete** — editing a Compose file now suggests
  keys at the right nesting level (top-level, service, and nested `build` /
  `healthcheck` / `deploy` / `logging` blocks) and known enum values (e.g.
  `restart:` → `always` / `unless-stopped` / …) as you type, complementing the
  existing image-name completion and server-side `docker compose config`
  validation. Suggestions only apply to Compose files, not arbitrary YAML.
- **Built-in self-signed TLS certs** — `dockercmd --make-certs [hostnames…]`
  generates an ECDSA self-signed certificate + key into `<data-dir>/tls/` (key
  mode 0600), covering localhost / 127.0.0.1 / ::1 plus any hostnames or IPs you
  pass, and prints the `DC_TLS_CERT` / `DC_TLS_KEY` to serve HTTPS — no `openssl`
  needed. For public hosts use a real CA / Let's Encrypt.
- **Alert rule import/export** — the Alerts → Rules tab can now export every rule
  to a portable JSON bundle and import rules from one, so rule sets can be
  version-controlled or moved between instances. Webhooks are referenced by name
  (never by internal id, and their URLs/secrets are never included); on import an
  unknown webhook name leaves the rule without a destination and is reported.
  Imported rules are validated (type, severity, config shape and size) and always
  created anew — an import never overwrites or deletes existing rules.
- **In-app one-tap update** — admins now get an "Update & restart" button on the
  update-available banner. It downloads the latest release, verifies its SHA-256
  (the same fail-closed check as `--self-upgrade`), atomically replaces the binary
  and restarts the process in place (re-exec), then the UI reconnects on the new
  version. Gated to admins and disabled with `DC_SELF_UPDATE=0` (the banner still
  shows). Not offered on Windows (restart the service manually).

### Changed
- **Consistent tab bars** — Templates now uses the same underline tab strip as
  Alerts and the container detail view (a shared `Tabs` component), instead of
  its own pill buttons. Icons and per-tab counts are preserved.

### Security
- **Host TLS private keys are encrypted at rest** — a TCP host's client private
  key (`hosts.tls_key`) was stored in plaintext in the database; it's now
  encrypted with the same AES-256-GCM cipher that protects registry/SMTP secrets
  (the CA and client certificate are public, so they're stored as-is). Existing
  plaintext keys are migrated transparently on the next start.

### Fixed
- **Windows build** — `internal/tlscert` used `syscall.O_NOFOLLOW`, which is
  undefined on Windows and broke the cross-compiled Windows release binary. The
  flag is now applied via a platform constant (`O_NOFOLLOW` on Unix, no-op on
  Windows).

## [1.4.4] — 2026-06-15

### Fixed
- **The APT repository is now actually published.** In v1.4.3 the apt job failed
  to import the signing key (`gpg: no valid OpenPGP data found`) because the
  armored key in the `APT_GPG_PRIVATE_KEY` secret had lost its armor lines on
  paste. The key is now stored base64-encoded and decoded in CI, so a multi-line
  block can't be mangled — `apt install dockercmd` works from the signed repo.

## [1.4.3] — 2026-06-15

### Fixed
- **Release pipeline now actually publishes the `.deb`/`.rpm` packages and the
  APT repository.** In v1.4.2 these were lost: the packaging/apt jobs tried to
  add assets to an already-created **immutable** release and hit
  `422 Cannot upload assets to an immutable release`, which failed packaging and
  skipped the apt publish. The packages are now built in the `release` job and
  uploaded in the single `gh release create`, and `apt` publishes from the
  finished release. (Binaries, signatures, the container image and the Homebrew
  tap were unaffected in v1.4.2.)

## [1.4.2] — 2026-06-15

### Added
- **Homebrew tap** — install via `brew install koduj-dev/tap/dockercmd` (macOS &
  Linux/Linuxbrew). The formula pulls the signed release binary for your
  OS/arch; a release job renders it from `deploy/homebrew/dockercmd.rb.tmpl` and
  pushes it to [koduj-dev/homebrew-tap](https://github.com/koduj-dev/homebrew-tap)
  on each tag (when the `HOMEBREW_TAP_TOKEN` secret is set).
- **Debian/Ubuntu `.deb` and Fedora/RHEL `.rpm` packages** — built per release
  (amd64 + arm64) with `nfpm` and attached to the GitHub release. Each installs
  the binary, a hardened systemd unit, the man page and an
  `/etc/docker-commander/commander.conf` conffile, and sets up the `dockercmd`
  service.
- **Signed APT repository** — `apt install dockercmd` from a GPG-signed repo
  served on GitHub Pages (<https://koduj-dev.github.io/apt>). A release job adds
  the new `.deb` (after verifying its provenance) to the
  [koduj-dev/apt](https://github.com/koduj-dev/apt) archive with `reprepro` and
  re-signs it (gated on the `APT_REPO_TOKEN` + `APT_GPG_PRIVATE_KEY` secrets).

## [1.4.1] — 2026-06-15

### Added
- **`--help`, `--version`, and a `man` page** — `dockercmd --help` (and `-h`)
  now prints a complete usage: a synopsis, the **standalone actions**
  (`--version`, `--self-upgrade`, and `--install-service` /
  `--uninstall-service` / `--service-status` — previously undiscoverable because
  they're parsed before the flag set) and every option. `dockercmd --version`
  (or `dockercmd version`) prints the build version. Installing as a service now
  also installs a **`man dockercmd`** page — embedded in the binary, kept in
  sync with the flags by a test, and written by both `--install-service` and the
  `install-linux.sh` / `install-macos.sh` scripts.
- **Official container image** — a multi-arch (amd64/arm64) image published to
  **`ghcr.io/koduj-dev/docker-commander`** on each release. Built from a
  distroless base (no shell/package manager), it runs as a non-root user and
  embeds the UI; mount the Docker socket and a `/data` volume to run it. See the
  README Quick start.
- **Signed releases, SBOM & build provenance** — release artifacts now carry a
  keyless **cosign** signature over `SHA256SUMS` (`SHA256SUMS.sig` / `.pem`), an
  SPDX **SBOM** (`dockercmd.sbom.spdx.json`), and per-binary SLSA build
  **provenance** (`gh attestation verify …`); the container image gets provenance
  and SBOM attestations and is cosign-signed too. Verification steps are in the
  README.
- **`go install` support** — documented `go install
  github.com/koduj-dev/docker-commander/cmd/dockercmd@latest` as an install path.

### Security
- **Supply-chain hardening of the release pipeline** — every GitHub Actions step
  is now **pinned by commit SHA** (a moved tag can't slip code into a run that
  holds `id-token` / `attestations` / `packages` write); the cosign signature
  over `SHA256SUMS` also **covers the SBOM**; the container image is signed
  **recursively** (`cosign sign -r`, so each per-platform manifest is signed, not
  just the index); and the README's `docker run` is hardened (`--read-only`,
  `--cap-drop ALL`, `--security-opt no-new-privileges`, localhost bind, digest
  pinning) with an explicit warning that mounting the Docker socket grants
  host-root-equivalent access.

## [1.4.0] — 2026-06-15

### Security
- **Client IP is no longer spoofable** — the app previously used chi's
  `middleware.RealIP`, which trusts `X-Forwarded-For` / `X-Real-IP` from **any**
  client (chi now deprecates it as spoofable). Because every IP-based control —
  login & OAuth **rate limits**, the **loopback 2FA exemption**, and **audit**
  records — keys on the client address, a remote attacker could forge it: claim
  `127.0.0.1` to skip 2FA, or rotate `X-Forwarded-For` values to evade
  brute-force throttling. Forwarded headers are now honoured **only** from
  proxies you explicitly trust via **`DC_TRUSTED_PROXIES`** (IPs/CIDRs); with
  none set (the default) the real TCP peer is used and forwarded headers are
  ignored. The client IP is also normalised to a bare IP, fixing previously
  port-keyed (ineffective) rate limiting on direct connections. **If you run
  behind a reverse proxy, set `DC_TRUSTED_PROXIES`** so the real client IP is
  recovered — see [deployment](docs/deployment.md).

### Added
- **Configurable stats sampling interval** (`DC_METRICS_INTERVAL`, default `15s`)
  — the monitor samples every running container's stats on this interval to feed
  the charts/history and resource alert rules. On a host with **many containers**
  the sweep can dominate CPU (on the app and the Docker daemon); raising the
  interval is the first lever. Previously hard-coded.
- **Optional profiling endpoints** (`DC_PPROF=1`) — serves Go's `net/http/pprof`
  on a **dedicated `127.0.0.1:6060` listener** (separate from the main port, so
  it's physically unreachable off-box and immune to `X-Forwarded-For` spoofing),
  for diagnosing CPU/allocation/goroutine issues with `go tool pprof`. Off by
  default. See [deployment → diagnosing high CPU](docs/deployment.md).
- **Per-host reachability monitoring + alerts** — the engine now pings every
  enabled host on an interval and tracks whether its Docker daemon is reachable.
  The **Hosts** page and the sidebar **host switcher** show a 🔴 *unreachable*
  badge, and a host going **offline** (or **recovering**) raises an alert in the
  in-app feed and, when SMTP is configured, an email — honouring the host's
  per-host alert recipient. This watch is automatic; it needs no alert rule. The
  first probe never alerts, so an already-down host at startup stays quiet until
  it actually changes state.
- **Section-gated live stream** — the shared `/api/ws` WebSocket that streams
  container **stats** and **logs** is now checked against the user's **live
  RBAC** per subscription. It was previously open to any authenticated user;
  both channels now require the `containers` section (every consumer needs it to
  resolve a container anyway), so a user without it can no longer stream a
  container's data. Backed by an adversarial test.
- **MCP Admin overview** — a new admin-only page (**System → MCP Admin**) giving
  a fleet-wide view of MCP credentials: **every user's** active API tokens
  (annotated with the owner) and all registered **OAuth clients**, with the
  ability to **revoke** any token or **remove** any client (the latter purges its
  codes and refresh tokens too). Secrets are never exposed — only metadata. Gated
  by the `__admin` section; backed by store/handler unit tests and adversarial
  pen tests (admin-gating, IDOR, secret-leak). Makes MCP team-ready.
- **Remote control from AI tools (MCP)** — an optional, **off-by-default**
  **Model Context Protocol** server (`DC_MCP_ENABLED`) so AI tools (**Claude
  Code**, **Claude Desktop**, **Cursor**) can monitor and *safely* operate Docker
  **as the authenticated user**. ~20 tools — read (containers, logs, images,
  projects, volumes, networks, stats, metrics history, events, audit) and *safe*
  control (start/stop/restart a container, deploy/down a managed project) — plus
  MCP **resources** (container inventory, compose files) and **prompts** (curated
  ops workflows). Two auth paths: a **bearer API token** from a self-service
  **MCP Access** page (Claude Code / scripts), or a self-contained **OAuth 2.1**
  server — PKCE, dynamic client registration, audience-bound access tokens with
  rotating refresh tokens — for Claude Desktop / Cursor (needs
  `DC_MCP_PUBLIC_URL`). Every call reuses the app's **RBAC**, and a token can only
  **narrow** its owner's rights (a section subset + read-only). Container env
  vars, audit detail and event attributes are kept out of tool output; there is
  deliberately **no exec, image export, volume-content read, prune or remove**.
  Backed by unit, end-to-end runtime-smoke, and adversarial pen tests. Serve
  behind HTTPS. See [docs/mcp.md](docs/mcp.md).
- **Docker image autocomplete** — typing an image reference now suggests names
  and tags: in the **compose editor** (on `image:` lines) and in the **Create
  container** form. Suggestions blend the host's locally-pulled images (instant,
  offline) with a **Docker Hub** repository search (proxied through the host
  daemon, so no credentials leave the process) and, after a `:`, Docker Hub's
  **tag** list. Everything degrades to local-only when offline.
- **Builder — service instances & clusters** — a block can now be added **more
  than once**, each as a service **instance** with its own editable key (`db`,
  `db-2`, …) and its own named volumes (auto-de-duplicated), so you can build a
  cluster of the same service. The live preview now also **validates** the
  assembled compose (`docker compose config`) and shows valid / warnings /
  invalid.
- **Builder — shared definitions (YAML anchors)** — the builder can now include
  reusable **top-level anchors** (e.g. `x-pg-common: &pg-common …`) emitted above
  `services:`, so a cluster of services can share one definition (security, cert
  mounts, …). Pick which services **merge** each anchor (a `<<: *pg-common` is
  injected per instance) — including into otherwise read-only built-in services.
  Pick built-in anchors (Service defaults, Secured Postgres) or save your own;
  they're managed on the Templates page like service blocks.
- **Templates management page** — a new **Templates** section (under Projects'
  permission) to manage presets, builder service blocks and shared definitions
  in one place: edit a user preset's files in the multi-file editor, rename it,
  add/edit/delete your own service blocks and shared definitions, inspect
  built-in ones read-only, and **duplicate** any preset, service block or shared
  definition (including built-ins) into a new editable copy. The **New project**
  dialog now shows a **live read-only preview** of the `compose.yml` a template
  or builder selection would produce, and the project editor opens wider.
- **Project templates & builder** — creating a project now offers three ways to
  scaffold it, all rendered server-side: **Template** (ready-made presets —
  Nginx static, Nginx + Postgres + Adminer, LEMP, Node + Postgres + Redis — with
  fill-in **variables** and auto-generated secrets), **Builder** (the *skládačka*:
  tick service blocks — Nginx, PHP, Node, Postgres, MySQL, Redis, Adminer — and
  they're merged into one compose), and **Import** (`.zip`). **Save as preset**
  snapshots a project into a reusable preset, and you can add your own service
  blocks to the builder. Built-in presets/blocks are embedded; user-saved ones
  live in the data dir (the catalog is structured for a future remote source).
- **Self-install as a service** — `dockercmd --install-service` sets the binary
  up as a **systemd** service (Linux) or a per-user **launchd** LaunchAgent
  (macOS), with `--uninstall-service` and `--service-status`. Equivalent
  idempotent installer scripts also ship in `deploy/` (`install-linux.sh`,
  `install-macos.sh`, and `install-windows.ps1` via a Scheduled Task).

### Changed
- **Sidebar navigation** — the *Compute* group is split into **Workloads**
  (Containers, Stacks, Projects, Templates) and **Storage** (Images, Volumes) so
  the menu stays scannable as the feature set grows.

### Fixed
- **Bind-mounted project files were unreadable in containers** — seeded and edited
  project files were written `0600` / dirs `0700` owned by the service user, so a
  container running as a non-root uid (e.g. Nginx's worker, PHP-FPM's www-data)
  got `Permission denied` on bind-mounted files — the `nginx-static`/LEMP presets
  failed to serve `./html` / `./app`. Project files are now `0644` and their dirs
  `0755` (confinement stays at the data dir, which is `0700`). Existing projects
  created before this fix need to be re-created to pick up the new permissions.
- **Compose / Projects under systemd** — the `docker compose` CLI was reported as
  unavailable (Deploy/Down disabled, with a warning) when Docker Commander ran
  under the hardened systemd unit. `ProtectHome=true` makes the service user's
  `~/.docker` inaccessible, which breaks the docker CLI's plugin discovery; the
  unit now sets `DOCKER_CONFIG` to a writable path so the compose plugin is found.

## [1.3.0] — 2026-06-08

### Added
- **Self-update** — an admin **"update available"** banner that checks the GitHub
  Releases API against the running version (cached; `DC_UPDATE_CHECK=0` disables
  the outbound call), plus a **`dockercmd --self-upgrade`** command that downloads
  the right OS/arch asset, **verifies its SHA-256**, and atomically replaces the
  running binary. `--self-upgrade --check` reports whether an update is waiting
  without installing it.
- **Volume file browser** — browse, upload, download, delete and create folders
  inside a named volume (via a short-lived helper container, so it works on
  local / TCP / SSH hosts). **Upload & extract** a `.zip` / `.tar` / `.tar.gz`
  into a volume or container, and **seed a new volume** from an archive.
- **Project editor — real code editing & validation:**
  - A **CodeMirror 6** editor with YAML / JSON / shell / Dockerfile / `.conf`
    highlighting (replacing the bare textarea).
  - **Live, inline validation** of the *unsaved* buffer: compose via
    `docker compose config` (anchors, merge keys, `${VAR}` interpolation and
    `extends`/`include` resolved) shown as diagnostics on the right line;
    instant YAML / JSON / `.env` syntax lint; **Dockerfile** lint via
    `docker build --check`.
  - Compose **warnings** (unset variables), a **Resolved** preview (the fully
    flattened compose), and a **Summary** overview (services / ports / volumes +
    a duplicate-host-port check).
  - **Binary/data files** can live alongside the compose file (raw upload,
    download-only in the tree).
  - **New-project templates** — Nginx, Nginx + PHP-FPM, Postgres + Adminer, Node.
- **Networks — full management** — **create** (driver, subnet, gateway, internal,
  attachable), **connect** / **disconnect** containers, and **prune** unused
  networks; plus search / status filter on the list.
- **Topology at scale** — a **Find container** search, **filter by compose
  stack**, a **force-directed 2D layout** (instead of one tall column), a compact
  **list view** (with published ports), and a node-count badge. The network
  detail reuses the same graph/list renderers.
- **Confirmation dialogs** for every destructive action (delete / remove /
  prune), app-wide, replacing one-click and `window.confirm`.

### Changed
- Topology defaults to **running containers only** and **hides empty networks**;
  its filters persist across reloads. Edges are straight, animated lines.
- Anonymous (hash-named) volumes are shown shortened (full name on hover); the
  in-app confirm/prompt dialog is wider.

### Fixed
- Deterministic ordering for the container / network / volume / image / topology
  lists (tie-break beyond a case-folded name).
- Project file sandbox rejects a symlink anywhere along the path; archive extract
  guards against zip-slip and zip-bombs; the extract endpoints bound the request
  body. `ComposeAvailable` no longer caches a transient failure for the process
  lifetime.

## [1.2.0] — 2026-06-05

### Added
- **Compose stacks (discover & manage)** — a Stacks view that groups containers
  by their `com.docker.compose.project` label (so stacks started with the
  `docker compose` CLI show up too), with start / stop / restart / remove for a
  whole stack and a read-only **view of the stack's compose file** (read from
  the host — directly for the local daemon, over SSH for ssh hosts). A status
  LED, filter (name / service / image, by state), collapse/expand, and a
  cursor-following hover card with ports.
- **Compose projects** — create and edit a managed project *folder* (a compose
  file plus sidecar configs / scripts / init files) in a built-in multi-file
  **tree editor**, then **deploy it with the host's `docker compose` CLI** —
  including selecting **compose profiles** to enable. Import/export a project as
  a `.zip`, redeploy, and bring it down. Deployed projects appear on the Stacks
  page (lifecycle + view-compose reused) and link back and forth. Targets the
  local Docker host; Deploy/Down are disabled when the compose CLI isn't present.
- **Disable a host** — toggle a host off so the monitor ignores it entirely (no
  events stream, no stats sampling) and it's dropped from the host switcher —
  e.g. for a laptop/host that's offline. The Hosts page shows a `disabled` badge
  and an enable/disable button.
- App-wide UX: in-app confirm / prompt / alert dialogs (replacing the browser
  ones), each page header shows its section icon, and the sidebar logo links to
  the Dashboard.

### Fixed
- UI slowness on hosts with many containers: the dashboard resource overview no
  longer re-samples every container on demand (each `docker stats` call costs
  ~1s) — it reads the monitor's background snapshot, and the stats sweep runs
  less often. Also, an unreachable host no longer stalls the stats poll or spams
  reconnects (timeouts + exponential backoff; disable it to skip it entirely).
- Stable, alphabetical ordering for Containers (running first, then A→Z),
  Images, Volumes, Networks and Topology — they previously came back in the
  daemon's arbitrary order (which shuffled on reload).
- Dashboard "Open ports" no longer shows ports of containers that have since
  stopped — the cached scan is filtered to the currently-running containers and
  refreshes on Docker lifecycle events.
- Restored the pointer cursor on buttons (Tailwind v4 had dropped it).

### Changed
- Upgraded the frontend stack to current majors: **React 19**, **Vite 8**,
  `@vitejs/plugin-react` 6, **React Router 7**, **Tailwind CSS 4** (and the
  GitHub Actions to v6). No behavioural changes intended.

### Project / infrastructure
- Community health files: Code of Conduct, contributing guide, security policy,
  and issue / pull-request templates.
- Dependabot for Go modules, npm and GitHub Actions (weekly, grouped).

## [1.1.0] — 2026-06-04

### Added
- **Host detail** — an info panel per host (hardware, OS/kernel, Docker engine
  config, container/image counts), with a note that Docker Desktop reports its
  Linux VM, not the desktop OS.
- **Discoverable host switching** — the sidebar "Viewing host" switcher is now
  prominent and every page header shows the active host, so multi-host views are
  clearly separated.
- **2FA choice at first-run setup** — enable 2FA now (enrollment follows) or
  defer it (localhost stays password-only; toggle it later in Settings).
- **Config file** — settings can live in `/etc/docker-commander/commander.conf`
  (`%ProgramData%\…` on Windows); override with `-config` / `$DC_CONFIG`.
  Precedence: flag → env → file → default.
- **Listen address as host + port** — `DC_HOST` / `DC_PORT` (and a `-p`
  shorthand); the full `DC_ADDR` is kept as a legacy override.
- **Native HTTPS** — set `DC_TLS_CERT` + `DC_TLS_KEY` to serve TLS directly,
  without a reverse proxy.
- **Dashboard: resource breakdown** — pie charts of each running container's
  share of the host CPU and memory.
- **Dashboard: open-ports scan** — a host-wide map of published ports with
  **active service fingerprinting** (SSH / HTTP(S) / SMTP / Redis / TLS /
  banner); SSH hosts are probed through their tunnel. Per-container probing is
  also available on the container detail page.
- **Health & version** — unauthenticated `GET /healthz` (alias `/health`) for
  load balancers / k8s; build version shown in the sidebar footer and at
  `GET /api/version`.
- **Alerts in the system log** — every fired alert is written to stderr as a
  structured line, so failures reach the journal / syslog, not just the in-app
  feed.
- **List filters** — status filters (running·stopped, in-use·unused) for
  Containers, Images and Volumes.
- **Per-user preferences** — list filters, status and page size are stored
  server-side, so they follow the account across browsers.
- **Audit pagination** — search + prev/next paging over the audit log.
- **Scroll restoration** — returning from a detail page lands where you were.
- **Near-real-time dashboard** — refreshes are driven by the Docker events
  stream, so containers starting/stopping show up almost immediately.

### Changed
- Default listen port `8080` → **`8470`** (less likely to collide).
- Configuration consolidated on the single config file (the separate systemd
  env example was removed).
- Stronger guidance for remote hosts: prefer **SSH**, and TLS/firewall warnings
  for exposing the Docker daemon over TCP.

### Fixed
- **SSH hosts now connect** — the Docker-over-SSH transport failed with
  `lookup docker.ssh … no such host` because `client.WithHost` clobbered the
  tunnel's `DialContext`; option order is fixed.
- **Dashboard no longer crashes** when no containers are running (Go `nil` slice
  → JSON `null` → `null.length`).
- **Remote port scans no longer hang** — the SSH-tunnelled dialer now honours a
  timeout.
- Dark-theme `<select>` dropdowns no longer render white-on-white.
- Pie-chart tooltip text is readable on the dark theme.
- The resource-usage section reserves its space (no layout jump) and shows
  errors in place of the charts.

### Tooling / tests
- Added a unit + integration test suite (~66% coverage). CI runs `go test
  -short` (deterministic); Docker/Redis/LDAP/SMTP integration tests are gated
  behind `testing.Short()`. GitHub Actions bumped to the Node-24 majors.

## [1.0.0] — 2026-06-02

Initial release: a single CGO-free Go binary with an embedded React UI.

- **Monitoring** — live CPU/memory graphs, historical charts (Redis/in-memory),
  aggregated logs with level detection, regex search and parse rules, events
  feed, diff/top/df, raw inspect.
- **Control** — full container lifecycle, in-container file browser (`docker
  cp`), images (pull/build/push/tag/save/load/import/history/prune), volumes &
  networks CRUD, interactive shell.
- **Multi-host** — local / TCP+TLS / SSH daemons with verified host keys.
- **Alerting** — state / resource / log / restart rules → webhooks, email
  (SMTP, per-host), in-app feed, Prometheus `/metrics`.
- **Security & admin** — Argon2id + TOTP 2FA, multi-user with roles /
  per-section permissions / read-only, feature flags, audit log, optional LDAP;
  secrets encrypted at rest.

[1.7.5]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.7.5
[1.7.4]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.7.4
[1.7.3]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.7.3
[1.7.2]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.7.2
[1.7.1]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.7.1
[1.7.0]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.7.0
[1.6.6]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.6.6
[1.6.5]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.6.5
[1.6.4]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.6.4
[1.6.3]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.6.3
[1.6.2]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.6.2
[1.6.1]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.6.1
[1.6.0]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.6.0
[1.5.1]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.5.1
[1.5.0]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.5.0
[1.4.4]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.4.4
[1.4.3]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.4.3
[1.4.2]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.4.2
[1.4.1]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.4.1
[1.4.0]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.4.0
[1.3.0]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.3.0
[1.2.0]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.2.0
[1.1.0]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.1.0
[1.0.0]: https://github.com/koduj-dev/docker-commander/releases/tag/v1.0.0
