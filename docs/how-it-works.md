# How docker-fclones-scheduler works

This page explains what happens during a run, how the schedule survives a restart and when the container reports unhealthy. It is for readers who want to know why the container behaved as it did. The settings themselves are in [Configuration](configuration.md).

## One process runs every scan

The container's main process runs every scan, whichever mode `SCAN_INTERVAL` picks. Scheduled scans and scans started with `docker exec fclones /app/wrapper scan` wait in one queue and run strictly in order, so two scans never run at the same time. The queue holds 16 requests, and a request that arrives when it is full is refused at once. The `scan` command talks to the main process through a socket at `/tmp/fclones-scheduler/trigger.sock` that only the container's own user can open.

Because the main process runs every scan, all scan output and each run's `run finished` record reach the container log in every mode. The same alert rules therefore work whether the container schedules itself or an outside scheduler starts it. The same process serves the optional metrics page, so it counts every run too.

A lock file at `/cache/.fclones.lock` also guards the fclones cache against a scan from a different container, or a manual `docker run`, that shares the same `/cache` volume. Such a scan skips instead of writing to the cache at the same time. With the two long-running modes, that skip is not an error, and neither is a stop signal. Both exit 0.

## A run has two phases

Each run first scans with `fclones group`, using `FCLONES_SCAN_PATHS` and `FCLONES_ARGS`. The container adds `--cache`, so fclones keeps its file hashes on `/cache` between runs, and `-f json`, so the report is machine-readable. The report goes to a temporary file on `/cache`, and the next start tries to remove the report files an interrupted run left, once the `/cache` check passes and it holds the scan lock.

fclones does not treat hard links of one file as duplicates, and it ignores symbolic links to files unless `FCLONES_ARGS` asks for them. So the next scan does not report the copies a `link` run replaced as duplicates again. A scan also walks into other filesystems mounted under a scan path, unless `FCLONES_ARGS` has `--one-fs`.

The container reads the report strictly. A report that is cut short, has no statistics, has a group of fewer than two files, or whose group count does not match fails the run with `outcome=decode_error`. A change in fclones' report format therefore fails loudly instead of reporting zero duplicates. Fields the container does not know are ignored. It keeps at most 100 groups in memory for the log while it counts all of them.

When the scan found duplicates and `FCLONES_ACTION` is not `group`, the second phase passes the same report to `fclones link`, `remove` or `dedupe` with `FCLONES_ACTION_ARGS`. The container then reads the action's summary line for the number of files processed and the space freed. When it does not recognize that line, it logs `possible fclones format drift`. fclones opens each duplicate for writing and only warns when that fails. So an action that found duplicates and processed none of them fails the run with `action reclaimed nothing`. The exception is a run in which every group misses a file by then, because fclones leaves such a group alone. For `dedupe`, fclones reports the space freed as an upper bound, and the `action complete` line then carries `reclaimed_estimated=true`.

To replace a copy with a link, fclones first renames the copy to a temporary name in the same folder. That name is the copy's name, a dot and 24 random characters. It then creates the link and deletes the renamed copy. All copies are then one file on disk with several names, and a change in place shows under every name. If creating the link fails, fclones renames the copy back. A run stopped between those steps can leave a copy under its temporary name, but its data is still on disk.

