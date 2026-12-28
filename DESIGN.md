# Design notes

## Reloading job configuration

### Bug

`regular start` used to watch the config directory with `github.com/syncthing/notify` and reload jobs when files changed.
`notify` delivered events on a channel, and Regular gave it a channel with capacity 1 (`eventChan` in `startcmd.go`).
When events arrived faster than `watchChanges` consumed them, `notify` dropped the excess silently: `watchpoint.Dispatch` uses a non-blocking send with a `default` case.

A burst of file changes (for example, an rsync of a config directory with hundreds of files) filled the channel immediately.
If the event for `global.env` was among those dropped, no reload was scheduled, and the daemon kept the old environment until something else happened to trigger one.
This was reproduced with an 800-file rsync: 3 of 10 runs left the daemon on the old `global.env` value with the new value already on disk, and no reload was logged.

A larger channel buffer made the failure go away in testing, but any fixed buffer can still fill.
The watcher also brought in a recursive inotify/kqueue/FSEvents implementation and a per-target debouncer for what is, in the end, a handful of small files re-read every few seconds.

### Fix: periodic scanning

Regular now scans the config tree on a timer instead of watching it, in the manner of daemontools' `svscan`.
Every interval, it compares the files on disk with the last successfully loaded state and reconciles:

- Walks the config root and reads `global.env` once, then each job's `config.star` and optional `job.env`.
- Hashes their contents with SHA-256 and compares the digests with those from the last successful load.
A change to `global.env` makes every job eligible for reload; a change to a job's own files affects only that job.
- Evaluates jobs whose inputs changed, using the bytes it hashed.
- Publishes the new job table under a short lock.
The scheduler keeps using the previous table while a scan is running.

The files are the source of truth, so a missed update is impossible: the next scan sees whatever is actually there.
Pending edits coalesce on their own; the debouncer is no longer needed.
`github.com/syncthing/notify` and `github.com/bep/debounce` are dropped.

### Failures

A scan is a snapshot, not a transaction across files, so partial states are expected and handled conservatively:

- A read or parse error in a job's files keeps the last good configuration and retries on the next scan.
An invalid edit does not disable or remove a job.
A new job that fails to load is not added.
- A missing or unreadable config root is a failed scan and authorizes no changes.
An incomplete directory walk authorizes no removals.
- A job is removed only after a complete scan of the config root finds its `config.star` gone.
- If `global.env` cannot be read, jobs keep their last good configurations.

### `regular run`

When a `regular run` client connects to the daemon, the daemon runs a fresh scan before choosing the job to run.
If the requested job cannot be refreshed or loaded, the command reports an error rather than running a stale configuration.
The one-scan-interval delay this hides is acceptable for a command the user just typed.

### Scans are cheap

Measured on the development machine (linux/amd64), scanning the config tree and hashing `global.env`, `config.star`, and `job.env`:

| Jobs | Time per scan |
| ---: | ------------: |
| 10   | 0.38 ms       |
| 100  | 3.8 ms        |
| 1000 | 41 ms         |

Most of that is directory traversal and reads, not hashing.

The scan interval is **5 seconds**.
That is short enough that edits take effect before the next scheduled minute tick and before a person can switch from an editor to `regular run`, and long enough that even a slow phone can afford it.
At 100 jobs that is under 0.1% of one CPU on the development machine; allowing an order of magnitude for Android, still under 1%.
A shorter interval buys nothing for jobs scheduled with minute granularity, and a longer one would make `regular run` refreshes less current.

### Checksums

Content hashing is used rather than modification time and size: mtime resolutions and filesystem timestamp behavior vary, and a write that preserves size within the same timestamp tick would be missed.
SHA-256 is in the Go standard library (no new dependency) and is collision-resistant, unlike crc32 or fnv.
It has assembly implementations on amd64 and arm64, where it is hardware-accelerated on common CPUs.
Per 3 KiB file it took about 1.4 µs here, and about 4.8 µs with hardware acceleration disabled.
BLAKE2b (`golang.org/x/crypto/blake2b`) measured slower here (about 2.6 µs for the same file), has optimized assembly only on amd64, and would add a dependency.

### Rejected: a bigger event buffer

Raising the channel capacity to 1000 (or more) would have fixed the observed failure and is a one-line change, but it only moves the threshold.
Events are still dropped whenever the consumer falls far enough behind, and drops are silent.
The scan approach has no such threshold, and its cost is independent of how many files change and how quickly they change.

## Daemon shutdown and running state

### Running state

`completed_jobs` only has rows for finished jobs, so a job that is running, or a daemon that died mid-run, was invisible.
Running jobs are now recorded in a `running_jobs` table (`job_name`, `queue_name`, `started`) when the command starts.
Completion inserts the `completed_jobs` row and deletes the `running_jobs` row in one transaction.
`regular status` shows running jobs from that table.

The `app.lock` file lock is the arbiter of liveness.
A process that can run jobs holds it exclusively, so any `running_jobs` row present when a daemon acquires the lock belongs to a dead process.
On startup the daemon converts those rows into `completed_jobs` rows with `exit_status = -1`, `error = "interrupted: regular exited while job was running"`, and `finished = started`.
They are not emailed about.
`status` probes the lock: if it is free, leftover running rows are marked stale.

### Shutdown

On SIGINT or SIGTERM the daemon stops accepting socket connections and stops scheduling, scanning, and the runner ticker.
Queued jobs that have not started are dropped; socket clients waiting on them get an exit error frame.
Running jobs get 10 seconds to finish normally and keep their real result.
After that their contexts are cancelled, killing the child's process group (with `exec.Cmd`'s `Cancel` and `WaitDelay`), and they are recorded as `interrupted by shutdown` with `exit_status = -1` and no notification.
The database is closed and the lock released only after all job goroutines and socket handlers have finished.

### Daemon-only `regular run`

`regular run` no longer has a standalone, no-daemon execution path.
It connects to the daemon; if no socket exists or the connection fails, it reports an error.
This keeps one execution lifecycle (queues, duplicate handling, shutdown, running rows) instead of two that can diverge.
