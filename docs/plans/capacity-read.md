# The capacity read: slots taken, builds waiting, and the slots

Date: 2026-11-29

Exact base: `e18f30d` (PR #215)

Status: **draft, not yet live**. It takes effect at an ABCP restart once merged. Repo C design notes `AWS_TELEMETRY.md`
§3.3 and `BUILDER_POOL.md` §4.

## Why

Repo C wants a gauge of builds waiting and running, in CloudWatch and Grafana, read about once a minute, and later the
product's line capacity. Today the only way to know is to list every run (`GET /v1/runs` gives no state) and read each
one (`GET /v1/runs/{run}`): one ledger read per run, about 500 on the live host, most of them ended. And `GET /v1/runs`
says nothing of an admission queued for a passing cause, which is not a run yet.

## What ABCP answers

`GET /v1/capacity`, for any authenticated principal, as `GET /v1/runs`: no body, no query. Any other method answers
`405 method_not_allowed`. Without an admission profile file (no build is launched) the route answers
`501 unsupported_capability`. A count that cannot be taken answers `503 capacity_unavailable`, retryable: among others
while a product repository's slot folder has not been found yet (below).

```json
{"schema_version":1,"at":"2026-11-29T10:00:00Z","slots":{"local":8,"builders":0},
 "running":4,"waiting_for_slot":2,"queued_for_cause":0,"oldest_wait_seconds":740,"unknown":0,
 "repositories":[
  {"key":"<sha256 of the product's identity>","slots":4,"running":4,"waiting_for_slot":2,
   "queued_for_cause":0,"oldest_wait_seconds":740,"unknown":0},
  {"key":"<sha256 of the development repository's identity>","slots":4,"running":0,"waiting_for_slot":0,
   "queued_for_cause":0,"oldest_wait_seconds":0,"unknown":0}]}
```

| Field | What it is |
|---|---|
| `at` | when the counts were taken (UTC, to the second); an answer is kept for at most 5 seconds |
| `slots.local` | every run slot of this host: `abcp serve --parallel-runs` for each product repository the profiles build in |
| `slots.builders` | the slots of the registered builders not draining that ANY build may use; 0 without the builder pool, and while its dispatch is off or limited (`dispatch_tasks` or `dispatch_accounts` names anything), so a build's estimate never counts a builder slot it could not take (builder pool PR 3, below) |
| `running` | run slots held now; `slots.local - running` slots are free |
| `waiting_for_slot` | live runs without a slot that take one next |
| `queued_for_cause` | admissions queued for a passing cause, not launched yet |
| `oldest_wait_seconds` | age of the oldest run waiting for a slot or queued for a cause; 0 when none |
| `unknown` | live runs without a slot, and queue entries, whose state could not be read |
| `repositories` | the same counts for each product repository the profiles build in, sorted by `key` |

**One repository, one line.** Each product repository has its own run slots, and a build of one cannot use another's.
On the live host the profiles build in two: 58 profiles in `product-repo` and 1 in `development-repo`. With
`--parallel-runs 4`, `slots.local` is 8 while the product's line is 4. The product's line capacity is the product
repository's entry, and df-capacity reads that entry, not the totals.

**The key** is the repository's identity digest: the SHA-256 of the profile's `repository_identity`
(`runtimecatalog.RepositoryIdentityDigest`), the same `repository_identity_digest` a run's registration records and
`GET /v1/runs` already answers. Never a path.

**With the builder pool (PR 3, `docs/plans/builder-pool-protocol.md` §12),** and only then, the answer has three more
fields, and each repository one; without the pool it is exactly as above:

```json
{"slots":{"local":8,"builders":0}, "waiting_for_builder":1, "oldest_builder_wait_seconds":360,
 "builders":{"registered":3,"draining":1,"slots":6,"running":1,"free":3},
 "repositories":[{"key":"...", "waiting_for_builder":1}]}
```

| Field | What it is |
|---|---|
| `waiting_for_builder` | the builds waiting for a slot that a builder could take now and that asked serve for one in the last 5 s and were told none is free: the pool's dispatch is on, the run's lane is one of its `lanes`, and its product task is in `dispatch_tasks` or its delegated actor in `dispatch_accounts`, or neither names anything. Stream B's scaling signal. Since builder pool PR 4 a resumed build asks too, and so does one whose builder was lost or moved, waiting at the `RECOVERY_REQUIRED` it recorded itself (`builder-recovery`) to be dispatched again; a local fresh attempt waits for a local slot only and is not counted |
| `oldest_builder_wait_seconds` | age of the oldest of those; 0 when none |
| `builders.registered`, `builders.draining` | the builders connected, and those of them draining (a notice of termination, or serve's drain) |
| `builders.slots` | every registered builder's slots, whatever dispatch's limit: what Stream B's metrics read |
| `builders.running` | the builder slots held by runs; never added to `running`, which stays this host's slots |
| `builders.free` | the free slots of the builders not draining |
| `repositories[].waiting_for_builder` | the repository's share of `waiting_for_builder` |

A run holding a builder slot is never `waiting_for_slot`. During the QA-only phase (`dispatch_tasks` names QA's task)
`slots.builders` is 0 and `builders.slots` is every builder's; once dispatch is open, `slots.builders` is the slots of
the builders not draining.

A repository's `slots` and `running` add up to the totals'. Its other counts are at most the totals': the totals also
count what belongs to no repository of the profiles, a run registered for another repository, a queue entry whose
binding cannot be read, or an unreadable run whose registration cannot be read either.

## Where each number comes from

**Slots.** A run holds its slot as an exclusive `flock` on a slot file, `abcp-ralphex-slots/slot-<n>.lock` in its
repository's Git common directory, from before its setup until its builder exits (`internal/run`, `Runner.Run`).
Each repository's slot folder is found as a run finds it (`git rev-parse --git-common-dir`), but never at `abcp
serve`'s start: at the first count, and again at each count while it is not found. A search has 3 seconds and runs
apart from the count, so a hung Git (a stalled mount) costs a count at most those 3 seconds, and a later count never
starts a second search while one runs; Git is killed when its time ends. Until every repository's folder is found the
route answers `503 capacity_unavailable`. Each repository has `--parallel-runs` slots, and `slots.local` adds them up.
Each count reads the kernel's lock table, `/proc/locks`, and stats each slot file: a slot is held when the table has a
granted `FLOCK WRITE` on its file. The table names a file by its filesystem's device (`major:minor`, in
hexadecimal) and inode, which is the device `stat` gives on most filesystems (ext4 and XFS among them). A filesystem
that gives `stat` another device (btrfs, some overlays) is checked through the lock's holder instead: the holder has a
descriptor of that slot file whose `/proc/<pid>/fdinfo` shows the flock. A request still waiting for a flock is not a
lock held, and a slot file not made yet is free. No lock is taken and no slot file is opened.

So `running` is the slots held, whatever the ledgers say, and `running` plus the free slots is always `slots.local`,
in all and for each repository.
A new build that took its slot in `RUN_CREATED` and waits for the setup lease, checks its authority or clones its
repository is running; so is a resumed build or a fresh attempt setting up with its slot.

**Which runs may wait.** A run that has not ended has an owner: `abcp run` installs an owner record in the runtime
catalog (`active/<run>.json`, `ActiveOwnerLeaseV1`) when it registers, before its first event, and retires it when it
ends. The record names the owner's exact process, so an owner that died (an interrupted run) is told apart from a live
one. The count lists the records that are not retired and keeps the runs whose owner process lives. A live run whose
process holds a slot (its PID is a slot lock's holder in the table) is counted in `running`, in the repository of that
slot, and not read. A run that ended is never opened. A live run without a slot counts in the repository its
registration names (`repository_identity_digest`, which the read model gives with its state; for a run whose ledger
cannot be read, its registration is read alone).

The other places looked at do not know: the admission controller keeps nothing in memory of the runs it launched (it
starts each one and lets it go), and the read model keeps no cache (every read is a fresh ledger read).

**Whether a live run without a slot waits.** Its ledger, read as the read model reads it for `GET /v1/runs/{run}`,
with all its checks, but without the ledger's lock (below). A run asks for its slot in the state it is in at that
moment:

- a new build in `RUN_CREATED`;
- a build resumed after a human decision in `AUTHORITY_VALIDATED`, entered from the decision;
- a build resumed after an interruption in `RECOVERY_REQUIRED`;
- a build whose builder machine was lost or moved, in the `RECOVERY_REQUIRED` it recorded itself (source
  `builder-recovery`, builder pool PR 4), until it is dispatched again;
- a build's fresh attempt in `RETRYING`.

Without a slot in one of those, it waits. It does not wait when it is past its slot: `AUTHORITY_VALIDATED` entered from
`RUN_CREATED` (an exact edit lets its slot go before acceptance), `EXECUTION_STARTING` or `IMPLEMENTING` (its builder
exited and let the slot go), a later state, or `RECOVERY_REQUIRED` that its own builder adapter (`ralphex-adapter`)
recorded after its owner was installed (the run is being stopped and is about to exit). A live run whose ledger cannot be read, or whose state
this binary does not know, is counted as **unknown**, never as waiting. For the moment between its registration and its
first event, a new run reads so too.

**Queued for a cause.** The admission queue's entries (`admissions/queued/<run>.json`, `AdmissionQueueEntryV1`) in state
`QUEUED`, each in the repository of its frozen admission binding. An expired entry is not counted. An entry whose run
has registered and lives is left to the run (its entry goes at the queue's next pass). An entry that cannot be read
counts as unknown.

**Oldest wait.** From timestamps ABCP already records. For a waiting run, the later of when it entered its state (the
`RUN_CREATED` event, or the transition into the state) and when its owner record was written (the record is replaced
whole at each write, so its file time is its owner's install): a build resumed after a long stop waits from its resume,
not from its stop, whose time its ledger keeps. For a queued admission, its `queued_since`.

## What it costs

- **Per count:** the catalog's owner records are read once each, under the catalog's own lock, as every catalog read
  takes it. With 500 records that is about 15 ms on a test machine, where one page of `GET /v1/runs` takes about
  40 ms. Then one read of `/proc/locks` and a `stat` of each slot file; then the registration and ledger of each live
  run without a slot, one at a time: a few, and never more than 256, the catalog's ceiling of live owners. Then the
  queue's folder, which is usually empty.
- **At most once every 5 seconds:** an answer is kept for 5 seconds, and concurrent requests share one count. A count
  that fails is kept as that failure (`503`) for 5 seconds too, so a slow catalog is asked once every 5 seconds, not by
  every request.
- **Apart from the request:** a count runs under a context of its own, not the request's, with 10 seconds to finish. A
  request that ends cannot cut a count short and leave runs it did not read counted as unknown; a count that runs out of
  its time gives no answer.
- **Never at serve's start:** setting the read up runs no Git and reads nothing.
- **No lock a run needs while it builds.** Slots are read from the kernel's lock table, never by trying a slot. A run's
  ledger is read as its whole lines, without the lock the run takes to append to it: the ledger only grows, by whole
  lines, so a line still being written is left out and what is read is the ledger as it was a moment before. The count
  does not use the service root's shared snapshot slots either, and never touches the repository's setup lease or a
  launch lock. The catalog's lock, which a run takes only to register at its start and retire at its end (waiting up to
  2 seconds), is held as briefly as for any catalog read.
- **Read only:** nothing is written and no file is made (the catalog's lock-time recovery of a write a crash
  interrupted is its own, as at every catalog read).

## Limits

- A build that waits for its open-model provider's build slot (`openmodel.Begin`, before it asks for its local slot)
  counts as waiting for a slot: the ledger and the lock table cannot tell that wait from the other. More builders would
  not help it.
- A run admitted directly is counted nowhere for the second or two between its launch and its registration.
- A run in the shared checkout (one with no worktree: none that `abcp serve` launches, only a run started by hand) holds
  every slot, so it counts as `slots.local` slots running.
- A slot held by a process that is not a registered run's owner (an `abcp run` started by hand without
  `--service-root`) counts as running and its run is never read.
- A count can run past its 10 seconds by one wait for the catalog's lock (at most 2 seconds), since a catalog read
  (`OwnerLeases`, `ReadRun`) waits for the lock without the count's context.

## What stays the same

- `GET /v1/capabilities` is unchanged, since Repo C reads it strictly. Repo C learns that ABCP answers capacity from the
  route itself: an older ABCP answers it 404.
- Admission, the queue, the catalog's records, ledgers, run slots and their checks are unchanged. Read methods are
  added: the catalog's `OwnerLeases`, the read-only ledger's `WholeLines`, the admission controller's `Repositories`
  and `QueuedAdmissions`, and the run package's `RunSlotDirectory` (whose Git ends with its context) and
  `RunSlotPaths`.

## Tests

- HTTP boundary (`internal/serviceapi`): routed and authenticated like `GET /v1/runs` (any principal), the exact JSON
  shape, `405` on `POST`, `PUT`, `DELETE` and `PATCH`, `400` on a query or a body, `501` without a reader, `503` that
  does not repeat the failure's text, `500` for an answer that does not check (more slots running than there are,
  among others).
- Counting (`internal/capacity`): a burst of three new builds holding their three slots in `RUN_CREATED` and setup
  counts three running and a fourth waiting; slot holders running whatever their ledger and never read; waiting,
  resumed and retried runs without a slot; runs past their slot, being stopped, finished, paused or ended not waiting;
  unknown; a dead owner's run; queued, and a queued run that registered counted once; the oldest wait, and a resume
  after a three-hour stop waiting from its resume; a request cancelled after the second of three ledger reads still
  counts all three and its answer is kept; a count out of its time gives no answer; the answer kept for less than 5
  seconds and counted again at 5, and a failed count kept as that failure for 5 seconds; two repositories, each with its
  own numbers sorted by key, and what belongs to neither in the totals only; a slot folder search that hangs answers
  `ErrSlotsUnresolved` within its time and is not started twice, one that fails is tried again, and once found it is not
  searched again; no answer without the owners, the lock table or the queue, or when two repositories share slots.
- Slots (`internal/capacity`, Linux): flocked slot files read from the real `/proc/locks`, a free one and one not made
  yet; a waiting request, a shared flock and a POSIX lock are not a slot held; a device the table names otherwise is
  confirmed by the holder's `fdinfo`, or not; a line that does not parse, a missing table and a slot that is a symbolic
  link give no answer; device numbers split as the C library splits them.
- No lock a run needs (`cmd/abcp`): with a real catalog, ledger, repository and live owner process, while three builds
  hold the three slots, the run holds the setup lease, its launch lock, its run-transition lock and its ledger's lock,
  and every shared snapshot slot is held, the count answers at once with three running and the run's ledger read
  without waiting. (Checked by hand: with the ledger read under its lock instead, it waits 2 seconds and counts the run
  unknown.) A run whose own process holds its slot runs until that process is gone. With a `git` that hangs, setting
  the read up answers at once, the route answers `503 capacity_unavailable` within 3 seconds, and once Git answers the
  same reader counts.
- `OwnerLeases` lists ACTIVE and CLOSING owners in run order with when their record was written, not retired ones, and
  fails closed on a record that does not check; `WholeLines` reads under a held lock and leaves out half a line;
  `QueuedAdmissions` lists queued entries with their repository, not expired ones, counts an unreadable one and writes
  nothing; `Repositories` names the profiles' repository once, with the digest its runs register.

## Rollout

Merge on the owner's word, then restart `abcp serve` at a moment no build is executing. Check: `GET /v1/capacity`
answers two repositories, the product's with `slots` equal to `--parallel-runs` and `running` matching the builds the
operator sees holding a slot, and `slots.local` their sum; `GET /v1/capabilities` answers as before.