When the run ends, the container hands its verdict to its health state, the metrics and the `run finished` record in one step, so the three always agree. [Monitoring and alerts](monitoring.md#the-run-finished-record) lists the record's fields.

Each phase runs under `SCAN_TIMEOUT`, `12h` by default. A stop signal or `wrapper scan --stop` ends the running phase, and the run then counts as interrupted, not failed. When a phase ends, on its own, at its timeout or at a stop signal, the container sends SIGTERM to the process group fclones leads, then SIGKILL 5 seconds later to whatever is still in that group. A process that leaves the group, such as one a `--transform` command starts with `setsid`, gets neither signal. A group that survives the SIGKILL is logged as `scan failed` or `action failed` with `outcome=exec_error`, and the run counts as failed even when a stop signal ended the phase. A stop can therefore take two of those 5-second waits, so give the container at least 10 seconds to stop. The example compose sets `stop_grace_period: 30s`.

## The schedule

With the built-in schedule, the container writes the time and the result of each scheduled scan to `/cache/.docker-fclones-scheduler-last-run`. At start it reads that record:

- When the last scan finished less than one `SCAN_INTERVAL` ago, the startup scan is skipped, and the next scan comes one interval after the last one. A restart therefore neither adds a scan nor delays the next one.
- A failed scan also counts as the scan for its interval. A restart does not repeat it, and the next scheduled scan is the retry. Repeating a failed scan of several hours on every restart would cost the same hours again.
- With no record, or a record at least one interval old, a scan is due at once.

Only scheduled scans write the record. Scans started with `wrapper scan` and the one-scan mode leave it alone. When the record did not survive, as on a new volume or a tmpfs, a scan is due at start. [The cache folder](configuration.md#the-cache-folder) shows each kind of mount.

## Health

The main process keeps its health verdict in memory. It writes a copy to the health file `/dev/shm/docker-fclones-scheduler.healthy` each time the verdict is set, at start and after each run. The healthcheck runs `/app/wrapper health`, which reads that file. The container turns unhealthy when:

- fclones exits non-zero, for example because a scan path is missing, permission is denied or the cache is corrupt.
- The action phase fails, for example because it ran past `SCAN_TIMEOUT`.
- A `link`, `remove` or `dedupe` action finds duplicates and processes none of them.
- The report cannot be read.

A failed check of `/cache` at start stops the container instead: the folder is missing, is not a folder, belongs to another user, or is full or read-only. With a restart policy such as `unless-stopped`, the container then restarts in a loop until the folder is fixed, as [The cache folder](configuration.md#the-cache-folder) shows. A stop signal during that check, or later but before the first run, is a shutdown, not a failed check.

It turns healthy again on the next successful scan, with no restart. A scan interrupted by a stop signal or by `wrapper scan --stop`, unless its process group survived the SIGKILL, and a scan skipped because another container held the lock, leave the health state as the last real run set it. During shutdown the container reports unhealthy.

The state at start follows the last completed run, scheduled or triggered, which the container records in `/cache/.docker-fclones-scheduler-last-completed`. A container whose last completed run succeeded starts healthy, and one whose last completed run failed starts unhealthy. So a good triggered run after a failed scheduled scan starts healthy, and a failed triggered run after a good scheduled scan starts unhealthy.

With the built-in schedule, a startup scan that is due overrides that record. The container then starts unhealthy, scans, and turns healthy when that scan succeeds. When the startup scan is skipped and the last completed run failed, the container stays unhealthy until the next good run. The next scheduled run comes at most one `SCAN_INTERVAL` after the start.

The built-in schedule also sets a deadline of `2 x SCAN_INTERVAL + 2 x SCAN_TIMEOUT` on a healthy verdict. A healthy verdict older than that means the schedule has stopped, and the healthcheck reports unhealthy. The metrics page serves the same deadline as `fclones_scheduler_run_deadline_timestamp_seconds`, but counted from the last success on `/cache`. The healthcheck counts from its last good scan or the container's start, whichever is later, so after a restart the stall alert can fire first. With `SCAN_TIMEOUT=0` there is no deadline, because a run then has no time limit.

With an outside scheduler, the container starts from the last completed run in the same way, and starts healthy when no run has completed yet. Each scan sets the verdict, and no deadline applies.

With `METRICS_LISTEN_ADDR` set, `/healthz` on that address reads the verdict in memory, deadline included, so it gives the true answer even when the health file cannot be written. [Knowing the app is alive](monitoring.md#knowing-the-app-is-alive) lists what it answers.
