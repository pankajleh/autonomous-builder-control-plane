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
`405 method_not_allowed`. Without an admission profile file (no build is launched), or when a product repository's slot
folder cannot be found at start, the route answers `501 unsupported_capability`; a count that cannot be taken answers
`503 capacity_unavailable`, retryable.

```json
{"schema_version":1,"at":"2026-11-29T10:00:00Z","slots":{"local":3,"builders":0},
 "running":2,"waiting_for_slot":1,"queued_for_cause":0,"oldest_wait_seconds":740,"unknown":0}
```

| Field | What it is |
|---|---|
| `at` | when the counts were taken (UTC, to the second); an answer is kept for at most 5 seconds |
| `slots.local` | every run slot of this host: `abcp serve --parallel-runs` for each product repository the profiles build in |
| `slots.builders` | always 0: there are no builder hosts yet |
| `running` | run slots held now; `slots.local - running` slots are free |
| `waiting_for_slot` | live runs without a slot that take one next |
| `queued_for_cause` | admissions queued for a passing cause, not launched yet |
| `oldest_wait_seconds` | age of the oldest run waiting for a slot or queued for a cause; 0 when none |
| `unknown` | live runs without a slot, and queue entries, whose state could not be read |

## Where each number comes from

**Slots.** A run holds its slot as an exclusive `flock` on a slot file, `abcp-ralphex-slots/slot-<n>.lock` in its
repository's Git common directory, from before its setup until its builder exits (`internal/run`, `Runner.Run`).
`abcp serve` finds each product repository's slot folder at its start, as a run finds it (`git rev-parse
--git-common-dir`), and `slots.local` is `--parallel-runs` times the number of repositories. Each count reads the
kernel's lock table, `/proc/locks`, and stats each slot file: a slot is held when the table has a granted `FLOCK WRITE`
on its file. The table names a file by its filesystem's device (`major:minor`, in
hexadecimal) and inode, which is the device `stat` gives on most filesystems (ext4 and XFS among them). A filesystem
that gives `stat` another device (btrfs, some overlays) is checked through the lock's holder instead: the holder has a
descriptor of that slot file whose `/proc/<pid>/fdinfo` shows the flock. A request still waiting for a flock is not a
lock held, and a slot file not made yet is free. No lock is taken and no slot file is opened.

So `running` is the slots held, whatever the ledgers say, and `running` plus the free slots is always `slots.local`.
A new build that took its slot in `RUN_CREATED` and waits for the setup lease, checks its authority or clones its
repository is running; so is a resumed build or a fresh attempt setting up with its slot.

**Which runs may wait.** A run that has not ended has an owner: `abcp run` installs an owner record in the runtime
catalog (`active/<run>.json`, `ActiveOwnerLeaseV1`) when it registers, before its first event, and retires it when it
ends. The record names the owner's exact process, so an owner that died (an interrupted run) is told apart from a live
one. The count lists the records that are not retired and keeps the runs whose owner process lives. A live run whose
process holds a slot (its PID is a slot lock's holder in the table) is counted in `running` and not read. A run that
ended is never opened.

The other places looked at do not know: the admission controller keeps nothing in memory of the runs it launched (it
starts each one and lets it go), and the read model keeps no cache (every read is a fresh ledger read).

**Whether a live run without a slot waits.** Its ledger, read as the read model reads it for `GET /v1/runs/{run}`,
with all its checks, but without the ledger's lock (below). A run asks for its slot in the state it is in at that
moment:

- a new build in `RUN_CREATED`;
- a build resumed after a human decision in `AUTHORITY_VALIDATED`, entered from the decision;
- a build resumed after an interruption in `RECOVERY_REQUIRED`;
- a build's fresh attempt in `RETRYING`.

Without a slot in one of those, it waits. It does not wait when it is past its slot: `AUTHORITY_VALIDATED` entered from
`RUN_CREATED` (an exact edit lets its slot go before acceptance), `EXECUTION_STARTING` or `IMPLEMENTING` (its builder
exited and let the slot go), a later state, or `RECOVERY_REQUIRED` that its own builder adapter recorded after its owner
was installed (the run is being stopped and is about to exit). A live run whose ledger cannot be read, or whose state
this binary does not know, is counted as **unknown**, never as waiting. For the moment between its registration and its
first event, a new run reads so too.

**Queued for a cause.** The admission queue's entries (`admissions/queued/<run>.json`, `AdmissionQueueEntryV1`) in state
`QUEUED`. An expired entry is not counted. An entry whose run has registered and lives is left to the run (its entry
goes at the queue's next pass). An entry that cannot be read counts as unknown.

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
  that fails is not kept.
- **Apart from the request:** a count runs under a context of its own, not the request's, with 10 seconds to finish. A
  request that ends cannot cut a count short and leave runs it did not read counted as unknown; a count that runs out of
  its time gives no answer, and none is kept.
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
- With more than one product repository (a development repository beside the product one, as the local-integration
  profiles have), `slots.local` adds each repository's slots, although a build of one cannot use another's.

## What stays the same

- `GET /v1/capabilities` is unchanged, since Repo C reads it strictly. Repo C learns that ABCP answers capacity from the
  route itself: an older ABCP answers it 404.
- Admission, the queue, the catalog's records, ledgers, run slots and their checks are unchanged. Read methods are
  added: the catalog's `OwnerLeases`, the read-only ledger's `WholeLines`, the admission controller's `Repositories`
  and `QueuedAdmissions`, and the run package's `RunSlotDirectory` and `RunSlotPaths`.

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
  counts all three and its answer is kept; a count out of its time is not kept; the answer kept for less than 5 seconds
  and counted again at 5; no answer without the owners, the lock table or the queue, or with more slots held than
  there are.
- Slots (`internal/capacity`, Linux): flocked slot files read from the real `/proc/locks`, a free one and one not made
  yet; a waiting request, a shared flock and a POSIX lock are not a slot held; a device the table names otherwise is
  confirmed by the holder's `fdinfo`, or not; a line that does not parse, a missing table and a slot that is a symbolic
  link give no answer; device numbers split as the C library splits them.
- No lock a run needs (`cmd/abcp`): with a real catalog, ledger, repository and live owner process, while three builds
  hold the three slots, the run holds the setup lease, its launch lock, its run-transition lock and its ledger's lock,
  and every shared snapshot slot is held, the count answers at once with three running and the run's ledger read
  without waiting. (Checked by hand: with the ledger read under its lock instead, it waits 2 seconds and counts the run
  unknown.) A run whose own process holds its slot runs until that process is gone.
- `OwnerLeases` lists ACTIVE and CLOSING owners in run order with when their record was written, not retired ones, and
  fails closed on a record that does not check; `WholeLines` reads under a held lock and leaves out half a line;
  `QueuedAdmissions` lists queued entries, not expired ones, counts an unreadable one and writes nothing.

## Rollout

Merge on the owner's word, then restart `abcp serve` at a moment no build is executing. Check: the log line
`abcp capacity read ready=false` is absent; `GET /v1/capacity` answers `slots.local` as `--parallel-runs` times the
profiles' repositories, and `running` matches the builds the operator sees holding a slot; `GET /v1/capabilities`
answers as before.
