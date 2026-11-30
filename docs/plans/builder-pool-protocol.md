# Builds on builder machines: the protocol, `abcp builder`, and the remote command runner (builder pool PR 2 of 5)

Date: 2026-11-29

Exact base: `e18f30d` (PR #215), with `main` at `1059ae3` (#216, `GET /v1/capacity`) merged in before the code.

Status: **agreed by Stream B (2026-11-29); PR 2 is live since 17:47Z with `"dispatch": false` (§11); PR 3 (the
fetch-back, the mirror, dispatch and the capacity numbers, §12) is merged as #219 (`3c07d7a`) and live; PR 4's code (a
lost builder, Spot's notice, a restart and a paused run recover, §13) is merged as #220 (`4df366e`) and live; the signed
identity document check (§14) is on its branch, not live; PR 5 (acceptance on builders, §15) is merged as #223
(`832eeab`), behind `accept_on_builders`, off by default; PR 6 (open-model runs on builders, §16) is on its branch, not
live, behind `open_models`, empty by default.** Merging and any
restart need the owner's word. Repo C design note `BUILDER_POOL.md`: §4 is ABCP's side, §5 is AWS's. PR 1 of the five is
`GET /v1/capacity` (#216, live). Stream B's review and the facts measured on `df-live-1` are folded in below; §10's
questions are settled.

## 1. Why, and the principle

- The owner, 2026-11-29: builds must scale up and down with the load. Today every build runs on `df-live-1`, at most
  `--parallel-runs` per repository (`run.go:522-547`, slots in `repository_lease_linux.go:126-185`).
- **The principle (`BUILDER_POOL.md` §4): only processes move to builders, never the state.**
  - `abcp run` stays on `df-live-1`. It keeps the run's lifecycle: the ledger, the evidence, the runtime catalog, the
    owner lease, the action journal and the activity store.
  - A builder runs only the walled commands, through a second implementation of the runner `abcp run` already uses
    (`run.CommandRunner`, `run.go:250-261`), with the run's folder made on the builder.
- **The five PRs:** (1) `GET /v1/capacity`; (2) this plan: the protocol, `abcp builder`, the listener and the remote
  runner, the engine's command only; (3) the fetch-back by bundle and the mirror; (4) lost builders, Spot's notice,
  restarts and paused runs; (5) acceptance on builders.

## 2. Where the code and §4 differ, and the fixes

§4 holds, but the code shows six places where it needs a precise fix. Each fix is part of this plan.

1. **The runner is not the whole seam.** Ralphex goes through `r.processes` (`run.go:936`), but `abcp run` also reads
   and writes the walled run's folder directly around it:
   - `prepareWalledRun` makes the folder and clones the repository (`walled.go:171-273`);
   - `executionPlanFor` writes the plan copy into it (`walled.go:298-346`);
   - `prepareEngine` writes the engine's settings and binds its sign-in and session folder (`walled.go:371-444`);
   - `guardRewrites`, `markBroughtBack` and `pointRunBranch` write its hook, its mark and the review base
     (`walled.go:72-97`, `reviewbase_linux.go:82-123`);
   - `Wall.Args` checks that every source is a real path on this machine (`wall.go:358-410`);
   - `Wall.Check` starts a wall here (`wall.go:451-463`);
   - `bringBack` runs `git fetch` from the folder's `.git` (`walled.go:637-685`).

   **Fix:** the remote runner takes a description of the prepared folder (a dispatch spec, §4.2), and `abcp builder`
   makes the same folder from it on the builder, then builds and checks the wall itself.
2. **Acceptance shares the runner with Ralphex** (`acceptance.New(r.processes, …)`, `run.go:1117`). A remote
   `processes` would send acceptance too. **Fix:** a second runner, only for the engine's command
   (`Runner.SetBuilderDispatch`). `r.processes` stays local. PR 5 moves acceptance on purpose.
3. **The slot is taken in `abcp run`, not in serve's admission.** Serve launches `abcp run` at once
   (`controller_linux.go:606-633`). The run then waits for its slot itself (`run.go:534`). **Fix:** the local-or-builder
   choice is made in `abcp run`. It asks serve for a builder lease over a local socket (§6). Serve keeps the builder
   registry and the leases.
4. **The activity collector needs more than the progress files.** Its Git reads find the worktree that holds the run's
   branch inside the run's repository (`resolveWorktree`, `binding.go:413-467`). A checkpoint needs that worktree clean
   at its HEAD (`checkpoint`, `checkpointClean`, `binding.go:368-521`). A mirror of `.ralphex/progress` alone would leave
   a remote run's activity at "worktree missing", with no checkpoints and so no previews during the build. **Fix
   (PR 3):** see §5.3.
5. **The same wall file bytes do not make the same wall.** `LoadBuildWall` also records the host's `/bin` and `/lib*`
   links (`wall.go:147-163`) and bubblewrap's digest and version (`wall.go:137-146`). All three go into every wall's
   arguments and evidence. **Fix:** registration carries the links and bubblewrap's digest and version, and serve
   compares them (§3.4).
6. **The repository's template wall file differs from live; the builder image follows live.**
   - The live `abcp-config/build-wall.json` lists `~/autobuild-vendor/templates-mirror.git` among the **canaries**, not
     the libraries. `templates`, `library` and `brands` are **shared read roots**. The libraries are only the kits:
     `~/autobuild-vendor/{forms,eol,node,expo,pwa,electron,extension,shopify,woo,woo-plugin,wp-site}`.
   - `checkWallFile` requires every library path to exist (`wall.go:205-214`) and refuses a canary inside a bound path
     (`wall.go:239-247`). A builder has no `templates-mirror.git`, so it loads the live file as it is: the mirror is a
     canary there, and must be absent, as it is.
   - The template copy reads the mirror outside the wall, in `abcp run` (`templatecopy.go`), so no build reads it.
   - **Fix (done in PR 2):** the repository's template `deploy/build-wall/build-wall.json` now has the live layout, and
     `TestTheTemplateWallFileHasTheLiveLayout` holds it there. The builder image carries the live file's bytes.

Three details that are not contradictions but change how the pieces fit:
- The API-key lanes are env files only (`abcp-config/lanes/codex-api.env`: `CODEX_HOME`, `OPENAI_API_KEY`;
  `claude-api.env`: `CLAUDE_CONFIG_DIR`, `ANTHROPIC_API_KEY`, model names; `change-api.env`). They reach the engine
  through the environment (`lane.Environment`, `run.go:846-849`), so the key travels in the `start` frame's environment.
  - `prepareEngine` binds `<CODEX_HOME>/auth.json` read-write whenever that file is there (`walled.go:400-403`), so the
    bind does apply to an API-key Codex lane whose home holds one. Live's `~/.codex/lanes/codex-api/auth.json` holds only
    `OPENAI_API_KEY` and `auth_mode`, no tokens.
  - **So the builder makes that file from the key alone** (§4.2): the dispatch names it (`sign_in`, with its
    `auth_mode`), and the builder writes `{"OPENAI_API_KEY": <the start frame's key>, "auth_mode": …}` in its tmpfs at
    `start`. No file's bytes and no secret travel; the key is in memory only, as the environment is.
  - The claude-api lane's home holds no sign-in. A Codex `auth.json` with tokens, or another key than the lane's, or any
    Claude `.credentials.json`, makes the run not dispatchable.
- The wall also binds the plan and the context capsule at their own paths, in the profile's input folder inside the
  product repository, and Ralphex's settings folder from `abcp run`'s `/tmp` (`walled.go:564-593`, `run.go:721`).
  These travel too.
- Forget reads the engine session folder from the start evidence (`isolation.sessions`, `eviction/forget.go:701-718`).
  A remote run's start evidence keeps the session path on `df-live-1`, where PR 3 mirrors the log.

## 3. The protocol

### 3.1 Two legs

```text
abcp builder (builder, uid 1000) --TLS 1.3, port 18890, out only--> abcp serve (df-live-1) <--Unix socket-- abcp run
```

- **Builder to serve:** one TLS connection per builder, opened by the builder to `df-live-1`'s private address. A
  builder has no inbound port.
- **`abcp run` to serve:** a Unix socket, `<service root>/builders/dispatch.sock` (0600, in a 0700 folder). It carries
  the same frames. Serve relays a dispatch's frames between the run and its builder and checks each one's epoch.
- **Decision: serve relays; `abcp run` never opens a network port.** Builders reach one address and port, and serve
  already owns the registry. The other ways are worse: each `abcp run` listening needs a port per run, and passing the
  builder's connection to the run's process needs descriptor passing between processes.
- **The cost:** a remote run also depends on serve. If serve stops or crashes, its builders' connections go. A local
  build would keep running, since `abcp run` is a plain child of serve (`controller_linux.go:1583-1590`). PR 4 handles
  this like a lost builder (§7).

### 3.2 Transport and framing

**Decision: one TLS 1.3 connection per builder, carrying length-prefixed frames.** Each frame has a strict-JSON header
and an optional binary body:

```text
uint32 header length | header (JSON, at most 64 KiB) | uint32 body length | body (bytes, at most 1 MiB)
```

Every header has `type`. Each dispatch frame also has `dispatch_id` and `epoch`. Headers are decoded with
`strictjson`: unknown fields, duplicate fields and unknown types are refused, and the connection is closed. Streams
(output now; bundles, files and progress later) are cut into chunks of at most 256 KiB and interleaved. Each stream has
a credit window of 1 MiB: the receiver sends `credit` as it consumes, so one slow stream never blocks a heartbeat or
another run's output.

Why this, from what the codebase uses:
- **ABCP's own local protocols are framed JSON over one connection.** The change jobs' broker uses JSON lines over a
  Unix socket (`stackjob/changetool.go:99-140`). The stack tool uses JSON over stdio. The same codec serves both legs
  here, so serve's relay forwards frames.
- **Only the standard library:** `crypto/tls`, `encoding/binary`, `strictjson`. `go.mod` has two direct dependencies
  (pgx, x/crypto). This adds none.
- **Binary bodies stay binary.** Output, bundles and progress bytes are not base64 in JSON (a third larger).
- **Serve must start work on the builder.** HTTP/2 is client-initiated, so it would need a long-poll stream with frames
  inside it anyway. Go 1.23's standard library has no HTTP/2 without TLS for the local leg.
- **The service API does not fit.** It is loopback-only (`server.go:306-339`), with 10 s read and 30 s write timeouts
  (`server.go:36-37`). That suits requests, not hour-long streams.
- **Rejected:** gRPC (a large new dependency), WebSocket (not in the standard library), SSH (`remotetarget` uses it for
  customers' hosts; it brings keys per host and a shell surface ABCP does not need).

### 3.3 TLS and authentication

- **Serve's key.** The pool file (§8) names an Ed25519 private key (PKCS#8, a protected 0600 file). Stream B makes it
  once and keeps it in `abcp-config`. At each start, serve makes a self-signed certificate for it in memory. It logs
  `key_sha256=<SHA-256 of the key's SubjectPublicKeyInfo>`.
- **The builder pins that key.** `abcp builder --server-key-sha256 <hex>`, repeatable (two for a rotation), set in the
  launch template; it is not a secret. The builder checks the pin in `VerifyConnection` and ignores the certificate's
  names and dates.
  - **Decision: a pinned key, not a CA.** One server and a pool of short-lived clients need no CA. A pin is checked
    exactly. A key kept across restarts keeps the pin.
- **TLS 1.3 only**, with ALPN `abcp-builder/1`. Anything else fails the handshake.
- **The builder authenticates in its first frame**, `hello`, with:
  - **the pool credential.** It lives in a Secrets Manager secret; the builder role may `GetSecretValue` on that one ARN
    (Stream B). The instance metadata service is closed to uid 1000 on `df-live-1` since 2026-11-29 (Stream B's
    `df-imds-root-only.service`), and builders get the same rule, so **`abcp builder` cannot read the credential through
    IMDS itself: root reads it once at boot and hands it over as a 0400 file** of the builder's user,
    `/run/abcp-builder/pool.credential` (tmpfs). Serve's copy is a file in `abcp-config` (0600, devagent), read like the
    bearer token (`ReadProtectedToken`, 32 to 512 bytes, `config.go:103-120`); the pool file may name two, for a
    rotation. Serve compares in constant time. **Both sides read files; neither calls AWS;**
  - **its EC2 instance ID**, which the boot script (root) reads from the instance metadata into
    `/run/abcp-builder/instance.json` with the private address and the market (Spot or on-demand).
  - **Decision: `abcp builder` never reads the instance metadata itself.** Everything it needs is in `/run/abcp-builder`
    (instance, credential, Spot's or the termination hook's notice).
- **Checked before TLS:** the peer address must be in the pool file's `allowed_peers`, the builders' public subnets
  `10.40.0.0/24` and `10.40.1.0/24`, and **must not be one of serve's own addresses**: `df-live-1` is in `10.40.0.0/24`,
  and a connection from `df-live-1` to its own private address skips the security group, so a build on `df-live-1`
  (which shares its network) could otherwise reach the listener. Loopback is refused too, unless the listener itself
  is on loopback (tests). Otherwise the connection is closed. The pool credential stays the main lock: `abcp-config` is a
  canary to builds.
- **Not in PR 2: the signed instance identity document.** Checking AWS's signature would prove the instance ID, the
  account and the address. It was to come in PR 4 (§10, question 3); PR 4 leaves it out until Stream B agrees its exact
  form (§13.11). Built since, in the form Stream B agreed: §14 (`identity_missing`, `identity`).

What is refused, with the code the builder is told (`refused`, then the connection closes):

| Refused | Code |
|---|---|
| a peer outside `allowed_peers`; TLS below 1.3; another ALPN | none (closed) |
| no `hello` within 10 s, or another frame first | `protocol` |
| another `protocol` value | `version` |
| a credential that is not the pool's (the log says `reason=credential`, never the value) | `credential` |
| an instance ID that is not `i-` and 8 or 17 hex digits | `instance_id` |
| a `private_ip` other than the TCP peer's address | `address` |
| with the pool file's `identity` block, a hello without `identity_document` (§14) | `identity_missing` |
| with it, a document that does not check: PEM, PKCS#7, signature, messageDigest, account, region, instance or address (§14) | `identity` |
| an instance already connected, until that session is lost (30 s) | `duplicate` |
| more than `max_builders` connected | `pool_full` |
| `slots` outside 1 to 8 | `slots` |
| a wall file of other bytes | `wall_mismatch` |
| bubblewrap of another digest or version, or other system links | `bwrap_mismatch` |
| another `abcp` binary (by SHA-256) | `abcp_mismatch` |
| a missing Ralphex binary that a pooled profile names, or one with another digest | `ralphex_mismatch` |
| a tool of another version | `tools_mismatch` |
| any of the wall file's canaries existing on the builder | `canaries_present` |
| a probe that did not pass | `probe` |
| a folder's fingerprint or a packed file's digest other than the packer's manifest names (§3.4) | `sync_mismatch` |
| serve's packer manifest missing or unreadable, or packed with another wall file or another `abcp` than serve runs | `sync_manifest_unavailable` |

`detail` names what differed (a digest, a tool, a path), never a credential. **Exit codes of `abcp builder`:**
- **3: refused for what a re-sync from `df-live-1` fixes:** `abcp_mismatch` above all (every ABCP deploy changes
  `abcp`'s SHA-256, and the packer packs serve's running binary), and `wall_mismatch`, `ralphex_mismatch`,
  `tools_mismatch`, `sync_mismatch`; `identity_missing`, `identity`, and an `--identity-file` that does not read at start
  (§14); `protocol` and `version`, since §14 (a serve that cannot read the builder's hello, §14.6). Stream B's unit
  re-syncs and restarts it on exactly this code.
- **4: refused for what only a new image fixes:** `bwrap_mismatch` (bubblewrap is held at `0.9.0-1ubuntu0.3` on both
  sides), `canaries_present`.
- 0 stopped by a signal, 1 refused at start (§3.4), 2 usage.
- Every other refusal (`sync_manifest_unavailable` among them: the packer has not run since serve's restart) is retried
  with backoff (1 s, doubling to 30 s, with jitter).

### 3.4 Registration

Before it connects, `abcp builder`:
1. refuses to run as root, and runs as the wall file's home owner (uid 1000);
2. loads its wall file with `LoadBuildWall`, from `/var/lib/abcp-builder/build-wall.json`;
   - not `$R/abcp-config`, which must not exist on a builder;
   - the file must have the same bytes as `df-live-1`'s;
3. **refuses to start where a builds root holds anything it did not make.** Each folder it makes carries a marker. At
   start, it removes only marked folders, their staging and a probe's leftovers (`.wall-probe-*`). Any other entry
   stops it: "not a builder". So `abcp builder` started on `df-live-1` by mistake removes nothing;
4. counts the wall file's canaries that exist here (on a builder, none should);
5. runs `Wall.Probe` with its own extra canaries: `/run/abcp-builder`, `/var/lib/abcp-builder` and the credential file;
6. reads its tools' versions (below), with 30 s for all of them.

`hello` then says:

| Field | What |
|---|---|
| `protocol` | `abcp-builder/1` |
| `instance_id`, `private_ip`, `market` | from `/run/abcp-builder/instance.json` |
| `credential` | the pool credential |
| `boot_id` | `/proc/sys/kernel/random/boot_id`, so serve can tell a reboot from a reconnect |
| `abcp_sha256` | its own binary's SHA-256 |
| `slots` | 2 on `m7i.xlarge` (`--slots`) |
| `wall` | `file_sha256`, `bwrap_sha256`, `bwrap_version`, `links` (`[[target, link]]`), `probe` (`passed`), `canaries_present` (a count) |
| `ralphex` | `[{path, sha256}]` for each `--ralphex <path>`, hashed on the builder. Live has one shared binary, `/home/devagent/ralphex-behavior-lab/tools/ralphex/.bin/ralphex-v1.7.0-abcp2`: every live manifest template's `ralphex.binary_path`, packed at that same path. The activity sidecar's `ralphex --serve` stays on `df-live-1`. |
| `tools` | `[{name, version}]`: every Node folder under `~/.nvm/versions/node`, `claude --version`, `codex --version`, `git --version`, pnpm's store version, the Playwright browser folder names |
| `sync` | the manifest the builder's boot sync extracted by: its `wall_file_sha256`, each folder's `{path, role, fingerprint}`, each packed file's `{path, role, sha256}` (Ralphex, `abcp`) |

**Freshness (Stream B's review): serve does not re-hash about 6 GB.** A root packer on `df-live-1` (Stream B's) writes
one zstd tar per synced folder to S3 and a manifest, `/var/lib/df-builder-sync/manifest.json` (0644, root's):
`{schema_version: 1, packed_at, wall_file_sha256, folders: [{path, role: tools|library|shared_root, fingerprint,
entries, size, object, bytes, sha256}], files: [{path, role: ralphex|abcp|wall, target, sha256, size, mode, object}]}`
(`path` on `df-live-1`, `target` on a builder; the wall file's `sha256` must be the manifest's own `wall_file_sha256`).
A copy of the live one is `internal/builderproto/testdata/live-sync-manifest-20261129.json`. The pool
file names it (`sync_manifest_file`, that path by default). At each registration serve reads it afresh and:
- refuses every builder as `sync_manifest_unavailable` while it is missing or unreadable, or names another
  `wall_file_sha256` than serve's loaded wall file, or another `abcp` than serve's running binary (the packer has not run
  since serve's restart);
- compares the builder's `sync` with it exactly: the wall file, every folder's fingerprint, every file's digest
  (`sync_mismatch`);
- requires the builder's own Ralphex digests to include every `files[role=ralphex]` and every pooled profile's Ralphex
  with the digest its manifest names (`ralphex_mismatch`).

Serve computes its own `abcp` digest, wall facts and tools' versions when the listener starts and again every 10
minutes, and compares them field by field. The manifest's fields ABCP does not read are ignored (it is the packer's
format).

Two files for root's helper on the builder (Stream B's review):
- **`/run/abcp-builder/state.json`** (`--state-file`): written whole on every change (temp, then rename),
  `{session_id, registered, dispatches, draining, updated_at}`. Root's helper sets the Auto Scaling group's scale-in
  protection while `dispatches > 0`.
- **`/run/abcp-builder/notice.json`** (`--notice-file`): the termination lifecycle hook makes the helper write
  `{kind: terminating, action_at}` (Spot's notice and a rebalance likewise). `abcp builder` sends it as a `notice` frame
  once per change. Serve logs it in PR 2; PR 4 acts on it.

`welcome` answers `session_id` (128 random bits, hex), `generation` (§6.2), `heartbeat_seconds` 10,
`lost_after_seconds` 30, `max_header_bytes`, `max_body_bytes` and `window_bytes`.

Log lines (never a credential or an environment value):
- `abcp builder registered instance=i-… slots=2 session=<8 hex>`;
- `abcp builder refused peer=10.0.3.7 instance=i-… reason=wall_mismatch detail=…`;
- `abcp builder lost instance=i-… after=30s dispatches=1`.

### 3.5 Heartbeats

- The builder sends `heartbeat` every 10 s. Serve answers `heartbeat_ack`.
- **Serve declares a builder lost** after 30 s without a frame from it, or when its connection closes. Each of its
  dispatches then gets `lost`. PR 2 fails the run as `builder_lost`; PR 4 dispatches it again.
- **The builder declares its controller gone** after 60 s without an ack. It cancels every command, removes every run
  folder, and reconnects (§4 of the design note: "stops its command after 60 s and deletes the run folder").
- Only monotonic timers on each side. No clock is compared across machines.

### 3.6 A dispatch

1. **Reserve** (run to serve): `abcp run` asks for a builder slot (§6). Serve checks the caller, picks a builder and
   writes the lease with a new epoch, then answers `reserved`. Otherwise it answers `no_builder` at once.
2. **Dispatch** (run to builder, relayed): the spec of the run's folder (§4.2), then its data streams: the base bundle,
   the files and the read paths. Each stream ends with `end`, which carries its byte count and SHA-256.
3. **Prepared** (builder to run): the builder has made the folder, built the wall from its own file and started it once
   (`Wall.Check`). It answers its wall's arguments up to `--` and its wall's evidence (`Wall.Evidence`). On a failure it
   answers `failed` with `stage: prepare`.
4. **Start** (run to builder): the engine's argv after the wall, its working folder, its exact environment (with the
   lane's key), its timeout, wait delay and output limit. The builder answers `started`.
5. **Output** (builder to run): stdout and stderr chunks as the process writes them, up to the output limit.
6. **Exit** (builder to run): the process's outcome, classified by the same supervisor as on `df-live-1` (§4.3).
7. **Cancel** (run to builder), at any time: the builder cancels the command. The supervisor kills its process group
   (`process_linux.go:21-30`), as a local cancel does. The builder then answers `exit` with `canceled`.
8. **Release** (run to builder): the builder kills anything left, removes the run folder, its staging and its sign-in,
   and answers `released`. Serve then removes the lease.

**Epochs fence a late builder.** Serve forwards a dispatch frame only when its `dispatch_id` and `epoch` are the run's
current lease, sent by or to that lease's builder. Anything else is answered `stale` and dropped. A builder told
`stale` kills that command and removes its folder. `abcp run` checks the epoch again on every frame it acts on. PR 3
adds a third check: before it applies a bundle under the setup lease. A builder that comes back after its dispatch went
elsewhere can change nothing.

### 3.7 The messages

**Connection** (builder and serve):

| Message | From | Fields |
|---|---|---|
| `hello` | builder | §3.4 |
| `welcome` | serve | `session_id`, `generation`, `heartbeat_seconds`, `lost_after_seconds`, `max_header_bytes`, `max_body_bytes`, `window_bytes` |
| `refused` | serve | `code`, `detail` |
| `heartbeat` | builder | `seq`, `free_slots`, `dispatches` (`[{dispatch_id, epoch, state}]`), `load1`, `mem_available_bytes`, `builds_free_bytes`, `draining` |
| `heartbeat_ack` | serve | `seq` |
| `drain` | serve | `reason`: take no new dispatch; finish or release the current ones |
| `notice` | builder | `kind` (`spot_interruption`, `rebalance`, `terminating`), `action_at`. Defined now; behaviour in PR 4 |
| `bye` | either | `reason` |

**Reservation** (`abcp run` and serve, on the local socket):

| Message | From | Fields |
|---|---|---|
| `reserve` | run | `run_id`, `owner_lease_id`, `lane`, `repository_identity_digest` |
| `reserved` | serve | `dispatch_id`, `epoch`, `instance_id`, `slot`, `abcp_sha256`, `wall` (the builder's registered wall facts) |
| `no_builder` | serve | `reason` (`off`, `lane`, `none_registered`, `all_busy`, `not_owner`, `held`: the run holds a lease already, `owner_unread`: the owner check could not read the runtime catalog or the caller's process this time), `free` |

**Dispatch** (relayed; every frame also has `dispatch_id` and `epoch`):

| Message | From | Fields |
|---|---|---|
| `dispatch` | run | `run_id`, `slot`, `run_folder`, `repository` (`branch`: the bundle's, `run_branch`: the run's own, which the rewrite guard names, `start_sha`, `history_sha256`, `user_name`, `user_email`), `review_base` (`branch`, `at`), `files` (`[{id, role, target, size, sha256}]`, roles `plan_copy`, `engine_settings`, `plan`, `capsule`, `ralphex_config`), `folders` (`[{role, target}]`, roles `sessions`, `ralphex_config`: writable, made empty), `read_paths` (`[{id, target, app}]`, each a tar stream), `sign_in` (`{kind: codex_api_key, target, auth_mode}`, made from the key alone), `ralphex` (`path`, `sha256`), `wall_file_sha256` |
| `data` | the stream's sender | `stream` (`bundle`, `file:<id>`, `read:<id>`), `offset`; body: the bytes |
| `end` | the stream's sender | `stream`, `bytes`, `sha256` |
| `credit` | the stream's receiver | `stream`, `bytes` |
| `prepared` | builder | `argv_prefix` (its wall's arguments up to `--`), `isolation` (its `Wall.Evidence`) |
| `start` | run | `command_id`, `argv`, `cwd`, `env` (kept in memory only, never logged or written), `timeout_ms`, `wait_delay_ms`, `output_limit_bytes` |
| `started` | builder | `command_id`, `pid`, `pgid`, `started_at` |
| `output` | builder | `command_id`, `stream` (`stdout`, `stderr`), `offset`; body: the bytes |
| `exit` | builder | `command_id`, `outcome`, `exit_code`, `signal`, `started_at`, `ended_at`, `stdout` and `stderr` (each `bytes`, `sha256`, `truncated`) |
| `cancel` | run | `command_id`, `reason` (`cancelled`, `interrupted`, `deadline`) |
| `failed` | builder | `stage` (`prepare`, `start`, `run`), `code`, `words` (at most 1 KiB, never a value) |
| `release` | run | none |
| `released` | builder | `removed` (true when the folder, staging and sign-in are gone) |
| `lost` | serve | `reason` (`heartbeat`, `connection`, `notice`) |
| `stale` | serve or run | `dispatch_id`, `epoch` it refused |

Times in frames (`started_at`, `ended_at`) are RFC 3339 strings, each side's own; no clock is compared across
machines, so the dispatch carries no deadline (the `start` frame's `timeout_ms` is the bound, and `abcp run` keeps its
own, §4.4).

**PR 3 adds:** `fetch` (builder: `head`, `previous`, `worktree` `{clean}`, then a `fetch-bundle` stream), `fetched`
(run: the `head` it applied), `move_ref` (run: `branch`, `sha`, for the review base), `progress` (builder: a file name
and an append, as a stream), and `sessions` (builder: the engine's session log appends). **PR 4 adds** the `notice`
behaviour (a moved `exit`), a dispatch that goes on with a run (`repository.resume_head`, `progress` files), `recovery`
and `release`'s `reason` (§13.7). It resumes no dispatch after a reconnect: every recovery dispatches afresh. **PR 5
adds** `accept` (run: `phase`, `head`) and `accept_prepared` (builder: `phase`, `checkout`, `folders`, `argv_prefix`,
`isolation`), and a `phase` on `start`, `started`, `output` and `exit`, absent for the engine's command (§15.2).

### 3.8 Limits

- Header 64 KiB, body 1 MiB, chunk 256 KiB, window 1 MiB per stream.
- At most `max_builders` + 4 connections before hello at once, each holding its slot from its handshake (10 s) until its
  hello is answered (10 s); at most 2 connections per peer address, counted before TLS (Stream B's code review).
- A connection's first frame (hello; `reserve` on the socket) has a header of at most 16 KiB and no body, both refused
  from their lengths before anything is allocated. A live builder's hello is about 5 KiB.
- serve holds each run to its credit: a run's stream past its 1 MiB window loses that run's relay only. A run that
  stops reading overflows its own connection's queue (32 MiB), never the builder's.
- A dispatch's files at most 64 (each at most 16 MiB), its read paths at most `MaxReadPaths` (16). Each read path
  holds at most 20,000 entries. A dispatch carries at most 2 GiB in all, the bundle included. Stream B's measurements
  (§10) put a dispatch well under 1 GB, so these stand. No secret travels in a dispatch.
- The Unix socket's path must fit in 107 bytes. On the live host it is about 80. Serve refuses a longer one at start.

## 4. The remote runner

### 4.1 Where it plugs in

- `Runner.SetBuilderDispatch(d BuilderDispatcher)` is set before `Run`, as `SetParallelRuns` is (`run.go:438-449`).
  `abcp run --builder-dispatch-socket <path>` sets it. Without it, nothing below happens.
- A run is **dispatchable** when it is walled, worktree-enabled and not V3. Its lane must be on the pool file's `lanes`
  list (`claude-api`, `codex-api`). Its lane's home must hold no sign-in (§4.2). Every other run (the server's sign-ins,
  account lanes, exact edits) takes a local slot only, as today. **PR 6:** an open-model run (no lane, an
  `executor.provider`) is dispatchable too, on a provider and model the pool file's `open_models` names, its key, model
  slot, preflight and fallback kept on df-live-1 and only its relay and Codex home on the builder (§16); one on its
  fallback stays local.
- The lease is itself a `run.CommandRunner`. It is used for the engine's command only. `r.processes` stays the local
  supervisor for everything else: acceptance, template checks, review checks. (PR 5: with `accept_on_builders`, the
  acceptance of a run whose engine ran on a builder goes through the same lease, §15.)
- **It never implements `RunContained`.** The cgroup handoff is only for V3 bounds (`run.go:921-935`), and V3 is never
  walled (`walled.go:179-181`). So a V3 run is never dispatched.

What a remote run does at each step, against today:

| Step | Today | Remote, PR 2 |
|---|---|---|
| slot | a local `flock` (`run.go:534`) | a local slot if one is free, else a builder lease (§6) |
| setup lease | as today | as today |
| run folder | `prepareWalledRun`, on `df-live-1` | the same, unchanged: the local folder is the mirror PR 3 fills, at the path the manifest names |
| base for the builder | none | a bundle of the run's own repository (§4.2) |
| plan copy, Ralphex settings, engine home | written locally | written locally as today; their bytes go in the dispatch |
| wall arguments and check | `walled.args`, `Wall.Check` here (`run.go:853-860`) | built and checked by the builder from its own wall file |
| branch start | `startBranch` in the product repository (`run.go:861`) | the same |
| fetch-back while running | `bringBackWhileRunning` (`run.go:916-919`) | none in PR 2 (PR 3, by bundle) |
| the command | `r.processes.Run` (`run.go:936`) | the lease's `Run` |
| final fetch-back | `bringBackFinally` (`run.go:945-947`) | none in PR 2: the run stops (§9) |
| fresh attempt (R3), resume (R6) | in the same folder | not on a builder in PR 2 (`attemptCanStartAgain` answers false for a remote run) |

### 4.2 What `prepareWalledRun` does for a remote run, and what the dispatch carries

**`prepareWalledRun` runs unchanged on `df-live-1`.** It makes the folder, the clone (checked to hold exactly the start
commit's history), the home, `/tmp` and engine home, the rewrite guard and the git identity.
- **Decision: the local folder is kept.** A paused run's `--resume` finds it. Eviction, forget, activity and the
  provider proofs all use the path the manifest names (`isolation.run_folder`). PR 3's mirror goes there. Nothing
  `df-live-1` keeps per run changes.

Then `walledRun.dispatchSpec` describes the folder, reading every file it sends with the same real-path checks as
today:

- **The base, as a git bundle.** `git bundle create - refs/heads/<start branch>`, run in the run's own repository and
  streamed. `history_sha256` is the SHA-256 of `git rev-list <start>` there.
  - **Decision: the bundle is made from the run's own repository, after the setup lease is let go.** Under the lease
    (`run.go:672-683`), `cloneRepository` made that repository from `product-repo` and checked it holds the start
    commit's history only (`walled.go:233-273`). Nothing else writes it. Packing a long history under the setup lease
    would hold up every other build's setup and fetch-back.
  - This differs in wording from §4 ("makes from `product-repo` under the setup lease") but is the same base.
- **The plan copy**, at its path in the repository (`executionPlanFor`), when the start commit does not track the plan.
- **The governed plan and the context capsule** (`args`, `walled.go:565-569`). Each is sent as a read-only file whose
  target is its own path in the profile's input folder.
- **Ralphex's settings folder** (`run.go:721`) and every file in it. The folder is a writable target at its own `/tmp`
  path. Its files are read-only targets, as `args` binds them (`walled.go:570-591`).
- **The engine home's settings:** Codex's `config.toml` as `codexConfigFor` writes it (`walled.go:474-501`), or Claude
  Code's `settings.json`.
- **The lane's key.**
  - It is in the `start` frame's environment, from the lane file (`lane.Environment`, `run.go:846-849`): memory only on
    the builder.
  - A Codex lane's `auth.json` in API-key form (`OPENAI_API_KEY`, the lane's own key, and `auth_mode`; no `tokens`) is
    named in `sign_in`, and the builder makes it from the key alone (§2). Nothing of the file travels.
  - **Decision: a builder never gets a sign-in.** A Codex `auth.json` with tokens or another key, or any Claude
    `.credentials.json`, makes the run not dispatchable, and it waits for a local slot. A sign-in's refresh token cannot
    be shared between machines (`BUILDER_POOL.md` §6, decision 1).
- **The manifest's read paths** (`isolation.read_paths`, already checked by `ValidateReadPaths`, `walled.go:186`). Each
  is sent as a tree whose target is its own path.
  - Each read path is copied as it is: folders, regular files and symbolic links (the link's text, never followed).
    Any other kind of file is refused.
  - **Decision: every read path is sent, shared root or not.** A brand changed a minute before the build must be the
    one built, and a builder's synced copy may be minutes old. A brand folder is small. So the builder's boot sync of
    the shared roots is never what a build is shown.
- **`review_base`:** for a build from a template copy, the branch and the commit `startReviewBase` points it at
  (`reviewbase.go:21-37`).
- **The git identity:** `user.name` and `user.email` as `cloneRepository` set them.

The files and the environment are read into memory and sent. **Nothing new is written on `df-live-1`'s disk.**

### 4.3 On the builder

For a `dispatch`, `abcp builder`:
1. **Checks the spec.**
   - The run folder must be `<builds_root>/<run id>` and must not exist.
   - Every target must be one of these:
     - in the run folder;
     - the governed plan or capsule path;
     - in `/tmp` (Ralphex's settings);
     - a read path under a read root of its wall file, naming the app's task ID as `ValidateReadPath` requires
       (`wall.go:280-306`).
   - The sign-in goes only to the engine home's `auth.json`. The Ralphex path and SHA-256 must be its own. The wall file
     digest must be its own.
2. **Stages the data outside the run folder,** so a build sees it only at its target:
   - the bundle and the files in `/var/lib/abcp-builder/runs/<sha256(run)>/` (0700), marked with the run;
   - the sign-in made from the key in `/run/abcp-builder/runs/<sha256(run)>/` (tmpfs, 0700, file 0600), written at
     `start`.
   - Neither folder is ever bound into a wall, and the probe checks both are hidden.
3. **Makes the folder from the bundle, as `cloneRepository` does:**
   - `git clone --no-local --no-hardlinks --no-tags --single-branch --branch <branch>` of the bundle;
   - HEAD must be `start_sha`;
   - the remote is removed, and the repository may borrow no objects;
   - the SHA-256 of `git rev-list --all` must be `history_sha256`;
   - then the git identity, the rewrite guard, the brought-back mark at the start commit, the plan copy (`O_EXCL`,
     0600), the review base (`pointRunBranch`), and `home`, `tmp` and `engine-home` (0700) with the engine's settings.
   - Git runs here only on a repository fresh from a bundle, as it does today on a fresh clone. Once the build has run
     in it, `abcp builder` runs Git there only inside an observer wall (PR 3's bundles, §5.1).
4. **Builds the wall from its own wall file:** `Home`, `Tmp` and `Chdir` in the run folder; Ralphex read-only at its
   path; then the mounts in `args`'s order (`walled.go:564-593`):
   - the plan and the capsule, read-only, from staging;
   - the read paths, read-only, from staging;
   - the sign-in, writable, from tmpfs;
   - the session folder, writable, from staging;
   - Ralphex's settings folder, writable, and its files read-only, from staging.

   A build sees every path at the same target as on `df-live-1`. Only the sources differ, and a build never sees a
   source. It runs `Wall.Check`, then answers `prepared`.
5. **On `start`,** refuses anything but the engine's command:
   - `argv[0]` must be the dispatch's Ralphex path;
   - `cwd` must be the run's repository;
   - every `PATH` folder under a `tools` root must exist here.

   It then runs the wall's arguments plus `argv` with `supervisor.Runner`. That is the same code as `df-live-1`: its
   own process group, `SIGKILL` to the group on cancel, the same timeout, wait delay and output limit, and the same
   outcome classification (`supervisor.go:98-191`).
6. **Streams output** through an optional live copy of each stream's kept bytes. **Decision: `supervisor.Command` gains
   `Live func(stream string, kept []byte)`, nil for every existing caller.** One supervisor on both machines classifies
   outcomes the same.
7. **On `release`,** or once its controller is gone (60 s): kills what is left, removes the run folder, its staging and
   its sign-in, then answers `released`.

Two slots run side by side. Each dispatch has its own folder, staging and process group.

### 4.4 The result and the evidence

- **The result.** The lease builds `supervisor.Result` from `started` and `exit`:
  - `Argv` is the builder's wall arguments plus `argv` (what ran), and `Cwd` the run's repository;
  - `PID` and `ProcessGroupID` are the builder's. Nothing reads them but the metadata.
- **The output, into the evidence sinks.** The lease keeps each stream in the same bounded buffer as the supervisor.
  At `exit` it writes each to its `EvidenceSink`, with the same name and kind, once, as `supervisor.Runner.Run` does
  (`supervisor.go:177-187`).
  - The `exit` frame's byte count and SHA-256 must match what arrived. A gap or a difference fails the command
    (`BUILDER_OUTPUT_INCOMPLETE` in the ledger) and the run fails closed.
  - R1's reading of how Ralphex ended reads that evidence (`failure_detail.go:81-111`), so it is unchanged. So are the
    human-decision check and the own-validation check.
- **The containment evidence.** A walled run has no cgroup evidence today; that is V3's. Its containment is the wall.
  - **Start evidence:** the transition to `EXECUTION_STARTING` records `isolation` (`run.go:864-868`). For a remote
    run:
    - the wall's fields are the builder's own `Wall.Evidence` (`wall.go:541-556`);
    - `walled.evidence` stays as today (run folder, read paths, engine home, sign-in, sessions);
    - **`sessions` stays the path on `df-live-1`,** which forget reads (`eviction/forget.go:701-718`) and where PR 3
      mirrors the log;
    - `repository` reads `own clone of a bundle (git clone --no-local)`;
    - `runs_on` is `{kind: "builder", instance_id, slot, dispatch_id, epoch, abcp_sha256}`.
  - **Process metadata:** `ralphex-process.json` (`run.go:980-985`) gains an optional `builder` field, with the same
    identity and each stream's byte count and SHA-256. A local run's metadata stays byte for byte as before.
- **The deadline.** `abcp run` keeps its own deadline: the timeout plus 2 minutes. If no `exit` has come by then, the
  lease reports `timed_out` and retires the epoch. If no `exit` comes within the wait delay plus 10 s after a
  `cancel`, it reports `canceled` and retires the epoch. Anything the builder sends later is `stale`.

### 4.5 What stays local and unchanged

- **The run's lifecycle stays in `abcp run` on `df-live-1`,** written as today:
  - the owner lease (`registerRuntimeOwner`, `main.go:771-832`, a PID and boot ID in local `/proc`);
  - the ledger and every transition, including the snapshot coordinator;
  - the evidence store, the runtime catalog, the cancel watcher and the action journal.
- **Admission, receipts, bindings and manifests are unchanged,** with their digests. A remote run's manifest is the
  same as a local one's.
- **So are** `startBranch`, the product repository, its slots and its setup lease, previews, hosted apps, stack and
  change jobs, and the Resumer.
- **API cancellation and SIGTERM work as today.** The run's context ends, the lease sends `cancel`, and the run's
  existing code decides the state from its own context's cause: `CANCELLED`, or R6's `RECOVERY_REQUIRED`, which a run
  on a builder reaches too since PR 4 (§13.5).

## 5. The fetch-back and the activity mirror (PR 3)

### 5.1 The branch, by bundle

- **Every 2 s** (`fetchBackInterval`, `walled.go:100`), the builder looks at the run's branch. When it has moved, the
  builder sends `fetch` with the new head, then a bundle stream `<head> ^<last applied>`.
  - **The builder makes the bundle without running Git in the build's repository outside a wall.** It fetches from the
    run's repository into a shadow repository of its own, outside the run folder. That is upload-pack, which Git makes
    safe on a repository it does not trust, as `bringBack` relies on today (`walled.go:10-11`). It then bundles from
    the shadow.
- **Also at exit,** before `exit` is sent, and before a Spot stop (PR 4).
- **`abcp run` applies it as today:**
  - under the setup lease, `git fetch <bundle> refs/heads/<branch>:refs/heads/<branch>` in `product-repo`. Without
    `+`, Git refuses anything but a fast-forward, which counts as a rewrite (`walled.go:666-677`);
  - with `transfer.fsckObjects=true` (the objects come from another machine);
  - only when the frame's epoch is the run's current one, checked under the lease.
- It then answers `fetched` with the head. The builder writes the brought-back mark, so the rewrite guard
  (`walled.go:49-66`) works there as here. `moveReviewBase` runs on `df-live-1` after each fetch, as today
  (`reviewbase.go:42-67`), and sends `move_ref` when the base moves.
- Previews of a checkpoint read the product repository, so they work unchanged.

### 5.2 The activity mirror

- **Progress.** The builder sends each `.ralphex/progress` file's new bytes as appends. `abcp run` writes them into the
  same file in the local folder's repository (`<run folder>/repo/.ralphex/progress/`). It refuses anything that is not
  an append at the current size: a shorter file, a changed byte before the end, or a new name for the same session.
  - The file is only appended in place. Its identity (device, inode, birth time, generation) is stable, so the
    collector's provider proofs anchor on `df-live-1`'s file (`progressProof`, `provider.go:364-399`), never on a
    disposable machine's.
- **The sidecar and the proofs run there unchanged.** `ralphex --serve --watch <run repository>` in an observer wall
  over the local folder (`provider.go:147-160`), with the port proof through `/proc` and the provider proofs. The mirror
  lags the builder by about 2 s.
- **Session logs.** The engine's session folder is mirrored the same way into `<the meter's folder>/runs/<run>/` on
  `df-live-1`, the path the start evidence names. The meter and forget read it there.

### 5.3 The activity's Git reads (§2, point 4)

- **Proposed: the builder reports the worktree's state with each `fetch`.** It runs `resolveWorktree`'s and
  `checkpointClean`'s own checks (`binding.go:368-467`) inside an observer wall on the builder, and sends `{path,
  branch, head, clean}`.
- `abcp run` writes the report into the local folder (`<run folder>/abcp-builder-worktree.json`, 0600).
- For a run with that file, the collector takes the worktree, HEAD and clean state from it. It runs its ancestry
  checks on the product repository, where the branch is brought back (`binding.go:491-495`, as today for a walled
  run).
- **Rejected: a worktree ABCP checks out itself in the mirror.** It would always be clean, so it would offer a
  checkpoint the build's own worktree never had.
- This changes the collector's code. §4's claim that its Git reads stay "exactly today's" does not hold for these
  reads. The sidecar's and the proofs' reads do stay as they are.

### 5.4 What is PR 2 and what is PR 3

| Part | PR |
|---|---|
| the frames, streams, credits and epochs that carry bundles and appends | 2 (the codec is the same) |
| the base bundle to the builder | 2 |
| fetch-back bundles every 2 s and at exit, applied under the setup lease | 3 |
| the brought-back mark and `move_ref` on the builder | 3 |
| the progress mirror and its append-only receiver | 3 |
| the session log mirror | 3 |
| the worktree report and the collector reading it | 3 |
| R3's fresh attempt on a builder (the worktree's removal through the same dispatch, then a second `start`) | 3 |
| `"dispatch": true` accepted in the pool file | 3 |

## 6. Admission and slots

### 6.1 Which slot a build takes

- In `acquireLease` (`run.go:522-547`), a dispatchable run looks for both slots in the same loop every 250 ms, as
  `acquireExecutionSlots` does:
  1. one free local slot (`tryLock` on each slot file, as today);
  2. if there is none, `reserve` on the local socket. Serve answers at once.
- **A local slot first, when one is free.** That keeps today's behaviour at low load, and costs no machine time. A
  non-dispatchable run only ever waits for a local slot.
- **Serve fills the busiest builder that still has a free slot,** oldest registration first.
  - **Decision: pack, don't spread.** Stream B's scale-in removes a builder idle for 10 minutes (`BUILDER_POOL.md`
    §5). Spreading would keep every builder half-busy.
- **Serve checks the caller:**
  - its uid (`SO_PEERCRED`) must be serve's own;
  - its PID must be the process the run's active owner lease names (`InstallOwnerLease` with
    `CaptureProcessIdentity`, `main.go:823-827`), and `owner_lease_id` that lease's.
  - Only the process that owns run X can take a builder slot for run X.
- No queue order is promised, as for local slots today.

### 6.2 Builder slots are leases with epochs, not flocks

- **The folder:** `<service root>/builders/` (0700), made only when the pool file is loaded. It holds:
  - `generation` (0600): `{generation, started_at}`. Serve reads it at start, writes `generation + 1`, syncs the file
    and the folder, and only then listens;
  - `leases/<sha256(run)>.json` (0600, `BuilderSlotLeaseV1`): `run_id`, `owner_lease_id`, `instance_id`, `slot`,
    `dispatch_id`, `epoch`, `state` (`reserved`, `dispatched`, `releasing`) and `at`. It is written whole (temp file,
    sync, rename, folder sync) before `reserved` is answered, and removed after `released`.
- **Epoch** = `generation × 2^32 + n`, where `n` counts dispatches since this start. Every epoch is higher than any
  before, across restarts, with one sync per start instead of one per dispatch.
- **Decision: leases, not flocks.**
  - A flock is held by a local file descriptor and goes when that process dies. A builder slot's life is tied to a
    remote machine's heartbeats and to the run's owner.
  - An epoch is what lets a late builder be refused.
  - The files let the next serve see which dispatches existed (PR 4's resume reads none: it dispatches afresh).
- **A lease is freed** when:
  - the run sends `release` and the builder answers `released`;
  - the run's socket closes (its `abcp run` ended): serve sends `cancel` and `release` itself;
  - its builder is lost. PR 2 then frees it at once, since the run fails. **As built in PR 4, serve still frees it at
    once:** the run decides at once too, and asks again for a slot (§13.2).
- **Relocation:** `builders/` holds no device or inode anchor. `relocate-manifest` lists it as a top-level entry and
  walks only the anchored ones (`relocation/scan_linux.go:27-31`, `232-258`). `relocate` checks it is still there after
  the copy (`relocate_linux.go:814-830`), as for any other entry the anchors don't cover. Its leases are void after a
  move, since the next start raises the generation. Serve removes a stale socket file at start.
- **At start, serve moves the previous start's lease files aside into `builders/leases.previous/`** (logged as
  `stale_leases=N kept in builders/leases.previous`), replacing the set an older start left there: the new generation
  fences them, and nothing resumes them (PR 4 dispatches every run afresh, §13.5).

### 6.3 `GET /v1/capacity` (#216, merged at `1059ae3`)

- #216 as merged (`internal/capacity`, `serviceapi/capacity.go`) answers `slots` as `{local, builders}`, and per
  repository numbers keyed by the repository identity digest. It counts a run as `running` when its process holds a
  slot `flock`, read from the lock table (`run.RunSlotDirectory`, `run.RunSlotPaths`), and reads owners through
  `runtimecatalog.Catalog.OwnerLeases`. A remote run's `abcp run` holds no flock, so #216 would count it as
  `waiting_for_slot` while it sets up and as nothing once it implements.
- **PR 2 leaves `GET /v1/capacity` exactly as #216 has it, and `slots.builders` stays 0:** nothing dispatches live
  (`"dispatch": true` is refused).
- **From PR 3**, the count also reads the builder leases and the registry (`builderpool.Server.Builders` already
  answers each builder's slots and used slots):
  - `slots.builders`: the slots of builders registered and not draining;
  - a new `builders` object: `registered`, `draining`, `slots`, `running` (leases held), `free`;
  - `running` in the totals adds the leases held;
  - a live run holding a lease is never `waiting_for_slot`;
  - each repository gains `running_on_builders`, counted from the lease's run's `repository_identity_digest`.
- **Decision: a repository's own `slots` and `running` stay local.** #216 keeps the invariant that running plus free
  slots equals the slots, in all and for each repository. Builder slots belong to no repository.
- **The product's line** is then the product repository's free local slots plus `builders.free`. A builder still
  starting is AWS's to know, so Repo C adds it from the Auto Scaling group.

## 7. A lost builder, Spot's notice, a restart, a paused run (PR 4)

In PR 2 each of these ends the run. `builder_lost` fails it, and the builder's folder goes. PR 4 makes them recover
(as built: §13):

- **A lost builder** (no frame for 30 s, a closed connection, or serve's `lost` to the run): the run records the
  interruption as R6 records one, `IMPLEMENTING` to `RECOVERY_REQUIRED` with `interruption: BUILDER_LOST` (an upper-case
  code, as R6's `SIGTERM` and `OWNER_GONE`; source `builder-recovery`). It then starts the attempt again in the same
  `abcp run`, on another builder or a local slot, from the last fetched-back commit and the mirrored progress. Its
  second loss fails it as `builder_lost`. It loses at most the current step's uncommitted edits. A run whose profile
  allows no fresh attempt (R3's `fresh_attempts`, which every live template has) fails at its first loss, as before.
- **Spot's 2-minute notice, or the termination hook's:** Stream B's root helper writes `/run/abcp-builder/notice.json`,
  and `abcp builder` sends `notice`. Serve drains that builder. The builder stops Ralphex as a cancel does, then sends
  its last bundle and the progress, at most 90 s and at least 30 s before `action_at`, and its `exit` says it moved.
  The run goes on as for a loss (`interruption: BUILDER_DRAINING`), with nothing lost, and the move is never counted as
  a loss. `rebalance` stays a word in the log.
- **A restart of `df-live-1`'s ABCP:**
  - **the `abcp` handover is Stream A's script work, not PR 2's code:** devagent writes the new binary's path to
    `$R/builder-pack/abcp-binary`, and the packer writes `/var/lib/df-builder-sync/abcp.sha256` and packs it. Until it
    has, serve refuses builders as `sync_manifest_unavailable`; after, a builder with the old `abcp` is refused
    `abcp_mismatch`, exits 3, re-syncs and comes back;
  - `abcp run` gets `SIGTERM` and stops at `RECOVERY_REQUIRED` (R6), a remote run as a local one;
  - builders lose the connection and at once stop their commands and remove their folders (PR 3 already did; after
    60 s without an ack when the connection stays open);
  - the new serve's generation fences every old dispatch;
  - the resume dispatches afresh;
  - an `abcp run` that outlives serve's stop sees its relay end, and recovers as for a loss (`BUILDER_RESTART`, counted).
- **A run paused for a person** (`HUMAN_DECISION_REQUIRED`) gives its builder back once its branch and progress are
  mirrored. Its `--resume` dispatches it again, by the same rules as its first slot: a bundle of the run's branch from
  `product-repo`, with the mirrored progress sent back so Ralphex picks up its plan where it was, and a plan copy of its
  own (`-resume-<n>`). A paused run never holds a machine.
- **A builder that comes back late,** after its dispatch went elsewhere: refused by epoch (§3.6), told `stale`, and its
  folder removed.
- **Not in PR 4:** the signed instance identity document in `hello` (§3.3), which waits for Stream B's agreement.

## 8. The setting that keeps it all off

- **`abcp serve --builder-pool-file <protected file>`** (0600, the controller's user, strict JSON, `BuilderPoolFileV1`):

```json
{"schema_version": 1,
 "listen": "10.40.0.X:18890",
 "allowed_peers": ["10.40.0.0/24", "10.40.1.0/24"],
 "tls_key_file": "$R/abcp-config/builder-pool/server.key",
 "credential_files": ["$R/abcp-config/builder-pool/pool.credential"],
 "sync_manifest_file": "/var/lib/df-builder-sync/manifest.json",
 "max_builders": 20,
 "slots_per_builder": 2,
 "lanes": ["claude-api", "codex-api"],
 "dispatch": false}
```

- `$R` is the runtime root written out (`/home/devagent/local-integration/repo-c-abcp/runtime`): every path is absolute
  and clean. `10.40.0.X` is `df-live-1`'s private address. The file itself is 0600, devagent's.
- `server.key`: Ed25519, PKCS#8 PEM, devagent 0600. `pool.credential`: 64 hex characters, no newline (one trailing
  newline is also accepted), devagent 0600; a second file may follow during a rotation.
- `sync_manifest_file` may be left out: that path is its default.
- **serve logs `key_sha256=<64 hex>` at start**, in `abcp builder pool ready=true listen=… key_sha256=… max_builders=…
  dispatch=false generation=…`. It is the SHA-256 of the key's SubjectPublicKeyInfo DER, the same as
  `openssl pkey -in server.key -pubout -outform DER | sha256sum`, and is the launch template's `--server-key-sha256`.

- `listen` must be a private (RFC 1918) or loopback address and a port. Never a wildcard or a public address. The tests
  use loopback.
- `tls_key_file` is serve's Ed25519 key, `abcp-config/builder-pool/server.key` (PKCS#8 PEM, 0600, devagent), made by
  Stream B, whose pin goes in the launch template. `credential_files` are serve's copies of the pool credential in
  `abcp-config` (0600, devagent). `sync_manifest_file` is the packer's manifest (§3.4), that path when not given.
- `lanes` must be API-key engine lanes that a profile names, and never account lanes.
- **PR 6:** `"open_models": ["deepseek/deepseek-flash"]` (optional, empty by default): the open-model engines whose runs
  may go to a builder, each `<provider id>/<model name>` once, at most 64. With it empty, no open-model run reserves (§16).
- **PR 2 refused `"dispatch": true`;** PR 3 accepts it, with `dispatch_tasks` and `dispatch_accounts` to limit it
  (§12.1). PR 5 adds `"accept_on_builders"` (only with dispatch; false by default): a run whose engine ran on a
  builder is accepted on it (§15).
- **Without the flag, nothing changes:**
  - no listener and no socket;
  - no `builders/` folder in the service root;
  - `abcp run` launched with exactly today's arguments (`runArgs`, `controller.go:197-205`, adds
    `--builder-dispatch-socket` only with `"dispatch": true`);
  - `GET /v1/capacity` as #216 answers it.
- **With the file and `"dispatch": false`** (what PR 2 can put live), builders connect and register, and nothing is
  dispatched. Stream B can then prove the image, the boot sync, the credential and the wall's digest against
  `df-live-1` before PR 3.
- **A file that does not load or check** logs `abcp builder pool ready=false reason=…`. Serve then runs as without it,
  as a refused wall file leaves the service up (`main.go:961-970`). Builds are never stopped for the pool's sake.
- **Start line:** `abcp builder pool ready=true listen=10.0.1.23:18890 key_sha256=<64 hex> max_builders=20
  dispatch=false`.
- **Changing the file takes an ABCP restart,** as the wall file does.

## 9. PR 2's exact scope

### 9.1 In PR 2

- **`internal/builderproto`:** the frames, the strict headers, the messages of §3.7, the limits, the streams, credits
  and epochs.
- **`internal/builderpool`** (serve's side):
  - the pool file;
  - the TLS listener with the pinned key, the peer check, registration and its comparisons;
  - the registry and heartbeats;
  - the generation, epochs and lease files;
  - the local socket, with its peer and owner check, and the relay with its epoch checks.
- **`internal/builder`** (`abcp builder`):
  - the start checks of §3.4;
  - connect, register, heartbeats, the 60 s watchdog and reconnects;
  - dispatches: staging, the clone from a bundle, the wall from its own file, `Wall.Check`, the engine's command with
    `supervisor.Runner`, output, exit, cancel and release.
- **`internal/run`:**
  - `SetBuilderDispatch` and the dispatchable test;
  - the local-or-builder choice in `acquireLease`;
  - `walledRun.dispatchSpec`;
  - the lease as a `CommandRunner`, with the remote start evidence and the process metadata's `builder` field;
  - **the PR 2 stop:** after the engine's command, a remote run brings nothing back, so `abcp run` fails it with a
    fixed reason, `builder_bring_back_unavailable` (in the ledger `BUILDER_BRING_BACK_UNAVAILABLE`: the timeline reads
    only upper-case codes), and never starts acceptance. PR 3 removes the stop.
- **`internal/supervisor`:** the optional `Live` copy (§4.3), and an optional `Started` hook for the `started` frame's
  PID, process group and start.
- **`cmd/abcp`:** `serve --builder-pool-file`, `run --builder-dispatch-socket`, and `builder`:

```text
/usr/local/bin/abcp builder --controller 10.40.0.X:18890 --server-key-sha256 <hex> [--server-key-sha256 <hex>]
  --ralphex /home/devagent/ralphex-behavior-lab/tools/ralphex/.bin/ralphex-v1.7.0-abcp2
```

  Every other flag defaults to what Stream B's boot sync writes:

  | Flag | Default | What |
  |---|---|---|
  | `--credential-file` | `/run/abcp-builder/pool.credential` | 0400, the builder's user (devagent) |
  | `--instance-file` | `/run/abcp-builder/instance.json` | `{instance_id, private_ip, market}` (`schema_version` optional) |
  | `--wall-file` | `/var/lib/abcp-builder/build-wall.json` | `df-live-1`'s bytes, 0600 |
  | `--sync-manifest-file` | `<state-dir>/manifest.json` = `/var/lib/abcp-builder/manifest.json` | the manifest it extracted by |
  | `--slots` | 2 | 1 to 8, at most `slots_per_builder` |
  | `--runtime-dir` | `/run/abcp-builder` | tmpfs (checked), 0700 |
  | `--state-dir` | `/var/lib/abcp-builder` | 0700: staging under `runs/` |
  | `--state-file` | `<runtime-dir>/state.json` = `/run/abcp-builder/state.json` | for root's helper |
  | `--notice-file` | `<runtime-dir>/notice.json` = `/run/abcp-builder/notice.json` | from root's helper |

  Exit codes (§3.3): 0 stopped by a signal, 1 refused at start, 2 usage, 3 refused for what a re-sync from `df-live-1`
  fixes (`abcp_mismatch` above all), 4 refused for what only a new image fixes.

### 9.2 Not yet

- **Bringing anything back** (PR 3): the branch, the progress, checkpoints, previews during a build, the session log.
  In PR 2 a remote run's session log goes with the builder's folder.
- **Recovering** (PR 4): R3's fresh attempt and R6's resume on a builder, dispatching again after a loss, Spot's
  notice, a paused run giving its builder back.
- **Acceptance on builders** (PR 5).
- **Live:** `slots.builders` stays 0, and `"dispatch": true` is refused.

### 9.3 Tests

- **`internal/builderproto`:**
  - round trips of every message;
  - refused: an oversized header or body, an unknown or duplicate field, an unknown type, a cut frame, a body on a
    control frame;
  - a sender stops at its window until `credit`;
  - a fuzz test of the frame reader.
- **`internal/builderpool`, registration:**
  - the right `hello` is welcomed;
  - each row of §3.3's table is refused with its code, and the log holds no credential;
  - a builder pinned to another key refuses serve (a test server with another key), and one with two pins accepts
    either;
  - a builder with no frame for 30 s is lost (shortened in tests), and its dispatches get `lost`.
- **`internal/builderpool`, leases:**
  - the generation goes up at each start, and epochs rise across a restart;
  - the lease file is written before `reserved`;
  - pack, not spread; `no_builder` when all are busy;
  - `release` frees the slot, and a closed run socket cancels and releases;
  - refused: another uid, a PID that is not the run's owner, a lane not pooled.
- **`internal/builderpool`, fencing:** in both directions, a frame with an old epoch, or for another run's dispatch, is
  answered `stale` and dropped. `abcp run` refuses it as well.
- **`internal/builder`:**
  - the folder from a bundle: HEAD, the history's digest, no remote, the guard, the mark, the plan copy and the review
    base;
  - the lane's key only under the runtime folder, in the sign-in made from it (the test searches the builds root and
    the staging for the key's bytes);
  - read paths copied with links as links, and a device or a FIFO refused;
  - refused: an existing run folder, a target outside §4.3's places, a read path naming another app, a size or digest
    that does not match, a Ralphex binary or a `PATH` folder it lacks, an `argv[0]` that is not Ralphex;
  - `Wall.Check` failing answers `failed` at `prepare`;
  - `release`, and the watchdog without acks, remove everything;
  - a restart removes marked folders and refuses an unmarked entry; a canary existing is reported.
- **A test builder inside the same test process** (the in-process half):
  - it runs `internal/builder` behind a pipe;
  - its folder-making and wall are a test double rooted in a temporary folder, since one process cannot have two
    builds roots at the same path;
  - it covers the runner's whole path through the protocol, with the existing fake Ralphex (`run_test.go`):
    - the output in the sinks byte for byte;
    - `Result` and the process metadata's `builder`;
    - the start evidence, with the builder's wall and the local `sessions` path;
    - then `FAILED` with `builder_bring_back_unavailable`;
  - API cancel ends `CANCELLED`; `SIGTERM` ends `CANCELLED` (no resume on a builder in PR 2);
  - the timeout gives `timed_out`, and the output limit gives `output_limit_exceeded` with truncation;
  - a cut connection gives `FAILED` with `builder_lost`;
  - with a free local slot, the run runs locally and never reserves;
  - a sign-in, account-lane or open-model run never reserves (PR 6: an open-model run reserves when the pool file's
    `open_models` names its provider and model, §16.6).
- **A two-process test on one machine:**
  - the real `abcp builder` binary as the second process, against the test's listener over real TLS on 127.0.0.1, with
    a real credential file, a real wall file and bubblewrap;
  - the builder's process runs in a mount namespace of its own: `bwrap --dev-bind / /` with its own builds root,
    runtime folder and state folder. The same path is then two folders, as on two machines, and the builder starts its
    walls inside;
  - it registers, and a copy of the wall file with one more byte is refused and exits 3;
  - one dispatch end to end, with the canary script of
    `TestTheWallShowsABuildItsOwnFolderAndNoOtherBuildSecretRepositoryOrSocket` (`wall_linux_test.go:173`) run as the
    engine: its report on the builder matches its report in a local wall, line for line;
  - a cancel, then `kill -9` of the builder: the run sees `builder_lost` within the shortened timeout, and the builder,
    started again, removes its folder;
  - **as built:** a wall starts inside that namespace; when the test runs as root (as in this PR's sandbox) the builder
    runs as uid 1000 too, since `abcp builder` refuses root. The canary script reports by label only, so the two walls'
    reports compare line for line. The wall file with one more byte is the `cmd/abcp` test's (exit 3).
- **`cmd/abcp`:**
  - `abcp serve` with a pool file and `"dispatch": false` listens and logs a real builder's registration;
  - without the file, no port is bound, no `builders/` folder exists, and `runArgs` is unchanged;
  - `"dispatch": true` is refused in PR 2 (the pool file does not load);
  - `abcp builder`'s exit codes.
- **Every existing test** of `internal/run`, `internal/supervisor`, `internal/runadmission` and `cmd/abcp` passes
  unchanged, and the wall tests do not skip on the host (`deploy/build-wall/README.md`, step 1).

## 10. Risks and questions, settled with Stream B (2026-11-29)

Stream B agreed the plan's shape: serve relays, only the engine's command is remote, leases with epochs, pack rather
than spread, `"dispatch": false` live first. Its answers and the facts it measured on `df-live-1`:

1. **Does the progress sidecar need the working tree?** Still PR 3's spike, against a mirror of the progress files and
   the brought-back commits (§5.3). The sidecar's `ralphex --serve` stays on `df-live-1`. *Open for PR 3, not PR 2.*
2. **Services beside the wall. Settled:** loopback on `df-live-1` has only the product's own listeners (web, Redis, the
   front door's inner ports, otel, ABCP), so no database a build's checks lean on. A builder needs none.
3. **The instance role and the metadata service. Settled:** IMDS is root-only on `df-live-1` for every uid
   (`! --uid-owner 0`), and builders get the same rule. The pool credential is a Secrets Manager secret the builder role
   may read; root reads it at boot into a 0400 file (§3.3). A signed identity document check comes in PR 4: instance ID,
   private IP, account, region and image ID; the base64 `signature` form verifies with `crypto/rsa`.
4. **The kits' sync at boot. Settled:** libraries 3.0 GB in about 207k entries, tools 3.2 GB, shared roots 0.17 GB,
   synced from S3 in 1–3 minutes, by a root packer on `df-live-1` that writes one zstd tar per folder with a manifest.
   Freshness is the manifest's fingerprints (§3.4), not a re-hash.
5. **Bundle sizes. Settled:** bundles are tiny: `product-repo`'s newest run branches 0–1.4 MB in at most 0.1 s,
   `development-repo` 1.8 MB. No base cache is needed.
6. **Read paths' sizes. Settled:** versions at most 170 MB and 3412 entries; requirements at most 271 MB and 8845
   entries. A dispatch is well under 1 GB, so the limits of 2 GiB and 20,000 entries stand.
7. **`templates-mirror.git`. Settled:** live has it among the canaries; `templates`, `library` and `brands` are shared
   read roots; the libraries are the kits (§2, point 6). The repository's template is aligned in PR 2.
8. **Tools and `abcp` drift. Settled:** the packer packs the tools, the libraries, Ralphex (one shared binary,
   `/home/devagent/ralphex-behavior-lab/tools/ralphex/.bin/ralphex-v1.7.0-abcp2`, at that same path) and serve's
   running `abcp`. A builder whose `abcp` differs is refused `abcp_mismatch` and exits 3; Stream B's unit re-syncs and
   restarts it. The restart handover is Stream A's script work (§7).
9. **`df-live-1`'s own load. Settled for now:** 0.3–0.5 on 8 vCPU, 27.5 GiB free. PR 3's two-machine test measures the
   relay and the fetch-backs again.
10. **People's files on builders.** Encrypted EBS, deleted on termination; the tmpfs sign-in goes with a reboot (Stream
    B).
11. **`df-live-1`'s security group** opens 18890 to the pool's security group only. `allowed_peers` checks it again,
    and serve refuses its own addresses (§3.3).
12. **A codex-api `auth.json` in API-key form. Settled:** `~/.codex/lanes/codex-api/auth.json` has only
    `OPENAI_API_KEY` and `auth_mode`, no tokens, so the builder makes that file from the key alone (§2, §4.2).
13. **bubblewrap** is held at `0.9.0-1ubuntu0.3` on both sides; `bwrap_mismatch` stays as planned.

## 11. Code (PR 2)

What is built, all behind `abcp serve --builder-pool-file` (off by default; without it there is no listener, no socket,
no `builders/` folder and no log line, and `abcp run` is launched with exactly today's arguments):

- `internal/builderproto`: frames, strict headers, every message of §3.7, credit windows, streams with their end's
  count and digest, tar trees (links as links, any other kind refused), the sync manifest reader, and the transport
  behind two seams (`Dialer`, and a `net.Listener` whose connections are checked and handshaken): TLS 1.3, ALPN
  `abcp-builder/1`, serve's Ed25519 key pinned.
- `internal/builderpool`: the pool file, the listener (peer and own-address check before TLS), registration with §3.4's
  comparisons and the packer's manifest, the registry and heartbeats, the generation, epochs and lease files, the local
  socket (`SO_PEERCRED` and the run's active owner lease), the relay with its epoch checks in both directions, and
  abcp run's client of the socket.
- `internal/builder` (`abcp builder`): the start checks, hello, heartbeats, the 60 s watchdog and reconnects, the state
  and notice files, a dispatch's staging, the folder from the bundle (`run.MakeBuilderFolder`, the same checks as
  `cloneRepository`), the wall from its own file and `Wall.Check`, the engine's command with `supervisor.Runner`, its
  output, exit, cancel and release.
- `internal/run`: `SetBuilderDispatch`, the dispatchable test, the local-or-builder choice, `walledRun.dispatchSpec`,
  the lease as the engine's runner, the remote start evidence and the metadata's `builder`, and the PR 2 stop.
- `cmd/abcp`: `serve --builder-pool-file`, `run --builder-dispatch-socket`, `builder`.

Decisions the code took where the plan was silent or wrong (recorded above):
- The plan copy is a `files` entry of role `plan_copy`; Ralphex's settings folder and the session folder are `folders`;
  no `secrets` stream exists, since the only sign-in a builder gets is made from the key alone (`sign_in`).
- The dispatch carries no `deadline` (no clock compared across machines); `repository` gains `run_branch`.
- Frame times are RFC 3339 strings (`strictjson` reads a time as an object).
- The ledger's reasons are upper-case codes (`BUILDER_BRING_BACK_UNAVAILABLE`, `BUILDER_LOST`,
  `BUILDER_OUTPUT_INCOMPLETE`, `BUILDER_PREPARE_FAILED`); the words go in the failure-reason evidence.
- A run holding a lease that asks again gets `no_builder` `held`; a release before anything reached the builder frees
  the slot at once; the run may send `stale`, which serve records and drops.
- A connection lost ends every dispatch on the builder at once (PR 2 resumes nothing); the 60 s watchdog covers a
  connection that stays open without acks.
- `"dispatch": true` makes the pool file not load (`ready=false`), as any other file that does not check, rather than a
  usage error.
- Exit code 4 is new: refused for what only a new image fixes; 3 is what a re-sync fixes.

Stream B's code review at `cce5364` (one serious finding, two moderate, five minor), each fixed in its own commit with
a test that reproduced it first:
1. Connections before hello were unlimited and cost memory before authentication: a connection now holds its pending
   slot until its hello is answered, a peer holds at most 2 connections, and the first frame is read with a 16 KiB cap
   and no body, refused before allocation (4 KiB, as proposed, would refuse a live hello of about 5 KiB).
2. A dispatch the builder refused or dropped kept its slot: serve frees a current lease on a stale from its own builder,
   and the builder answers `released` to a release of a dispatch it does not hold.
3. A release during prepare left an unmarked folder and the builder then would not start: `remove` waits for prepare,
   no folder is made after the dispatch's context ended, and the marker goes only with the folder.
4. A temporary accept error ended the listener with no log: retried with backoff, logged once a minute.
5. The runtime folder is checked to be tmpfs.
6. serve's own addresses are read again every 30 s.
7. The relay holds each run to its credit; a run past it loses only its own relay.
8. A notice's kind is checked and logged quoted.

Stream B's re-check at `8dd3d94`: the live manifest's `wall` file role is read (it refused every builder), with the wall
file checked against `wall_file_sha256`, and the manifest is read once through `O_NOFOLLOW` within its limit; a release
of a dropped dispatch says `removed: false` while its run's folder is still there; the relay counts credit only on the
dispatch's declared streams, with a total per lease (half the builder's queue shared by its slots); the previous start's
leases are kept aside.

## 12. PR 3 as built

What PR 3's code does, and what it decided where the plan above was silent or wrong. Everything stays behind the pool
file: without it, nothing changes; with `"dispatch": false`, nothing is dispatched (PR 2's live state).

### 12.1 Dispatch and who may go to a builder

- **`"dispatch": true` loads.** serve then gives every run it launches `--builder-dispatch-socket` (`runArgs`).
- **Two lists limit it, read only at serve's start:** a change to the pool file, a new task among them, takes an ABCP
  restart, as the wall file does (§8). No reload.
  - `dispatch_tasks`: product task IDs, lowercase UUIDs, each once, at most 64.
  - `dispatch_accounts`: delegated actors' subject IDs (the principal grammar), each once, at most 64.
  - A run may go when both are empty, or its product task is in `dispatch_tasks`, or its delegated actor is in
    `dispatch_accounts`. Refused, serve answers `no_builder` `task` (it limits by tasks and the run has one, or by tasks
    only) or `account`, and logs `reason=task|account`. The ready line names `dispatch_accounts=N dispatch_tasks=N`.
- **What ABCP knows of whom a run is for (for Repo C):** abcp run reads both from its governed plan's header, the lines
  admission writes (`runadmission.admissionPlan`), ``- Product task ID: `<id>` `` and
  ``- Delegated actor: `<id>` (`<type>`) ``, before `### Task 1` (`builderproto.ParseAdmissionPlan`). The plan is pinned by the manifest's
  digest. When the manifest's `isolation.product_task_id` is set and differs, the run names no task. reserve carries
  them as `product_task_id` and `account`.
  - **The delegated actor does not name the person:** 654 of 676 live product admissions say `operator-p1`
    (`operator`), since Repo C submits every customer build with its operator credential. So the go-live limit is
    `dispatch_tasks` (QA's own task); `dispatch_accounts` serves direct admissions (a proof's own actor). A development
    run has no product task and matches through `dispatch_accounts` only.
- **A refusal for the run's whole life** (`off`, `lane`, `account`, `task`, `not_owner`, `held`:
  `builderproto.PermanentNoBuilder`) makes abcp run wait for a local slot only and ask serve no more. `all_busy` and
  `none_registered` keep the 250 ms poll and are no longer logged at every ask (four lines a second per waiting run).
- **`not_owner` only from a catalog that read** (2026-11-30, the pool's first scaling test): serve's owner check reads
  the runtime catalog under its lock (2 s timeout) at each ask, and five runs starting at once made one read fail; that
  error was answered `not_owner`, so a run waiting for a builder went local for good and the builder that scaled out for
  it sat idle. A catalog or a caller's process that does not read is now `owner_unread`, asked again:
  - logged with its error once a minute at most while it lasts (`abcp builder pool owner unread run=…: …`);
  - **never counted as waiting for a builder.** One that lasted (a damaged record, a permission changed) would otherwise
    hold `BuildsWaitingForBuilder` up, so the groups would grow to their maximums with builders no run could take, and
    scale-in would never fire. A transient one costs at most one poll: the next ask answers `all_busy` or
    `none_registered`, which counts (Stream B's review);
  - **checked against the catalog at most every 30 s** (`OwnerCheckEvery`): a check that passed holds for the same run,
    lease and caller PID while that process's identity (PID, start, boot, read from `/proc` with no lock) is unchanged,
    so a waiting run no longer takes the catalog's lock four times a second. A lease that ends within those 30 s does not ride the
    cache: a takeover is refused while the old owner lives (`resume_interrupted.go`, "the run's owner is still running"),
    a run closes its own lease only as it ends and asks no more, and once the old process is gone its identity no longer
    reads, so the full check runs again. Dispatch's epoch still fences a builder that comes back late.
- **The owner lease is always active before a run's first ask:** `abcp run` registers its owner in the runtime catalog
  before it makes its builder client (`cmd/abcp/main.go`, `registerRuntimeOwner`, then `builderpool.NewClient` with the
  lease's ID), and the runner asks only once it runs. A catalog that reads and holds no matching active lease is a real
  `not_owner`.
- **`"prefer_builder": true`** (only with dispatch; default false; for the go-live, since df-live-1's local slots are
  mostly free and §6.1's local-first would keep a listed proof build local): serve gives `--builder-prefer` at launch
  only to a new run its pool takes (`BuilderCandidateOf` and the lists), which then asks for a builder slot before a
  local one, and with none free (none registered, all busy or draining) takes a local slot in the same 250 ms pass,
  never waiting longer than before. Every other run stays local first. serve logs each preferring run's choice once,
  `builder preferred: reserved` or `builder preferred: none free, local`, and its ready line names `prefer_builder=`.
- **A builder that refuses the dispatch as draining or busy** (its notice came between the reservation and the
  dispatch) sends the run back to waiting for a slot, local or another builder, in the same loop; it never fails the run
  (Stream B's review).
- **serve starts what launches runs (R7's queue, R6's resumer) only after the pool**, so a run launched at a restart is
  given the dispatch socket too (Stream B's review).
- **Not dispatched, as before:** resumed runs, account lanes, exact edits, V3 (§4.1). Open models were not either, until
  PR 6 (§16): now an open-model run goes when `open_models` names its provider and model (resumed runs since PR 4,
  §13.3).
- **One rule for all three uses** (from PR 3's review): `run.BuilderCandidateOf(manifest, capsule policy, plan)` decides
  whether a fresh walled run could go to a builder and answers its lane (or, since PR 6, its open-model provider and
  model), sign-in, actor and task (the task cleared when the manifest's isolation names another). abcp run's dispatch and the task it reserves with use it, and so does serve's
  capacity read, from the admitted files (`runadmission.RunDispatchFacts`), so `waiting_for_builder` never counts a run
  abcp run would keep local.

### 12.2 The messages PR 3 adds (§3.7)

| Message | From | Fields |
|---|---|---|
| `fetch` | builder | `seq` (1, 2, ...), `head`, `previous` (the last head applied), `bundle` (a stream `fetch:<seq>` follows), `worktree` (the report) |
| `fetched` | run | `seq`, `head` (the branch in the product repository after it), `refused` (`non_fast_forward`, `stale`, `bundle`, `previous`, `unavailable`, or none) |
| `move_ref` | run | `branch` (the dispatch's review base only), `sha` |
| `append` | builder | `kind` (`progress`, `sessions`), `name`, `offset`, `size` (the file's on the builder), `prefix_sha256`; body: the bytes |
| `attempt` | run | `attempt`, `files` (roles `plan_copy`, `ralphex_config`), `folders` (`ralphex_config`); streams `file:<id>` follow |

Stream B's review added: `leases` (serve, at once on every reservation and release and after welcome: `count`, the
slots serve holds leases on there); `hello`'s `draining`; `reserved`'s `bring_back_budget_bytes`.

`exit` gains `head`: the run's branch on the builder, read afresh at exit whatever the last fetch did (from PR 3's
review: the last look's head could be what was applied while the build had committed again); when it cannot be read,
`builderproto.UnreadHead` (40 zeros), which never came back, so the run stops `BUILDER_BRING_BACK_UNAVAILABLE`. `reserved` gains
`lease_window_bytes` (below); `reserve` gains `account` and `product_task_id`. A fetch whose `head` is its `previous`
carries only the report. One fetch is in flight at a time. Both ends are the same binary, so the strict headers' new
fields need no version.

### 12.3 On the builder (`internal/builder/bringback.go`)

- **The shadow repository** is `<staging>/shadow.git` (bare), outside the run folder, made at prepare and seeded from the
  base bundle, so the start commit is there for the first bundle to build on. Each pass: `ls-remote` and `fetch
  +refs/heads/<run branch>` from `<run folder>/repo/.git` (upload-pack, after checking it is a real folder), then
  `git bundle create <ref> ^<last applied>` from the shadow. A branch moved back onto what was applied (its head an
  ancestor of it) carries no bundle: abcp run counts it a rewrite. A bundle that cannot be made is tried again at the
  next pass, under the same sequence number: a fetch takes its number only once its bundle is made (from PR 3's review:
  a skipped number made the client refuse the next fetch, and the run failed `BUILDER_LOST`). A fetch already refused is
  not sent again for the same head.
- **Passes:** every `FetchEvery` (2 s) while the command runs, and once more after it ends, before `exit`: the final
  pass waits for each fetch's answer (at most `FinalWait`, 2 min, since abcp run may wait for the setup lease). Then
  the attempt's plan copy is removed, as on df-live-1. The final pass is skipped once the dispatch has ended (stale,
  released, controller gone).
- **`fetched`:** an applied head becomes the next bundle's base and the brought-back mark
  (`run.MarkBuilderBroughtBack`), so the rewrite guard works there as here. **`move_ref`** points the review base with
  `pointRunBranch`, no Git run; another branch than the dispatch's review base breaks the dispatch.
- **The worktree report** is `activity.ReportWorktree`: `resolveWorktree`'s and `checkpointClean`'s own code, every Git
  read inside the builder's observer wall (`Wall.ObserverArgs`), with `state` (`present`, `missing`, `integrity`,
  `unavailable`), `path`, `branch`, `head`, `clean`, `listed` (Git's worktrees, at most 64) and `branch_head`. Its paths
  are the dispatch's. It goes with each moved fetch and at the end, and alone (a fetch with no bundle) when it changed
  (looked at every `ReportEvery`, 10 s, while the branch stays still).
- **The appends** read through folders opened with `O_NOFOLLOW` component by component (`safefs_linux.go`), each file
  regular with one link, so a link the build put there leads nowhere: the progress files of
  `<run folder>/repo/.ralphex/progress` (at most 64, 64 MiB each) and the session logs under the staged session folder,
  the source of the wall's bind (at most 1024 files, 4 levels, 1 GiB each). Names are plain (`ValidAppendName`): letters,
  digits, `.`, `_` and `-`, never starting with `.`, so never `.` or `..`; a part may start with `-`, as Claude Code's
  project folders do (`-home-devagent-…-repo/<session>.jsonl`; from PR 3's review, which found every Claude session log
  refused).
  - A progress file is read again from its start at each growth, so a byte changed before its end is seen; a session
    log is not re-read (it can be large): its appends carry the digest of what was sent. A byte changed, or a file
    shorter than what was sent, is sent as a **notice with no body** (the prefix's real digest, or the shorter size): it
    takes and owes no credit, abcp run refuses it, and the builder sends nothing more of that file. From PR 3's review:
    a changed-prefix notice with a body had taken no credit, so the run's credit for it broke the builder's window and
    removed the dispatch; a refused append never ends the dispatch.
- **Windows:** each dispatch has its own window for what it sends (output, bundles, appends), 1 MiB per stream and
  `DefaultMaxQueued / 2 / slots` in all, so many growing files never fill the builder's connection.
- **R3's `attempt`:** after the command, the builder checks the attempt's files as a dispatch's (the plan copy new in the
  run's repository, the settings folder `/tmp/abcp-ralphex-config-*`), removes the first attempt's worktree inside its
  wall (`git worktree remove --force` when it is there, then `git worktree prune`, prefix of the first prepare), writes
  the attempt's plan copy (`PrepareFolder`), stages its settings folder as `folders/ralphex_config-<n>` beside the
  first's, builds and checks the wall again (read paths, sign-in and sessions as staged before) and answers
  `prepared`; the second `start` follows. One builder slot serves both attempts.
- **Scale-in protection (Stream B's review):** the state file's `dispatches` is the dispatches running there or the
  slots serve holds leases on (its `leases` frame), whichever is more, so a slot reserved before its dispatch arrives
  keeps root's helper's protection on.
- **The final pass waits** for a fetch's answer for as long as the dispatch lasts (abcp run may wait for the setup lease
  behind other builds), saying so once past `FinalWait`, then sends the last bundle (Stream B's review: a bundle never
  sent stopped a finished build).
- **The notice file** is read leniently: unknown fields are accepted, since a field root's helper adds must never drop
  a notice of termination and a notice only ever drains; a file that does not read or names another kind is logged
  once per change of the file. It is read before hello: a builder started again after one drains from its first state
  file, and its hello says `draining`; serve then leases it nothing (Stream B's review).
- **Drain (Stream B's drain test):** a `terminating` or `spot_interruption` notice, or serve's `drain`, makes the builder
  take no new dispatch until it exits: `state.json` says `draining: true` from then on, across reconnects, and every
  heartbeat carries it, so serve leases it nothing more. Moving the running dispatches stays PR 4's. It logs each event
  once: `notice sent kind= action_at=`, `draining reason=`, `drained` (its last dispatch ended), `bye sent
  reason=stopping` or `connection lost reason=connection|controller_gone|bye_from_serve`, and one `exit code= reason=`.

### 12.4 On df-live-1 (`internal/run/builder_bringback.go`, the client in `internal/builderpool/client.go`)

- **The client** takes `fetch`, its chunks (written to a 0700 temp folder, credited as written) and `append` frames in
  its reader; a frame out of order (a fetch while one is in flight, data for no fetch) ends the lease. Fetches are
  applied one at a time apart from the reader, so the setup lease never holds a heartbeat or the output; `exit` waits
  for whatever is still being applied, and a run being stopped waits `CancelGrace` (10 s) more at most, then gives up
  what is left (refused stale), so a cancel never waits behind another run's setup lease (from PR 3's review). An
  append with no body is the builder's notice: refused, no credit.
- **Applying a bundle:** `previous` must be the branch's head in the product repository (`previous`); `git bundle
  list-heads` must name exactly `<head> refs/heads/<run branch>` (else `bundle`: another run's bundle names another
  branch); then, under the setup lease, the epoch must still be the lease's (not lost, not stale, not retired:
  `stale`), and `git -c transfer.fsckObjects=true -c fetch.fsckObjects=true fetch <bundle> <ref>:<ref>` (no `+`) in the
  product repository; a rejection is `non_fast_forward` and a rewrite. **Then the same bundle into the run's own
  repository in its local folder** (decision: the local folder holds the branch as a local walled run's does, so a run
  paused for a person, resumed here, starts from it; no build ever ran in that repository), the brought-back mark, and
  `moveReviewBase`, which now answers its move, sent as `move_ref`.
- **The worktree report** is written as `<run folder>/abcp-builder-worktree.json` (`BuilderWorktreeV1`, 0600, beside it
  then renamed) after the apply, only when it checks (`builderWorktreeReportChecks`, the collector's rules).
- **The mirror** writes the progress files into `<run folder>/repo/.ralphex/progress/` and the session logs under the
  start evidence's `sessions` (the meter's `<sessions>/runs/<run>/`), made new at offset 0 and then only appended
  (`O_APPEND`, the size checked), never through a link. **Limits on what a builder can make df-live-1 hold** (Stream
  B's review): a refused name is counted, never kept, and counts against the limits on files; past
  `MaxMirrorRefusals` (64) refusals the lease ends; everything one dispatch brings back, bundles and mirrored files, is
  held to the pool file's `bring_back_budget_bytes` (default 8 GiB, 64 MiB to 64 GiB), past which the lease ends; both
  stop the run `BUILDER_BRING_BACK_UNAVAILABLE`. Bundles are staged on the product repository's own filesystem, in
  `<its Git folder>/abcp-fetch-back/fetch-<run>-*` (0700), a run's earlier folder removed when it makes the next. Refused: a name not plain, a file not starting at 0, more files
  than the limits, a shorter file, an offset other than the file's size, a prefix digest other than the file's own, an
  append past the file's size or the limit, and a progress file whose first line is another mirrored file's (another
  name for the same session). A refused file takes nothing more. **Decision: a refusal does not fail the run** (the
  branch is what is accepted); the count goes in the process metadata (`builder.mirror_refused`).
- **After the command** (`remote.finally`): a rewrite at any time is `BRANCH_REWRITTEN`, as for a local walled run,
  whatever else failed (from PR 3's review: it had been joined onto a failed bring-back and could end
  `BUILDER_BRING_BACK_UNAVAILABLE`); otherwise a bring-back that failed, or an `exit` head that never came back, is
  `builder_bring_back_unavailable` (`BUILDER_BRING_BACK_UNAVAILABLE`, kept for exactly that). Otherwise **the remote run goes on as a local
  walled run does after its bring-back**: its outcome, R1's reading, a human decision, R3, acceptance here.
  - The builder slot is released before acceptance and before a human decision, kept for R3's fresh attempt; any other
    return releases it on its way out. A release error is the run's returned error, never its state.
  - **An interrupted remote run (SIGTERM) still ends `CANCELLED`:** resuming it is PR 4's. A run paused for a person is
    resumed here, from the mirrored branch and progress (its resume is never dispatched).
  - The process metadata's `builder` gains `head`, `brought_back` and `fetches`.
- **A retained worktree** (live manifests say `"retain": true`): the builder's folder goes at release, so a remote run's
  worktree is its last report. The collector, eviction and forget read it there; eviction removes the local folder by
  its policy, the report with it.

### 12.5 The activity collector (`internal/activity/builder_worktree.go`)

- **Read only for a run whose attempt runs on a builder:** a local build could write that file in its own folder. A run
  with the file in its folder has its ledger read: its last `EXECUTION_STARTING` must name `runs_on` `builder`
  (`Scope.OnBuilder`, not part of the scope's identity). A local run never pays for it; a later local attempt (a resume)
  reads its own folder again.
- **For such a run:** the worktree, its HEAD and clean state come from the report (no file yet: missing, as before
  Ralphex makes it); a checkpoint's ancestry is checked on the product repository, the report read again after;
  off-branch is the report's `missing` with the bound path listed and the branch there; the history check runs on the
  product repository, where the branch only moves fast-forward. The sidecar and the provider proofs run on the mirrored
  progress files unchanged (§5.2), and §10's question 1 is answered: the sidecar needs only the progress folder.

### 12.6 `GET /v1/capacity` (docs/plans/capacity-read.md)

Only with the pool, so the answer without it is #216's:
- `slots.builders`: the slots of the registered builders not draining that ANY build may use, 0 while dispatch is off
  or limited by either list (Repo C #1624 adds it to a repository's slots; during the QA-only phase it promises
  customers nothing);
- `builders`: `registered`, `draining`, `slots` (every registered builder's, whatever the limit: Stream B's metrics),
  `running` (builder slots held), `free` (of the builders not draining);
- `waiting_for_builder` and `oldest_builder_wait_seconds`, in all and per repository: the new builds (`RUN_CREATED`)
  waiting that a builder could take now: ones abcp run would dispatch (`BuilderCandidateOf`, §12.1) whose lane is pooled
  (or, PR 6, whose open model `open_models` names; such a run counts only once it holds its model's slot and asks, §16.1)
  and whose task or actor a list names, or neither list naming anything; read once per run from its admission and kept
  (not after a read that failed: a lane file or an `auth.json` that did not read is asked again). Only a run that asked
  serve in the last 5 s (`AskedWithin`) and was told no builder slot is free counts, so one that took a slot or was
  refused for good (`not_owner`, `held`, its task or actor) never does, nor does `owner_unread`. Stream B's scaling signal.
- A run holding a builder slot is never `waiting_for_slot`. **Decision: `running` stays this host's slots** (§6.3 had it
  add the leases): its repositories still add up to it, and `builders.running` is apart. `running_on_builders` per
  repository is not built.

### 12.7 Stream B's three points from PR 2's review, and serve's log

- The client holds the lease's streams together to serve's per-lease cap, which `reserved` now answers
  (`lease_window_bytes`, `maxOwed(slots)`), besides each stream's 1 MiB: an honest run on an 8-slot builder (cap 2 MiB)
  is never cut off.
- `leases/` is moved aside to `leases.previous/` only when it held lease files; otherwise the set kept stays and only
  a write's leftovers go.
- A sync manifest's `ralphex` file whose `target` differs from its `path` is refused.
- serve marks a builder draining at once on a `terminating` or `spot_interruption` notice, on its hello, or on a
  heartbeat, and keeps it so for the session (a heartbeat never undoes it).
- serve's lost line names why: `abcp builder lost instance= reason=heartbeat|connection|bye after= dispatches=
  draining=`; a run's `lost` frame keeps `connection` for a bye. serve logs `abcp builder draining instance=` once on
  each change to draining, never per heartbeat.

### 12.8 Tests

- Unit: the lease window; the Ralphex target; leases set aside; the pool file's lists (bad UUID, duplicate, too many
  refused); reserve by task, actor, both empty, development runs; the quiet `all_busy`; serve's lost reasons and
  draining line; the pool's capacity numbers limited and open; reading a run's task and actor; applying a fast-forward
  into both repositories, and refusing a stale epoch, another run's bundle, another base and a non-fast-forward; a last
  commit that never came; every append refusal and a mirrored file's kept identity; a report that does not check; the
  builder's bundles, appends, mark, plan copy removal and `move_ref` against a fake serve; its drain and log lines; the
  collector reading a report, and never a local run's; the capacity count and its checks.
- In-process (the builder in the test's process, its folder a double): a build that commits comes back fast-forward
  while it runs and at its end, its progress grows by appends with one identity, its session log is in the meter's
  folder, its report is written, and it is accepted here; R3 on a builder through one slot; a run outside
  `dispatch_tasks` asks once and stays local; cancel, SIGTERM, timeout, output limit and a lost builder as before.
- Two processes (the real `abcp builder`, bubblewrap, TLS on 127.0.0.1): the canary run's wall report matches a local
  wall's and the run ends as the local one does; a run that commits in its wall comes back fast-forward, its progress
  grows by appends with one identity, its session log appears in the mirror, and its worktree report is written and
  read by the collector (`activity.WorktreePath`); cancel and `kill -9` as before.
- From PR 3's review, each failing before its fix: a bundle that could not be made is retried under the same number;
  a progress file changed before its end is noticed with no body and the dispatch kept; the client refuses a bodiless
  notice and keeps its lease; an exit names the branch as it is at exit; a cancelled run does not wait for a fetch's
  setup lease; a Claude project folder's name is taken, on the wire and by the mirror; a rewrite wins over a failed
  bring-back; a run's dispatch facts are abcp run's own rules.
- `-race` on builderproto, builderpool, builder, activity and run; `go vet ./...`; `GOOS=darwin go build ./...`; gofmt.

### 12.9 Left for review, and for PR 4

- A builder lost or a serve restart still fails the run (`BUILDER_LOST`) or cancels it; an interrupted remote run is not
  resumed; a draining builder's running dispatches are not moved (PR 4).
- The mirror trusts a session log's bytes before its end (no re-read); a progress file is re-read at each growth.
- A human-decision resume of a remote run runs here from the mirrored branch without its worktree, as R3's fresh
  attempt does after removing one; it has not run against a real Ralphex.
- Acceptance still runs on df-live-1 (PR 5). Built since, behind `accept_on_builders`: §15.

## 13. PR 4 as built

What PR 4's code does, and what it decided where the plan above was silent or wrong (§7 is fixed to match). Everything
stays behind the pool file, as before: without it nothing changes, and with `"dispatch": false` nothing is dispatched.
A run whose profile allows no fresh attempt (R3's `fresh_attempts`; every live template has it) fails at a loss as in
PR 3.

### 13.1 What is lost, what moves, what is a restart

On df-live-1 (`internal/builderpool/client.go`), a remote command's end is one of:
- **lost** (`ErrBuilderLost`): serve's `lost` frame (no frame from the builder for its lost-after time, its connection
  closed, its bye, or a move it made without a notice, below), serve's `stale` for the lease, or a relay that broke (a
  frame from serve cut short, too large or that does not decode);
- **serve stopping** (`ErrBuilderLost` with `ErrServeStopping`): serve said `bye` (`stopping`) on the run's relay before
  it closed it. serve does so for every run, its relays before its builders' connections, whenever it stops on its own
  (SIGTERM, SIGINT, `Close`): **a planned restart never costs a run a loss**;
- **a restart** (`ErrBuilderLost` with `ErrRelayEnded`): the relay ended between frames (closed or reset) with no word
  from serve: serve gone (crashed, killed). The run first waits up to 3 s (`relayEndGrace`) for its own stop: a serve
  stopped together with its runs sends them SIGTERM too, and the run then takes R6's path (§13.5), uncounted; otherwise
  it is a restart, counted;
- **moved** (`ErrBuilderMoved`): the builder's `exit` says `moved` (§13.4) with the outcome `canceled` the run did not
  ask for, or its `start` was refused `draining`. **serve relays a move only from a builder that said its machine is
  going** (a `terminating` or `spot_interruption` notice, or a hello that drains): a moved exit or a `draining` refusal
  from any other is taken as a broken builder (serve logs `abcp builder closed instance= reason=protocol detail="a move
  without a notice of termination"`), which serve loses at once, so it is leased nothing more, and each of its runs
  recovers as from a loss, which counts. A builder's word alone can never move a run.

A builder lost before anything started on it (in `Prepare` or R3's `Attempt`) is as a builder that refused the
dispatch: the run gives the slot back and takes another, nothing recorded; the loss counts (§13.2), serve's stop does
not.

### 13.2 The recovery, in the same `abcp run` (`internal/run/run.go`, `builder_dispatch.go`)

After a remote command, when the end was a loss, a restart, serve stopping or a move, and **all that came back applied**
(no rewrite, no bring-back that failed, nothing else failed around the command; a move may lack its last commit, §13.4)
and the run's context lives:
- **a rewrite first:** a branch rewritten at any time is `BRANCH_REWRITTEN`, as for a local walled run, whatever happened
  to the builder and whatever stopped the run: it is never started again nor resumed (from the review of PR 4).
- **the count:** a loss and a restart count; a move and serve stopping never do. The run's losses are its ledger's
  (every process of the run: `InterruptionOf(...).BuilderLosses`, the `RECOVERY_REQUIRED` edges whose interruption is
  `BUILDER_LOST` or `BUILDER_RESTART`) plus the ones lost here before anything started on them. **`MaxBuilderLosses` is
  2: the first loss recovers, the second fails the run `BUILDER_LOST`, as before.** An unannounced restart counts so that
  a serve that keeps failing cannot hold a run in a loop.
- **the moves:** a run may move off draining builders **4 times on builders** (`MaxBuilderMoves`, its ledger's
  `BUILDER_DRAINING` edges): past it, its next attempt waits for a local slot only, never asking serve again (and a
  resumed run past it is not dispatched). With serve refusing a move without a notice (§13.1), this backstop bounds a
  run's attempts whatever a builder says: at most 1, R3's 1, R6's 1, one loss and 5 moves (the fifth local), within the
  16 a builder takes for R3's attempt on it. A run that cannot start again at all fails `BUILDER_LOST`.
- **the ledger:** `IMPLEMENTING → RECOVERY_REQUIRED`, source `builder-recovery` (`run.RecoverySource`), payload
  `interruption` (`BUILDER_LOST`, `BUILDER_DRAINING`, `BUILDER_RESTART`, `SERVE_STOPPING`), `recovery: RESUME`,
  `next_attempt`, `builder_losses`, `builder` (`instance_id`, `slot`, `dispatch_id`, `epoch`) and R1's `failure_detail`
  (`INTERRUPTED`), with the attempt's process metadata (its `builder` field) as evidence.
- **the slot:** the lease is released (its last fetches applied first), and the run asks again by `acquireSlotOrBuilder`'s
  rules and limits: a local slot when one is free, else a builder slot every 250 ms (`--builder-prefer` asks for the
  builder first, as at its launch). Asked again, `held` is not for good: it can only be the old lease not yet freed.
  serve also frees a released slot before it relays `released`, so a run asking at once is never told `held`.
- **the attempt:** the next attempt (`attempt + 1`, its evidence and plan copy `-fresh-<n>`, Ralphex's "RESUMED
  ATTEMPT" prompt as R6's) starts `RECOVERY_REQUIRED → EXECUTION_STARTING` with `attempt`, `resume_after: INTERRUPTED`
  and `recovery_of` (the interruption), on a builder by a dispatch that goes on with the run (§13.3), or here in a local
  wall (its local repository brought to the branch first). R3's fresh attempt stays available.
- **R6 keeps its one resume:** an `EXECUTION_STARTING` that names `recovery_of` is not the run's resume after an
  interruption (`InterruptionOf`'s `Resumed`), and a builder recovery's `RECOVERY_REQUIRED` says `RESUME`, so a run
  whose `abcp run` dies while it waits for its next slot is resumed by serve's resume pass once its owner is gone.
- **stopped while it waits:** SIGTERM leaves it at `RECOVERY_REQUIRED` for serve to resume when serve may (never resumed
  before, nor asked to stop, nor itself a resume, whose record keeps serve from launching it again); an API
  cancellation ends it `CANCELLED`.
- **`GET /v1/capacity`:** a run waiting there counts as waiting for a slot (its `RECOVERY_REQUIRED` is
  `builder-recovery`'s, not the `ralphex-adapter` one a SIGTERM records on the way out), and as **waiting for a builder
  while it asks** serve and is told none is free (§12.6's rule, no longer only for `RUN_CREATED`: a resumed run asks
  too), so Stream B's scale-out sees it. A run told `held` is not (serve forgets it, as before).

### 13.3 A dispatch that goes on with a run

A dispatch of a resumed run (`--resume`, `--resume-interrupted`) or of any attempt after the first carries the run's
branch as df-live-1 holds it:
- **df-live-1 (`walledRun.resumeBase`, `dispatchSpec`):** `startBranch` (the branch in the product repository, made at
  the start commit if it is not there), the run's local repository brought to it (`syncMirror`, fast-forward), the review
  base moved, and the mirrored progress files (`<run folder>/repo/.ralphex/progress`, plain names, regular files, read
  without following a link, at most 64 of 64 MiB). The bundle is **the run's branch, made from the product repository**
  (`git bundle create - refs/heads/<run branch>`); `repository` gains `resume_head` (that branch's head) and
  `resume_history_sha256` (`HistorySetSHA256` of `git rev-list <start> <head>`, sorted: one digest whatever the walk's
  order). Each progress file is a `files` entry of role `progress`, at `<run folder>/repo/.ralphex/progress/<name>`.
- **the builder (`run.MakeBuilderFolder`):** clones the run's branch from the bundle at `resume_head`, makes the start
  branch at the start commit and checks it out (the run's repository as it is on df-live-1), checks the start commit's
  history (`history_sha256`), the whole history (`resume_history_sha256`) and that the branch starts at the start commit,
  marks `resume_head` brought back (the rewrite guard keeps it), and writes the progress files new. Its mirror seeds its
  shadow from the bundle and builds its first bundle on `resume_head`; each progress file's appends start after the bytes
  it carried, with their digest, and df-live-1's mirror is seeded with the same bytes, so each file goes on growing in
  place with one identity.
- **Who may:** a resumed run is dispatched afresh **only while no attempt of it has run on df-live-1** (every
  `EXECUTION_STARTING` names `runs_on` `builder`). Its local folder's repository is then ABCP's own mirror of the branch,
  which the bring-back writes (§12.4); once a build has run there it is that build's, and ABCP runs no Git in it outside a
  wall (`walled.go`), so such a run stays here.
- **Once a bundle applies, it applies whole, within a bound** (from this PR, bounded from its review): its fetches run
  past the lease's end and past a stop, within `applyBound` (2 minutes and a second per 16 MiB of the bundle, at most
  about 4 minutes for the 2 GiB limit); a fetch that does not end by then is a bring-back that failed and the run stops.
  The lease's end is checked between the two fetches: a lease that ended after the product repository took the bundle
  leaves the run's own repository a step behind, which the next attempt brings up first (`syncMirror`), as it does after
  an `abcp run` that stopped between them. One that waited for the setup lease when the lease ended is refused `stale`,
  not counted a bring-back that failed.
- **The progress files carried,** an empty one too, seed df-live-1's mirror: the builder's first append to one of them
  appends to the file the mirror holds (only a file the mirror does not hold is made, `O_EXCL`); from the review of PR 4,
  an empty one was refused for good.
- **An attempt here that goes on with a run whose attempts all ran on builders** brings the local repository up first;
  when the ledger that says where its attempts ran does not read, the attempt fails as a wall that cannot be made does
  (source `build-wall`, `build_wall_unavailable`) rather than run on a repository that may lag the branch.
- The start evidence's `runs_on` names `resume_head`.

### 13.4 A draining builder's dispatches move (`internal/builder`)

- Only a builder that said its machine is going may move a dispatch (§13.1). Stream B: 90 s and 30 s before
  `action_at` suit both kinds (a termination hook's `action_at` is now + 600 s), and `move` acting once per dispatch
  makes either order of the notice and the stop safe.
- A `terminating` or `spot_interruption` notice (not `rebalance`) drains the builder (PR 3) and moves every dispatch
  (`session.moveAll`), once per change of the notice: a running command is stopped as a cancel stops it (its process
  group killed), then its last pass sends the bundle and the progress and waits for their answers, **by `moveBy`: 90 s
  from now, and 30 s before `action_at`, at least 5 s** (`Timing.MoveMax`, `MoveMargin`; `action_at` is the machine's own
  metadata read with its own clock), and the `exit` says `moved: <kind>`. A dispatch not started is refused `draining`
  when it would prepare or start; one staged as the machine starts going is refused as a new one.
- **On df-live-1** the run goes on as for a loss, interruption `BUILDER_DRAINING`, never counted. A move whose last
  commit did not come back by its time goes on from what did (the last commit's edits are lost, as a loss's); a rewrite
  or a bring-back that failed still stops the run.
- **Scale-in:** the draining builder's count comes down as each moved dispatch is released (the run releases, serve frees
  and tells its `leases`), so it reaches 0 and says `drained`; the new builder's protection is on from its reservation,
  before the dispatch arrives (PR 3's `leases`).

### 13.5 A restart of df-live-1's ABCP

- **SIGTERM to `abcp run`:** a remote run stops at `RECOVERY_REQUIRED` (R6, `ralphex-adapter`, `interruption: SIGTERM`)
  as a local one does, whatever its builder did on the way out (§12.4's `CANCELLED` is gone); serve's resume pass
  launches `abcp run --resume-interrupted`, which is dispatched afresh (§13.3) by the same rules. `--builder-prefer` goes
  with both resumes when the pool prefers builders for that run, as at its launch.
- **The builders** lose the connection and stop their commands and remove their folders at once (PR 3; after 60 s
  without an ack when it stays open), then register with the next serve. **The next serve's generation** fences every
  old dispatch. No dispatch is resumed after a reconnect (§3.7's plan): each run dispatches afresh.
- **An `abcp run` that outlives serve's stop** hears serve's `bye` and recovers in the same process (§13.2,
  `SERVE_STOPPING`, never a loss), dispatched again under the new generation once serve listens, or in a local slot
  as soon as one is free; a SIGTERM while it waits leaves it at `RECOVERY_REQUIRED` for serve's resume (R6). A relay
  that ends without that word (serve crashed) is a restart, counted, unless the run's own SIGTERM comes within 3 s.
- **Who signals the runs (Stream B's question).** serve starts each `abcp run` as a plain child (`startProcess`: no new
  process group or session, no parent-death signal), and on its own SIGTERM it signals none of them. So a SIGTERM to
  serve's PID alone (the restart script's) reaches no run: every `abcp run` outlives serve, reparented, and keeps its
  build (a local one runs on; a remote one hears `bye` and recovers as above). Only a signal to the whole process group
  (`kill -TERM -<pgid>`, a terminal's Ctrl-C, systemd's default `KillMode=control-group`) reaches the runs too, and then
  each stops at R6's `RECOVERY_REQUIRED` for the next serve to resume.

### 13.6 A run paused for a person

- Its builder's exit comes after its last fetch is answered and its appends sent, so its branch and progress are
  mirrored when the run reads the exit; the run then releases the slot with `reason: paused` before it records
  `HUMAN_DECISION_REQUIRED` (serve logs it), so a paused run never holds a builder.
- Its `--resume` is dispatched again by the same rules (§13.3), from the branch in the product repository and the
  mirrored progress, or runs here from its local folder brought to the branch. **Its plan copy has a folder of its own**,
  `abcp-ralphex-plan-<run digest>-resume-<n>` (`n` its resume ordinal), as a fresh attempt's has: the paused attempt
  committed its own copy on the branch, and Ralphex finding the same file again would have nothing to commit.

### 13.7 The messages PR 4 adds (§3.7)

| Message | From | Fields |
|---|---|---|
| `recovery` | run, the first and only frame of its own socket connection | `run_id`, `owner_lease_id`, `reason` (`builder_lost`, `draining`, `restart`), `attempt`, `losses`, `limit` |

`repository` gains `resume_head` and `resume_history_sha256`; `files` gain the role `progress`; `exit` gains `moved`
(`spot_interruption`, `terminating`); `release` gains `reason` (`paused`); serve sends `bye` (`stopping`) on each run's
relay when it stops; `recovery`'s `reason` may also be `stopping`. serve checks a `recovery` as a `reserve` (the caller's
uid, the run's owner) and answers nothing. Both ends are the same binary.

### 13.8 Log lines (each once per event)

- serve: `abcp builder pool recovery starting run= reason=builder_lost|draining|restart|stopping attempt=N losses=L of 2` (from
  the run's `recovery`, once per run and attempt: `abcp run`'s own output goes nowhere); `abcp builder pool dispatch moved
  run= instance= slot= reason=spot_interruption|terminating` (as the moved exit is relayed); `abcp builder pool slot given
  back run= instance= slot= reason=paused`; for a move without a notice, `abcp builder closed instance= reason=protocol
  detail="a move without a notice of termination"` and the builder's `lost reason=protocol`.
- the builder: `abcp builder dispatch <8 hex> moving run= reason= within=`, besides PR 3's `notice sent`, `draining`
  and `drained`.

### 13.9 Tests

- Unit: the messages' round trip; serve's recovery line once and only from the run's owner, the paused release and the
  moved dispatch logged once, a released slot free before the run hears it; a dispatch again after a lost builder under a
  higher epoch, the lost builder's frames (from it come back, or from the new builder) answered stale; a run hearing its
  relay end when serve stops; the builder's move (the engine stopped, the last bundle and progress sent, the exit moved,
  logged once, drained to 0), a start refused `draining`, `moveBy`; a dispatch that goes on with a run (its branch, its
  start branch, its mark, its progress, the first bundle on its head, appends after the seed; another history or a
  progress file elsewhere refused); the ledger's loss count and the one resume kept; a resumed run dispatched only while
  no attempt ran here; the capacity count of a resumed run and of one waiting at its own `RECOVERY_REQUIRED`;
  `--builder-prefer` for a resume.
- In-process (the builder in the test's process): a lost builder recovered on a second builder from the branch and
  progress that came back, counted waiting for a builder while it asks, the second builder's protection on before its
  dispatch; recovered in a local slot (a real local wall); a second loss failing `BUILDER_LOST`; a builder lost while it
  prepares replaced with nothing recorded and counted; Spot's notice moving the dispatch with nothing lost (the builder's
  periodic fetch-back off, so it all comes in the last pass), not counted, the builder drained; SIGTERM on a builder
  stopping at `RECOVERY_REQUIRED` and its `--resume-interrupted` dispatched afresh; serve restarted under the run, which
  goes on under the new generation; a paused run's slot given back and its `--resume` dispatched to another builder with
  its own plan copy.
- Two processes (the real `abcp builder`, bubblewrap, TLS on 127.0.0.1), with fake engines that keep the pinned
  Ralphex's worktree and plan rules and check their branch and progress came with them: a builder killed with `kill -9`
  mid-run, the run recovered on the second builder with its branch intact; Spot's notice, the dispatch moved to the
  other builder with nothing lost and no loss counted, the builder drained to 0; a pause, its slot given back and nothing
  left on its builder, its resume dispatched to another builder and accepted.
- From the review of the tests here: two timing races in PR 3's tests (a log line read before serve wrote it; an output
  frame before `started`) are waited for.
- From the review of PR 4 (nine findings, each test failing with its fix taken out): a rewrite with a lost builder at a
  SIGTERM fails `BRANCH_REWRITTEN`, never resumed; a bundle fetch that never ends is ended at its bound and the walled
  run freed, and a lease that ends between the two fetches leaves the run's repository for `syncMirror`; an empty seeded
  progress file takes its first append; a local resume whose ledger does not read fails; a run moved past its cap goes
  on in a local slot; only a relay that ends (closed, reset) is a restart, a broken frame a loss; a staged progress file
  of another size says both sizes; a move or a `draining` refusal without a notice loses the builder and counts; serve's
  stop says `bye` (`SERVE_STOPPING`, no loss), a crash's relay end does not, and a SIGTERM within 3 s of it takes R6's
  path.

### 13.10 What changed in PR 2 and PR 3's behaviour

- serve frees a released slot before it relays `released` (a run asking again could be told `held`, which was for good).
- serve, stopping, says `bye` on its runs' relays and closes them before its builders' connections.
- A bundle that has started to apply applies whole, within its bound; a fetch cut short by the lease's end is no longer a
  failed bring-back.
- A builder's `draining` refusal at prepare is a refusal only from a builder that sent its notice (PR 3 took it from any).
- A rewrite wins over a lost builder in the run's stop, as PR 3 meant (`BRANCH_REWRITTEN`).
- §12.6's `waiting_for_builder` counts every waiting run that asks, not only new ones.

### 13.11 Left for review, and for later

- **The signed instance identity document** in `hello` (§3.3, §10 question 3): left out until Stream B agrees its exact
  form (the fields serve checks, and where root puts the document and its signature for `abcp builder`). Built since:
  §14.
- **Acceptance on builders** (PR 5): acceptance still runs on df-live-1. Built since, behind `accept_on_builders`: §15.
- A run that stops between the two fetches of one bundle leaves its local repository a step behind the product
  repository; the next attempt brings it up first (`syncMirror`), so nothing builds on the old head.
- A move whose last commit missed its time goes on without it; Spot's 2 minutes make that unlikely, the termination hook's
  600 s more so.
- A builder's `busy` refusal is still taken from any builder, as in PR 3 (serve leases only slots it holds free).
- A resumed run whose earlier attempt ran on df-live-1 stays on df-live-1 for good (§13.3).

## 14. The identity check, as built

What this change does, in the form agreed with Stream B (2026-11-30), and what it decided where the plan was silent. It
closes §3.3's and §10's question 3, left open in §13.11. Everything stays behind the pool file's new `identity` block:
without it, nothing changes.

### 14.1 What the builder sends

- **`abcp builder --identity-file <file>`**, optional. Stream B's launcher passes `--identity-file
  /run/abcp-builder/identity.p7` only when that file is not empty and `abcp builder -h` lists `-identity-file`.
- The file is root's, written at boot from IMDS `dynamic/instance-identity/rsa2048` between `-----BEGIN PKCS7-----` and
  `-----END PKCS7-----`: a PKCS#7 SignedData with the JSON identity document as its content. `abcp builder` still never
  reads IMDS itself (§3.3).
- It reads the file as it reads the instance file (root's or its own user's, a regular file with no link in its path,
  written by its owner alone), at most 8 KiB (`MaxIdentityDocumentBytes`, so hello stays within its 16 KiB first
  frame), holding one PEM `PKCS7` block and nothing else. It sends that block again in PEM (64-character lines, no
  headers) in hello's new field **`identity_document`**. It checks nothing more: serve does.
- **A file that is missing, unreadable, empty, too large or not one PEM `PKCS7` block stops it at start with exit 3**,
  the exit of a refusal a re-sync fixes (`ExitResync`): Stream B's unit re-syncs, and its sync fetches the document
  again. Every other start refusal is still exit 1. The log says `abcp builder refused at start: identity file: …`.
- **Without the flag**, hello carries no `identity_document` (the field is left out), as before.

### 14.2 The pool file's block

```json
"identity": {"certificate_file": "$R/abcp-config/builder-pool/aws-ap-south-1-rsa2048.pem",
             "account_id": "<12 digits>",
             "region": "ap-south-1"}
```

- `certificate_file` is AWS's public certificate for the region's rsa2048 documents: PEM X.509 holding an RSA key. It
  is read like `tls_key_file` (an absolute clean path, 0600, devagent's, no link), since it is the only key serve
  trusts.
- `account_id` is 12 digits; `region` matches `^[a-z]{2}(-[a-z]+)+-[0-9]$`.
- A bad block (a certificate that does not read, does not parse or holds no RSA key; an account or a region of another
  form; a field missing or unknown) fails the pool file as any other bad field does: `ready=false`, and serve runs as
  without the pool (§8).
- With the block, the ready line ends `identity=<region>`. The account number is never logged and is not in this
  repository: the tests use made-up ones.

### 14.3 What serve checks

With the block, serve checks the document right after the credential, the instance ID's form and the address (§3.3),
before it compares any of its own facts, so a hello refused here learns none of serve's digests:

1. hello carries `identity_document`; otherwise **`identity_missing`**.
2. **PEM:** one block of type `PKCS7`, the document at most 8 KiB.
3. **PKCS#7**, parsed with `encoding/asn1` and `crypto/x509`, no new module. AWS writes its documents in BER (indefinite
   lengths, the content as a constructed OCTET STRING in pieces), which `encoding/asn1` does not read, so serve first
   writes the element again in DER: definite lengths, the content one OCTET STRING. An element already in DER comes out
   byte for byte, so the signed attributes keep the bytes they were signed as. Then: a ContentInfo of type SignedData
   (1.2.840.113549.1.7.2); its content of type id-data, an OCTET STRING, which is the JSON; exactly one SignerInfo.
   Only what AWS sends is taken (Stream B's `asn1parse` of ap-south-1's document): the digest SHA-256, the signature
   algorithm `sha256WithRSAEncryption` (or `rsaEncryption`, as OpenSSL names it); SHA-1 or SHA-512 is refused.
4. **Signed attributes are required** (AWS's carry contentType, signingTime, CMSAlgorithmProtection and messageDigest):
   `messageDigest` equals the content's digest and `contentType` is id-data, each named once with one value; any other
   attribute is signed with them and not read. The signature is over the attributes' DER as a SET (tag 0x31, not their
   `[0] IMPLICIT` tag). A document without signed attributes is refused, even of the pinned key.
5. **The signature, RSA PKCS#1 v1.5, is verified with the pinned certificate's key and nothing else.** The certificates
   the PKCS#7 carries, and its signer's issuer and serial, are never read. A document signed by any other key is
   refused, whether it carries its own certificate (Stream B found that `openssl smime -verify -noverify` accepts one),
   the pinned one, or none.
6. **The JSON:** `accountId`, `region` and `instanceId` equal the pool file's `account_id` and `region` and hello's
   `instance_id`, and `privateIp` is hello's `private_ip` (both parse as IP addresses and are equal; serve already holds
   `private_ip` to the connection's address). Its other fields are AWS's (`architecture`, `billingProducts`, …), and
   accepted.

Any failure of 2 to 6 is **`identity`**, and the refusal's `detail` says which step failed (in serve's `abcp builder
refused … reason=identity detail="…"` line and to the builder): the PEM, the PKCS#7's parse, the signature, the
`messageDigest`, the `contentType`, the account, the region, the instance or the address (`the identity document is
another address's: "<its privateIp>"`). Neither the document nor the account number is ever in a log line or a detail:
an account that differs is named by its last four digits only.

A builder that registers logs the instance's own facts from its checked document, quoted:
`abcp builder registered instance=i-… slots=2 session=<8 hex> pending_time="2026-11-30T08:00:00Z"
instance_type="m7i.xlarge" availability_zone="ap-south-1a" image_id="ami-…"`. Without the block the line is as before.

### 14.4 The codes, and why exit 3 (Stream B's decision)

| Refused | Code | `abcp builder` exits |
|---|---|---|
| a pool file with an `identity` block, a hello without a document | `identity_missing` | 3 |
| a document that does not check (§14.3, 2 to 6) | `identity` | 3 |
| `--identity-file` given, and the file does not read (at start, §14.1) | none | 3 |

Both codes are in `ResyncFixes`, not `ImageFixes`. A missing document is a boot whose IMDS fetch failed, or a binary run
without the flag: Stream B's exit-3 path runs its sync again, which fetches the document again. A genuine builder whose
document does not check means serve's pool file or certificate is wrong, and exit 4 would have the Auto Scaling group
replace builders in a paid loop.

### 14.5 What it proves, and what it does not

- It proves, by AWS's signature, that the instance hello names is an instance of the pool file's account, in its
  region, at the address the connection comes from: the check covers the account, the region, the instance **and the
  address**. With the credential and `allowed_peers` (§3.3), a builder is proven by two locks, not one.
- It does not prove freshness: an instance's document is the same for its whole life (`pendingTime` is its launch). A
  copied document still names only its own instance and its own private address, which the connection must come from.
- `imageId` (§10, question 3) is logged, not compared: the image changes with each of Stream B's releases.

### 14.6 Rollout

1. **An ABCP deploy of this code, with no pool file change:** nothing changes. A document, if sent, is not read.
2. **Stream B's image 6:** its launcher passes `--identity-file` only when the binary lists the flag (above). The
   builder's `abcp` is serve's, packed by the packer, so a builder sends the field only to a serve that knows it.
3. **The pool file gains the `identity` block,** its certificate file beside `server.key`.
4. **An ABCP restart** (a pool file change takes one, §8). The ready line ends `identity=ap-south-1`. From then on every
   hello must carry a document that checks: a builder of an older image is refused `identity_missing` and exits 3.

**Without the block, nothing changes:** serve reads no document, refuses nothing new, and logs the lines it logged before.

**A rollback of serve below this change** (Stream B's review):
- **First take the `identity` block out of the pool file** (put back the copy from before it): an older serve decodes
  the pool file strictly, fails it on the unknown field and starts without the pool (`ready=false`).
- **Builders follow by themselves.** hello is decoded strictly too, so an older serve refuses a hello that carries
  `identity_document` as `protocol`. Since this change `protocol` and `version` are re-sync refusals (exit 3, in
  `ResyncFixes`): the builder re-syncs to the `abcp` serve runs, whose `-h` lists no `-identity-file`, so the launcher
  passes no flag and the builder reconnects without the field. (A builder before this change retried `protocol` with
  backoff for ever.) The builder's own `protocol`, an answer to hello that is neither `welcome` nor `refused`, exits 3
  too.

### 14.7 Code and tests

- `internal/builderproto/messages.go`: hello's `identity_document`, `MaxIdentityDocumentBytes`, the two codes, and
  `protocol` and `version` too, in `ResyncFixes`.
- `internal/builder/builder.go` and `cmd/abcp/builderpool.go`: `--identity-file`, its read, and exit 3 when it does not
  read.
- `internal/builderpool/identity.go`: the block's load, BER to DER, the PKCS#7 parse and the check;
  `poolfile.go` and `server.go` load the block, call the check after the address, and write the log lines.
- Unit tests (each document made in the test: an RSA key, a self-signed certificate, a SignedData built with
  `encoding/asn1`, in DER and in AWS's BER form, with AWS's four signed attributes): a document of the pinned key
  checks, its signature named `sha256WithRSAEncryption` or `rsaEncryption`, carrying a certificate or not; refused as
  `identity`, saying why: another key carrying its own certificate (in DER and BER), another key carrying the pinned
  certificate, another key without signed attributes, tampered content (`messageDigest`), the pinned key's documents
  without signed attributes (DER and BER) or with SHA-1 or SHA-512, a signed contentType other than id-data, two
  signers, another account (its last four digits only), another region, another instance, another address, no
  address, an address that does not parse, a content that is not JSON, another PEM type, no PEM, two blocks, a block
  that is not a SignedData, a block cut short, a document past 8 KiB; refused as `identity_missing` without a document. BER to DER: DER kept byte for byte, AWS's
  form made DER, and cut, unended, too deep or misshapen input refused. Serve: with the block, the refusals and their
  log lines (another address among them), no document or account in the log, serve's facts not compared before the
  identity, the registration line's facts (`image_id` among them) and the ready line; without the block, a document that is not one ignored and the lines as before. The pool
  file: the block loads; a bad account or region, a missing, open (0644), non-PEM, non-certificate or Ed25519
  certificate, a relative path, an unknown field and a block that is not an object refused. The builder: the file's
  block sent in PEM (from IMDS's 76-character lines), no field without the flag, a file empty, blank, too large, of
  another PEM type, not PEM, with words before it, of two blocks, an empty block, writable by others or missing exits 3,
  and another start refusal still 1; `identity_missing`, `identity`, `protocol` and `version` exit 3. `abcp builder -h`
  lists `-identity-file`.
  The hello round trip carries the field, and a hello with the largest document fits its frame.
- Checked once by hand, not in the tests: documents signed by OpenSSL 3.0 with SHA-256 (`smime -sign`, DER; `cms -sign
  -stream`, BER with indefinite lengths, which begins as AWS's documents do) check; its `-noattr` one is refused for no
  signed attributes, and its forged one, which `openssl smime -verify -noverify` accepts, for its signature.

## 15. PR 5 as built: acceptance on builders

What PR 5's code does (the design: Repo C `BUILDER_POOL.md` §5.8, agreed with Stream B on 2026-11-30), and what it
decided where the design was silent. Everything stays behind the pool file's `accept_on_builders`: without it, every
acceptance runs on df-live-1 exactly as before.

### 15.1 Which runs, and the setting

- **`"accept_on_builders": true`** in the pool file (a boolean, false by default) loads only with `"dispatch": true`
  (`Load` refuses it otherwise, as `prefer_builder`). serve's ready line names `accept_on_builders=`.
- **serve gives `--builder-accept`** to every run it launches with the dispatch socket (`runArgs`: a new run, its
  `--resume` and its `--resume-interrupted` alike), which calls `Runner.SetBuilderAcceptance()`. **Decision: to every
  run, not only those the pool takes** (unlike `--builder-prefer`): what it changes is only what happens after an
  engine ran on a builder, and a run whose engine ran here keeps its acceptance here whatever it was given.
  `abcp run --builder-accept` without `--builder-dispatch-socket` is a usage error.
- **A run whose engine's command ran on a builder keeps its lease through its branch acceptance** (`run.go`: the release
  before `acceptBranch` happens only without the setting or for a local run). Its slot is held through acceptance, so
  the builder's scale-in protection stays on (`df-builder-watch` sees a dispatch), and is given back once acceptance
  ends, by the run's usual release on its way out. A local run, an exact edit and a V3 run accept here as before.

### 15.2 The messages (§3.7)

| Message | From | Fields |
|---|---|---|
| `accept` | run | `phase` (`accept`, or `accept_again` for R5's second run), `head` (the candidate head df-live-1 holds after the bring-back) |
| `accept_prepared` | builder | `phase`, `checkout` (the phase's checkout on the builder), `folders` (`HOME`, `TMPDIR`, `XDG_CACHE_HOME`, `XDG_CONFIG_HOME`, `GOCACHE`: acceptance-env-v1's folders there), `argv_prefix` (its wall's arguments up to `--`), `isolation` (its `Wall.Evidence`) |

- `start`, `started`, `output` and `exit` gain `phase`: empty (absent from the header) for the engine's command, so the
  engine's frames are byte for byte as before; the phase for an acceptance's command. An acceptance's `exit` names no
  `head`. A builder that refuses the acceptance answers `failed` with `stage: accept` (`head`, `checkout`, `wall`, or
  `draining` once its machine is going).
- serve relays `accept` from the run only once its lease is dispatched, and `accept_prepared` from the builder, by the
  same epoch rules as every dispatch frame (§3.6).
- The lease (`builderproto.Lease`) gains `Accept` and `RunPhase`. An acceptance's output goes to the command's own
  sinks at exit and is checked by byte count and SHA-256 against the exit, as the engine's (`client.go` `finish`); the
  lease's `Head` and `Output` stay the engine's.

### 15.3 On the builder (`internal/builder/accept.go`)

- **`accept`** is taken once the engine's command has ended (`accept`), or once the first phase is prepared
  (`accept_again`), each phase once; anything else breaks the protocol. **The head must be the one this builder
  brought back last** (the mirror's last applied head, which df-live-1 confirmed with `fetched`), else `failed` `head`.
- **The folder:** `<builds_root>/.accept-<sha256(run)>` (and `.accept-again-<sha256(run)>`), beside the run's folder,
  never in it, made new (0700) with `checkout`, `home`, `tmp`, `cache`, `config` and `go-build`. **Decision: a name
  starting with a dot**, which no run ID can (a run ID starts with a letter or digit), so it never meets a run's own
  folder; the run's staging (its `run` mark) marks it, so a restart removes one its runs marked and refuses any other
  ("not a builder"), as for run folders (§3.4).
- **The checkout:** `git clone --no-local --no-hardlinks --no-tags --no-checkout` of the dispatch's **shadow
  repository** (ABCP's own, outside the run folder, which holds exactly what was bundled to df-live-1, §12.3), with
  `transfer.fsckObjects`; then the run's branch made at the head, HEAD detached there (as a local acceptance's
  `git worktree add --detach` checkout), the remote removed, no alternates. **Decision: from the shadow, not the run's
  repository:** Git never runs in the build's repository outside a wall, and the shadow's objects are the ones that
  came back.
- **The wall** (`WallWorkspace.AcceptWall`, `Wall.Args`): the phase's folder writable at its own path (its `home`
  shown as the wall file's home, its `tmp` as `/tmp`), **the system, tools and libraries read-only, exactly as the
  engine's wall binds them**, and nothing else: no engine sign-in, sessions, Ralphex or its settings, read paths or
  plan. It is started once (`Wall.Check`); its evidence is a wall's as for the engine's.
  - **The tools stay read-only (Stream B's review asked about pnpm's store).** A per-run overlay of a tool folder needs
    bubblewrap's overlay options (`--overlay-src`, `--tmp-overlay`), which came after 0.9.0, the version on df-live-1
    and in the builder images: a first cut that used them was refused there (`bwrap: Unknown option --overlay-src`),
    so every acceptance fell back here. So a command that must write into a tool folder, as pnpm writing its shared
    store (`pnpm install --offline --store-dir …/store/v10`) or corepack its cache, **fails visibly on a builder**
    (its command's exit and stderr, `FAILED`), never silently. Such a template's acceptance would need a writable
    store of its own (in the checkout, or the phase's folder) before its runs are accepted on builders.
  - **Which runs that touches (§5.8's template): none today.** The development template
    (`deploy/local-integration/abcp-config/manifest-template-development.json`, profile `repo-c-development-v1`) names
    `executor: codex` and no engine lane: it builds with the server's own Codex sign-in. `BuilderCandidateOf` keeps a
    run with no engine lane local ("no engine lane"), and the pool's lanes are `claude-api` and `codex-api` only, so its
    runs never reach a builder and their acceptance stays on df-live-1, where the store is writable. It would matter
    only if that profile were moved to a pooled API-key lane.
- **Its commands** (`start` with the phase) are refused (`failed`, `stage: start`, `code: refused`, the dispatch kept)
  unless: of the phase under way (one phase at a time); the working folder in the phase's checkout; `argv[0]` a path the
  wall shows (in the phase's folder, the system, the tools or the libraries, or behind one of the system's links such
  as `/bin`; a bare name found on a `PATH` folder the wall shows) and never a Ralphex the builder holds, by its path or
  where it leads; the environment acceptance-env-v1's keys (`acceptance.EnvironmentKey`) and the Git reads' keys
  (`gitexec.Key`) alone, with its folders the phase's own; every `PATH` folder under a tool root here, as for the engine.
  So no engine key reaches an acceptance. Once the acceptance has begun, the engine's command never starts again. The
  engine's phase is unchanged: Ralphex only, in `<run>/repo`.
- **The command** runs with the same supervisor as the engine's (its process group, timeout, wait delay and output
  limit), its output streamed as it comes and counted at exit. A Spot notice stops it as it stops the engine's, and its
  exit says `moved`; a command after the notice is refused `draining`.
- **Release** removes the phase folders with the run's folder; the staging and its mark go only once all are gone.

### 15.4 On df-live-1 (`internal/run/builder_accept.go`, `internal/acceptance`)

- `acceptBranch` runs as before up to `BRANCH_ACCEPTANCE_PENDING`: `prepareAcceptanceTarget`'s checks on the product
  repository, `candidate-branch.json`, and the candidate's checkout here. **Decision: the local checkout is still made**
  (a `git worktree add`, cheap beside the acceptance): it keeps `candidate-branch.json` as it was and is the checkout
  the acceptance falls back to (§15.5).
- The acceptance then runs through `acceptOn`: `Accept` with the phase and the candidate's head, then the same
  `acceptance.Executor` with the lease's runner (`acceptance.PlacedRunner`) on a target whose repository is the
  builder's checkout. acceptance-env-v1 is the same keys and values, its five folders the builder's (`folders`), and the
  Git reads' `TMPDIR` the builder's too (df-live-1's may be no folder there).
- **The evidence** is the same files under the same names (`acceptance-command-NNN-{stdout,stderr}.log`,
  `acceptance-command-NNN.json`, `acceptance-git-*`, `acceptance-final-git.json`); only each `acceptance-command-NNN.json`
  gains `runs_on` (`kind: builder`, `instance_id`, `slot`, `dispatch_id`, `epoch`, `abcp_sha256`, `phase`, and
  `isolation`: the acceptance wall's evidence from `accept_prepared`). The Git reads'
  output is read back from local evidence as before. abcp run decides `BRANCH_ACCEPTED`, `FAILED` or
  `VALIDATION_UNAVAILABLE` exactly as before.
- **R5's second run** goes to the same builder (`accept_again`, a second folder, `-again` evidence), unless the first
  ran here.
- **A builder's refusal of one command** (an `argv[0]` its wall does not show, an environment it refuses) or output that
  is not what its exit counted ends the acceptance `VALIDATION_UNAVAILABLE` with the builder's words, visibly: such a
  command would fail on any builder, so it is not run again here.

### 15.5 A builder lost during acceptance

- **A lost builder** (its heartbeat, its connection, serve's relay ended or serve stopping: `ErrBuilderLost`) or a
  **move** (a Spot notice or the termination hook: `ErrBuilderMoved`) while an acceptance runs there, and **a builder
  that cannot prepare it** (`failed` at `accept`: another head, a checkout or wall not made), make the acceptance run
  again **from its start here**, with today's local runner, on the candidate's checkout here.
- **Never counted among the run's builder losses** (§13.2): no `RECOVERY_REQUIRED`, no `recovery` note, nothing in
  `InterruptionOf`. An old epoch's frames are refused stale as before.
- **Evidence is never written twice under one name:** when the builder wrote any evidence before it was lost, the
  acceptance here names its own beside it with `-local` before the extension (`-again-local` for R5's second run);
  otherwise under the usual names. What the builder wrote stays among the ending's evidence.
- **The ending says why** in `acceptance_local_after`: `BUILDER_LOST` (lost or moved) or `BUILDER_PREPARE_FAILED`.

### 15.6 Log lines

- the builder: `abcp builder dispatch <8 hex> accepting run= phase=` (once per phase), `... did not prepare its <phase>:
  <why>`, `... refused an acceptance command: <why>` (never a value of the environment);
- serve: the ready line's `accept_on_builders=`.

### 15.7 Tests

- Unit: the new frames' round trip, an engine's frames naming no phase, a body or an unknown field on `accept` refused;
  the client's `Accept` and `RunPhase` through serve's relay (the phase on every frame, the output to its own sinks and
  counted, an exit naming a head or output not counted refused, a phase never prepared refused, a refused accept);
  the builder: an acceptance in a fresh checkout beside the run's folder at the candidate head, detached, with its
  folders, R5's second folder, both gone at release; another head refused; a working folder outside the checkout, one
  that climbs out, Ralphex in an acceptance phase or with no phase once acceptance began, a phase not under way, a tool
  the wall does not show, a name on no folder it shows, the lane's key, the engine's home, a home outside the phase and
  a `PATH` folder it lacks each refused, the dispatch going on; an acceptance folder removed at restart only with its
  run's mark; a Spot notice stopping an acceptance command (`moved`), the next refused `draining`; the acceptance's placed runner (its folders, the Git reads' `TMPDIR`, `runs_on`, the names, the
  `-local` names); `gitexec.Key`; the pool file's `accept_on_builders` without dispatch refused and the ready line;
  `--builder-accept` given to every launched run only with the setting and the socket; `abcp run --builder-accept`
  without the socket refused.
- In one process (serve, a builder whose folders are a double, abcp run's Runner): a run on the builder accepted from
  acceptance that ran in the builder's acceptance checkout while its lease was held, evidence named as a local
  acceptance's (compared with the same run's acceptance here with the setting off), the builder named in each command's
  metadata only, the lane's key in no acceptance evidence and no acceptance command's environment; a failing required
  command `FAILED`; the setting off leaving acceptance here; a builder lost mid-acceptance (after its first command
  wrote its evidence) making the acceptance run again here, accepted, `acceptance_local_after: BUILDER_LOST`, no loss
  counted, both runs' evidence kept under their names; R5's second run on the same builder in a folder of its own.
- Two processes (the real `abcp builder`, bubblewrap): an acceptance command in the acceptance's own wall, the build's
  work in its checkout, the run's folder, the engine's sign-in, Ralphex's settings and the lane's key not in it, and a
  write into a tool folder failing inside the wall (read-only) with the shared folder unchanged afterwards; the run is
  accepted. Skipped where bubblewrap is not installed, as the other two-process tests.

### 15.8 Left for review, and for later

- **A writable store for a template whose acceptance writes into a tool folder**, should one ever be dispatched (above):
  a later change, with the template's own store, or overlays once the hosts' bubblewrap has them.
- **The local acceptance is still unwalled** (Stream B's review): walling it the same way is a later step.
- **Room on a builder:** an acceptance adds a second checkout and its `node_modules` per slot, and holds the lease
  longer; the QA batch records each builder's free memory and disk.

## 16. PR 6 as built: open-model runs on builders

The owner, 2026-11-30: "Build it, then 20 on DeepSeek" (asked whether to put DeepSeek on the builders, which needs this code,
before a 20-build scale test). Before this PR an open-model run (an `executor.provider`, such as DeepSeek through Codex) never
reserved: `internal/run/run.go` dispatched only when `openModel == nil && openModelUnavailable == nil`, and
`BuilderCandidateOf` answered "an open-model engine". The reason was the relay: `openmodel.Begin` serves a per-build
`http.Server` on df-live-1's `127.0.0.1` (the chat-completions bridge and the model's compat fixes), and the engine's Codex
home names it (`base_url`), which a builder cannot reach.

What the code does, with Stream B's review of the design folded in (relay placement, version skew, the model's ceiling, the
capacity signal, a token per relay, the relay log's cap). Everything stays behind the pool file's `open_models`, empty by
default: without it, no open-model run reserves, and every other run is as before, byte for byte.

### 16.1 What stays on df-live-1, in `abcp run`

Everything that decides or limits: reading the provider key (`ReadKey`, the owner-only key file never leaves df-live-1),
**the model slot**, the preflight against `<base>/models`, the `on_unavailable` decision, the evidence, and where the
sessions land (`<codex_home>/runs/<run>`, read by the usage collector).

- **The model slot** is `AcquireNumberedSlot`'s flock of `slot-<n>.lock` in **`<codex_home>/slots/<model>/`** on df-live-1,
  so `max_concurrent_builds` holds across every run, local or on a builder, and across every profile with the same
  `codex_home`: the three DeepSeek templates (`manifest-template-open-deepseek[-lean|-max].json`) all name
  `/home/devagent/.codex/lanes/deepseek`, so the cap is per model across those profiles, not per profile.
- **Order:** the model slot is taken (and the preflight asked) **before** a builder is reserved, so a run waiting for its
  model never holds a builder slot, and never asks serve: it is not counted in `GET /v1/capacity`'s
  `waiting_for_builder` (`BuildsWaitingForBuilder`) or any other scale-out signal while it waits (Stream B's point 4;
  `TestASecondRunWaitsForTheModelBeforeItReservesABuilder`). It is released after each attempt, as before.
- **`StartOptions.DeferRelay`:** `abcp run` with a builder dispatch readies its engine with the relay deferred: the key,
  the slot, the preflight and the home as before, but no relay serves yet and `config.toml` names the provider's own
  `base_url`, a placeholder that never runs. Once the run knows where its engine runs (after the dispatch loop, since a
  recovery or a busy refusal can move a run between a builder and df-live-1), a run here calls `Start.StartRelay()`,
  which serves the relay and rewrites the build's `config.toml` to name it, exactly as an undeferred build's; a run on a
  builder calls `Start.OnBuilder(...)` with what the builder made (16.2). A runner without a builder dispatch never
  defers: its open-model runs are as before. The open-model start evidence is written after that decision
  (`Runner.openModelEvidence`; `applyOpenModel` now only sets the invocation).
- **R3 and PR 4:** an attempt again (R3's fresh attempt, also on the builder that holds the run's folder) and a recovery
  (`slotAgain`, after a lost or moved builder or a relay that ended) take the model slot again, with its preflight,
  before they reserve or reuse a builder, as the first attempt does (`takeModelAgain`). A provider that cannot start the
  build then fails the attempt as it would here; one that is unavailable with `on_unavailable: fallback` starts the
  attempt on the fallback here, and **a fallback decided while a builder is held gives the builder back** (R3: the
  builder released, a local slot taken).
- **Fallback stays local:** a run whose provider was unavailable when it started runs the controller's own Codex sign-in,
  which never goes to a builder: it asks serve nothing.

### 16.2 What moves to the builder

The relay and the Codex home files, nothing else.

- **`Dispatch.OpenModel`** (`builderproto.OpenModelSpec`): `provider` (`OpenModelProvider`: `id`, `base_url`, `wire_api`,
  `models`, `request_max_retries`, `stream_max_retries`, `relay`), `model`, `config_sha256`, `catalog_sha256`.
  - **As built, the provider is a wire type of its own** with the public fields only, not `openmodel.Provider`: no
    `key_file`, no `codex_home`, no start policy (queue timeout, preflight, fallback); strict decoding refuses a dispatch
    naming any of them. The builder checks it with `Provider.ValidatePublic()` (a manifest's checks without the key file
    and the home), the model must be one of its models, and a `sign_in` beside it is refused.
  - **The dispatch carries no engine settings file** (as built; the design had `validate` accept `model-catalog.json`
    beside `config.toml`): an open-model dispatch naming any `engine_settings` file, `config.toml` or the catalog, is
    refused, so the builder is the only writer of the engine home. `config_sha256` is the SHA-256 of the `config.toml`
    df-live-1 wrote in the run's engine home with the provider's own `base_url`, `catalog_sha256` the catalog's (empty
    without one). The builder makes the same placeholder with `openmodel.CodexHomeFiles` and refuses a dispatch whose
    bytes it would not make (another `abcp`): the bytes are df-live-1's but for the relay's address. Codex's session
    folder must be `engine-home/sessions`.
- **In `dispatch.prepare()`**, before the folder is made, the builder starts `openmodel.StartRelay` **in the `abcp builder`
  process, beside the wall and never inside it** (Stream B's point 1), on its own `127.0.0.1:0`. The wall keeps the host's
  network (`docs/plans/build-isolation.md`, phase 1), so the engine reaches it; nothing else on the network does. It then writes `config.toml` and
  `model-catalog.json` into the fresh engine home (staged files that `MakeFolder` writes new), naming its relay, and
  answers in `prepared` `open_model: {relay_address, config_sha256, catalog_sha256}` (`PreparedOpenModel`; the address is
  `127.0.0.1:<port>`, never the token). R3's attempt answers the same again. A provider without `relay` dispatches too: no
  relay, and `config.toml` names the provider (the builder needs its own route there).
- **A token per relay** (Stream B's point 5, on df-live-1 and on builders, since it is cheap and safe on both): each relay
  serves under a random path token of its own, `base_url = http://127.0.0.1:<port>/<32 hex>/v1`, and refuses any request
  without it (`404 abcp_relay_path`, logged `error=token` with no path), so two slots of one builder, or df-live-1's
  builds, cannot use each other's relay by finding its port. The token is in the build's own `config.toml` only: the
  relay's lines name the path without it, the evidence the address alone, and no log holds it.
- **The relay is closed** at release, on a stale lease, on a move (PR 4: once the moved command stopped, or at once when
  none runs), when the acceptance takes the lease (PR 5), and when the prepare fails: the engine never runs again after
  that. R3's attempt keeps it.
- **Its log** is `<staging>/relay/relay.log` (0600, made new), outside the run folder, **capped at 4 MiB**
  (`builderproto.MaxRelayLogBytes`, Stream B's point 6): past it each line is dropped and counted, never moved aside (no
  rotation on the builder), and the count is logged once when the relay closes (`abcp builder dispatch <8 hex> relay log
  capped at 4194304 bytes: N lines dropped`). Once the engine has ended, the builder waits (at most 5 s,
  `Relay.Quiet`) until its relay serves no request, so the last request's line is in the log before the last pass reads
  it. It comes back with the existing bring-back as appends of the new kind
  `relay` (one name, `relay.log`) to **`<codex_home>/relay-logs/<run>.log`** on df-live-1 (`relay-logs` 0700, the file
  0600), which no build is shown (its `usage=lost` lines matter to metering). It is one file per run: a later dispatch's
  log (a recovery on another builder) is appended after what the earlier ones left, its appends checked at its own
  offsets.
- **The evidence** (`EXECUTION_STARTING`'s `open_model`) is the provider's as before, with `relay: {address, upstream,
  compat, log, on: "builder"}` naming the builder's relay and the mirrored log, and `codex_config_sha256` the builder's
  `config.toml`; `codex_home` is the engine home's path, the same on both machines.

### 16.3 How the key travels

Unchanged from the API-key lanes: as the provider's `<ID>_API_KEY` (`DEEPSEEK_API_KEY`) in the `start` frame's
environment, in memory only, never logged or written on the builder. `checkStart` requires it once, not empty, for an
open-model dispatch and refuses `OPENAI_API_KEY` beside it (the refusal names the variable, never a value); there is no
`auth.json`. The relay never reads or adds a key (Codex's own `Authorization` header passes through), as before.

### 16.4 Admission and the pool file

- **`Reserve` gains `provider` and `model`** (an open-model run's, its `lane` then empty; serve closes a reserve naming a
  lane and an open model, or names that are none). **The pool file gains `open_models`**: `["deepseek/deepseek-flash",
  ...]`, each `<provider id>/<model name>` once, at most 64, read strictly; empty by default. `lanes` is unchanged. serve
  dispatches an open-model run only for a pair `open_models` names (else **`no_builder` `open_model`**, a new reason that
  holds for the run's life, `builderproto.PermanentNoBuilder`), then by `dispatch_tasks` and `dispatch_accounts` as a
  lane run. serve's ready line names `open_models=N`.
- **Version skew** (Stream B's point 2): builders running when ABCP restarts keep the old `abcp`, whose strict decoding
  of a dispatch with `open_model` would fail the build. So **`hello` gains `open_models: true`**, which this `abcp builder`
  sends, and serve reserves an open-model run only on a builder that sent it (registered line: `open_models=true`). With
  none free that does, serve answers `all_busy`, as for a busy pool: the run waits or goes local, never fails, and counts
  as waiting for a builder so the pool scales out with new builders. A lane run takes any builder, as before.
- **serve checks a dispatch's engine:** an open-model run's dispatch must name the provider and model it reserved with, and
  a lane run's none; otherwise serve closes the run's relay (`its dispatch names another engine than it reserved with`)
  and nothing reaches the builder.
- **`BuilderCandidateOf`** answers an open-model run as a candidate with `Provider` and `Model` (no lane, no sign-in);
  `Dispatches` takes a `builderpool.Candidate` (lane or open model, account, task), and so do `GET /v1/capacity`'s
  `builderEligible` and `prefer_builder`; `PooledRalphex(lanes, open_models)` also answers the Ralphex of every profile
  whose provider offers a model `open_models` names (a run may pick any model its profile's choices allow).

### 16.5 The model's own cap (configuration, not this PR)

- **The code's ceiling is now 32** (`openmodel.MaxConcurrentBuildsLimit`, was 8: Stream B's point 3), for
  `max_concurrent_builds` and `AcquireNumberedSlot`.
- Every DeepSeek model in the live profiles has `max_concurrent_builds: 1` (deepseek-flash and deepseek-v4-pro, in
  `manifest-template-open-deepseek[-lean|-max].json`), and their slots are `<codex_home>/slots/<model>/` under the one
  `codex_home` they share (`/home/devagent/.codex/lanes/deepseek`), so today one DeepSeek Flash build runs at a time on all
  of df-live-1 and its builders, whichever profile it is for, and the rest wait up to `queue_timeout` (20m), then fail
  `OPEN_MODEL_ENGINE_UNAVAILABLE` (or start on their fallback). DeepSeek's own page (Rate Limit & Isolation, read
  2026-11-30) gives each account a concurrency of 2500 requests for deepseek-flash and 500 for deepseek-v4-pro, with HTTP
  429 beyond; a build sends one request at a time.
- **For the 20-build test** the cap must be at least 20 (or `queue_timeout` long enough for the waiting builds): with 20
  builds and a lower cap, the ones waiting past 20 minutes time out. Raising both models' caps (to 20 or more, at most 32)
  is a profile change with ABCP's restart, on the owner's word; without it, builders change nothing for DeepSeek, and a
  20-build test would mostly wait for the one slot.

### 16.6 Tests

- **openmodel:** a deferred relay serves nothing and names the provider's `base_url`, then `StartRelay` serves it and
  rewrites `config.toml`; `CodexHomeFiles` are `UseHome`'s bytes; a build on a builder records the builder's relay, and
  `StartRelay` refuses it; the capped log drops and counts past its cap and is never moved aside; the relay is quiet only
  once each request's line is logged; a build slot released from two goroutines is released once; the relay refuses a
  request without its token or with another, and never logs either; 32 builds of a model at once, 33 refused (in
  validation and in the slots); `ValidatePublic`.
- **builderproto:** strict round trips of `hello`'s `open_models`, `reserve`'s `provider` and `model`, `dispatch`'s
  `open_model`, `prepared`'s `open_model` and the `relay` append; frames without them name none of them; a provider's
  `key_file`, `codex_home`, start policy or any unknown field never decodes; the largest provider a manifest may name fits
  a header.
- **builderpool:** `open_models` read strictly; an open-model run reserves only for a named pair (`open_model` otherwise)
  and only on a builder that says it takes open models (`all_busy` otherwise, counted as asking); a lane run takes any;
  `Dispatches` with a candidate, limited by `dispatch_tasks` as a lane run; a dispatch naming another engine than its
  reserve is not relayed.
- **builder:** an open-model dispatch serves its relay on 127.0.0.1 under a token, writes `config.toml` and the catalog
  (UseHome's bytes but for the relay), answers them in `prepared`, applies the fix and passes Codex's key, sends its log
  back as `relay` appends without the token, keeps the key off its disk and out of its log, and closes the relay at
  release; refused: a sign-in beside it, an unknown model, an engine settings file (`config.toml` or the catalog), a
  digest that is none, a provider a manifest could not name, Claude's session folder, a Codex home of other bytes (at
  prepare); `start` without the key, with it empty or twice, or with `OPENAI_API_KEY`; the relay closed on stale, move
  and acceptance, kept by R3's attempt.
- **run (in one process: serve, a builder whose folders are a double, abcp run's Runner, a fake provider):** the run on
  the builder with the model's slot held while its command runs there and given back after, the key only in the `start`
  frame (no file of either machine, no log), `base_url` the builder's relay under its token, the fix applied, the relay
  log and the session log mirrored, the evidence naming the builder's relay; a pair `open_models` does not name asks once
  and stays local; a fallback stays local, preferring a builder or not; R3 on the builder takes the slot again (a second
  preflight) through the same dispatch and relay; a fallback at R3 gives the builder back; PR 4's recovery takes the
  slot again before it reserves the next builder, whose relay log follows the first's in the run's one file; with a cap
  of 1, a second run waits for the model before it reserves, never asks serve and never counts as waiting for a builder;
  `BuilderCandidateOf` answers an open-model run; a run here with a builder dispatch starts its deferred relay here; the
  mirror's `relay` appends.
- **runadmission:** `PooledRalphex` with lanes and open models.
- **Two processes** (`TestARealBuilderServesAnOpenModelRunsRelayBesideItsWall`, the real `abcp builder`, bubblewrap):
  the engine inside its wall reaches the builder process's relay at the address its Codex home names and, through it,
  the fake provider; the key on none of the builder's folders; accepted. It skips where bubblewrap is not installed, as
  the other two-process tests; run it on the VPS, then a real Codex through the builder's relay (`ABCP_TEST_CODEX`), then
  one QA DeepSeek build on a builder on live before the 20.

### 16.7 Rollout

1. Merged and ABCP restarted on the owner's word (each Repo B merge and restart is his); `open_models` empty, so the
   restart changes nothing.
2. **Stream B syncs the new `abcp` to the builders and refreshes or scales in the builders still on the old one** before
   `open_models` is set: serve never gives an open-model run to a builder whose hello does not say `open_models`, but the
   pool should hold capable builders before the 20 builds start.
3. The pool file names the DeepSeek pairs (`deepseek/deepseek-flash`, and `deepseek/deepseek-v4-pro` if wanted), and the
   caps are raised (16.5, his word), with one ABCP restart.
4. One QA build proves it on a builder; then the 20-build scale test runs on DeepSeek Flash.
