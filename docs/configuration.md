# Configuration

This page covers the settings that need more than one table row. They are the three scheduling modes, the folders to scan, the cache folder, extra fclones options, time limits, a slow first scan, the metrics page and the log settings. The [Configuration reference](../README.md#configuration-reference) in the README lists every variable with its default.

## Scheduling

`SCAN_INTERVAL` picks one of three modes. [How it works](how-it-works.md#the-schedule) explains what each mode does across restarts.

### Built-in schedule

Set `SCAN_INTERVAL` to a duration such as `30m`, `1h` or `12h`. The container scans when it starts, unless a recent scan survived the restart (below), then once per interval, counted from the end of the previous scan. The shortest interval is one second, so a shorter value scans once a second. Nothing else needs to run. An unset value, a value it cannot read or a negative value means the default of `3h`. The last two also log an error that names `SCAN_INTERVAL`, because the container then scans at another pace than you asked for.

The container keeps a record of its last scheduled scan on `/cache`. When that scan finished less than one interval ago, a restarted container skips the startup scan, and the next scan comes one interval after the last one. When no record of a recent scan survived on `/cache`, as on a new volume or a tmpfs, a scan is due at start. [The cache folder](#the-cache-folder) shows each kind of mount.

The built-in schedule counts intervals from the last scan. To scan at a time of day, use an outside scheduler.

### An outside scheduler

Set `SCAN_INTERVAL` to `off`, or `disabled`. The container stays up and waits, and each scan starts when something runs this command:

```bash
docker exec fclones /app/wrapper scan
```

The command waits until the scan ends and exits non-zero when the scan fails. The scan itself runs in the container, so its full output goes to the container log, and the command prints only that the scan was queued, started and finished. Run the command as the container's own user, which `docker exec` does by default. Another user is refused when it connects.

This example runs a scan every 6 hours with [Ofelia](https://github.com/mcuadros/ofelia) labels:

```yaml
services:
  fclones:
    image: ghcr.io/cplieger/docker-fclones-scheduler:v3
    container_name: fclones
    restart: unless-stopped
    stop_grace_period: 30s
    user: "${PUID:-1000}:${PGID:-1000}"
    environment:
      SCAN_INTERVAL: "off"  # Ofelia starts each scan
      FCLONES_SCAN_PATHS: "/scandir"
      FCLONES_ACTION: "group"  # only reports, the README compares the other actions
    labels:
      ofelia.enabled: "true"
      ofelia.job-exec.fclones-scan.schedule: "@every 6h"
      ofelia.job-exec.fclones-scan.command: "/app/wrapper scan"
      ofelia.job-exec.fclones-scan.no-overlap: "true"
    volumes:
      - "/path/to/media:/scandir"
      - "/opt/appdata/fclones:/cache"
```

Scans never overlap. A request that arrives during a scan waits for it, so Ofelia's `no-overlap` only saves you from queueing a scan you do not need. If you stop the `scan` command with Ctrl+C or a signal, it exits non-zero, and the container still finishes the scan it accepted. A scheduler that kills the command on its own timeout therefore records a failed job while the scan goes on.

### Stopping a scan

To end the scan that runs, without stopping the container, run this command:

```bash
docker exec fclones /app/wrapper scan --stop
```

It works in both long-running modes, for a scheduled scan too, and also drops every scan that waits. It returns once they are over, with exit code 0, also when no scan was running. It exits with 1 when it cannot reach the container's main process, or when a process of fclones is still there after the SIGKILL. A `scan` command that waited for one of them exits non-zero. The stopped scan counts as interrupted, neither a success nor a failure, and the container stays as healthy or unhealthy as it was. A container that scans at its start is unhealthy until its first good scan, so it stays unhealthy until the next one. The schedule goes on one `SCAN_INTERVAL` later, or right after a restart. What an action has already linked or removed by then stays so. If a `link` was just replacing a copy, that one can be left under a [temporary name](how-it-works.md#a-run-has-two-phases), as after any stop. Any other word after `scan` is ignored with a warning, and a scan starts.

### One scan, then exit

Set `SCAN_INTERVAL` to `0`, or `0s`. The container runs one scan and its action, then exits, and the exit code is the result. It exits non-zero when the scan failed or timed out, or when a stop signal arrived before the scan finished. It also exits non-zero when another container holds the scan lock on the same `/cache`. That last case logs `outcome=skipped`. This mode suits a one-off `docker run --rm`, a CI step or a Kubernetes `Job`, where the system that started it decides when to run again.

With the two long-running modes, a stop signal is a clean shutdown and exits 0.

## Folders to scan

`FCLONES_SCAN_PATHS` lists the folders to scan, separated by spaces. Each must be a volume target or a folder inside one. Linux refuses a hardlink between two mounts, even of one filesystem, so a `link` action cannot join copies that sit in two different volumes. Those copies stay as they are. To link copies across folders, mount their parent once and list the subfolders:

```yaml
services:
  fclones:
    environment:
      FCLONES_SCAN_PATHS: "/scandir/movies /scandir/tv"
    volumes:
      - "/path/to/media:/scandir"
```

## Choosing an action

`link`, `remove` and `dedupe` change files, and a backup in the scan is a duplicate like any other. After `link` it is the same file as the original, after `dedupe` both share their data on disk, and `remove` deletes one of the two. So keep backups out of the scan. Name the folder as the container sees it:

```yaml
FCLONES_ARGS: "--rf-over 1 --exclude '/scandir/backups/**'"
```

A folder name alone, such as `backups/**`, excludes nothing. You can also list only the other folders in `FCLONES_SCAN_PATHS`. Run with `FCLONES_ACTION: "group"` once more and check that no `duplicate file` line names the folder.

An action starts with the next scan and runs again after every scan, on new copies too.

Files that `link` has joined also share one owner and one set of permissions, those of the copy that was kept. They stay joined when you choose another action later. To find them, run `find <folder> -type f -links +1`. To make one a file of its own again, first take its folder out of the scan, then run `cp -p <file> <file>.new && mv <file>.new <file>`.

## The cache folder

`/cache` holds the fclones hash cache, the records of the last scan and the report of the scan in progress. At start the container checks it: it must be an existing folder, not a symlink, that the container's user owns and can read, write and enter, and a test write must succeed. Otherwise the container stops with `cache directory verification failed`, and a restart policy such as `unless-stopped` restarts it in a loop. A stop signal before the first run is a shutdown, never this refusal. When other users can reach the folder, by its mode or its access list, or the container cannot tell who can, it logs one `cache.folder.reach_wide` warning, which does not stop the start.

The container's user is the one `user:` names, or `65532:65532` without a `user:` line. Give it the folder for your kind of mount:

- A host folder: create it on the Docker host before the first start with `sudo mkdir -p -m 700 <host folder> && sudo chown <PUID>:<PGID> <host folder>`. For a folder that already exists, run `sudo chown <PUID>:<PGID> <host folder>`, and `sudo chmod 700 <host folder>` to keep it to its owner. With rootless Docker or user namespace remapping, use the host IDs that user maps to. A host folder that Docker creates for a missing path belongs to root, and the container stops until you give it to its user.
- A named volume: Docker creates a new volume owned by root, and Compose names a volume it manages `<project>_<volume>` by default. Read its name from the container with `docker inspect -f '{{range .Mounts}}{{if eq .Destination "/cache"}}{{.Name}}{{end}}{{end}}' <container>`, then give it once with `docker run --rm -v <volume name>:/cache busybox sh -c 'chown <PUID>:<PGID> /cache && chmod 700 /cache'`.
- An anonymous volume (`-v /cache` with no source): a new container gets a new one, owned by root. Mount a named volume or a host folder instead.
- A tmpfs, which keeps nothing across restarts: name the user in its options, as in `tmpfs: ["/cache:uid=<PUID>,gid=<PGID>,mode=0700"]` in compose or `--tmpfs /cache:uid=<PUID>,gid=<PGID>,mode=0700` with `docker run`. The hash cache then starts empty at each start, and with the built-in schedule a scan is due at each start.
- A Kubernetes `emptyDir`: it belongs to root, and `fsGroup` leaves its owner unchanged. Add an init container that mounts the same volume at `/cache` and runs `chown <PUID>:<PGID> /cache` as uid 0 with the `CHOWN` capability, where `<PUID>` is the app container's `runAsUser`. Where policy forbids that, use a volume provisioned for that uid.
- A symlink at `/cache`: mount the folder it points to at `/cache` instead.

The `error` field of that line names the cause:

- `not owned by the expected uid`: give the folder to the container's user, as above.
- `no such file or directory`, `target is a symlink` or `not a directory`: mount an existing folder at `/cache`.
- `permission denied` on a folder the user owns: run `chmod 700` on it, so its owner can read, write and enter it.
- `read-only file system`: mount it writable.
- `no space left on device` or `disk quota exceeded`: free some space.
- `verification timed out`: the check did not finish within 10 seconds. Check the disk or network share behind the folder.

## Extra fclones options

`FCLONES_ARGS` goes to the scan and `FCLONES_ACTION_ARGS` to the action, the `fclones link`, `remove` or `dedupe` step. Both take flags and their values only, and both are checked at every start, also while `FCLONES_ACTION` is `group`. Folders to scan belong in `FCLONES_SCAN_PATHS`. Each of these stops the container at start, and the error gives its position in the setting:

- A word that is not a flag or a flag's value. A word after a flag that takes no value, such as `--hidden`, counts as such a word. So does a word after a flag whose value is already joined with `=`.
- `--`.
- An option that the fclones `--help` of that step does not list.
- A flag that takes a value as the last word, such as `--name` with no pattern after it.

fclones reads one value per flag. `--name`, `--path`, `--exclude`, `--keep-name` and `--keep-path` each need a flag for every pattern:

```text
# Works, one flag per pattern
FCLONES_ARGS: "--name '*.mp4' --name '*.mkv'"

# Works, one pattern for both extensions
FCLONES_ARGS: "--name '*.{mp4,mkv}'"

# Refused at start, because fclones would read '*.mkv' as a folder to scan
FCLONES_ARGS: "--name '*.mp4' '*.mkv'"
```

The [fclones README](https://github.com/pkolaczk/fclones#finding-files) shows several patterns after one `--name`. Inside this container, repeat the flag instead.

The container sets `--cache` and the report format itself, so `--cache`, `-f` and `--format` in `FCLONES_ARGS` stop it at start. `--transform`, `--in-place` and `--no-copy` stop it too, unless `ALLOW_UNSAFE_ARGS` is `true`. Only `ALLOW_UNSAFE_ARGS=true`, in any letter case, turns that check off.

To see what an action would do without changing a file, add `--dry-run` to `FCLONES_ACTION_ARGS`. fclones then prints the operations it would run. The container does not recognize that summary, so it logs a `possible fclones format drift` warning for the run.

Without `--priority` in `FCLONES_ACTION_ARGS`, fclones keeps the first file it lists in each group and replaces the others. `--priority bottom` does the same, so the kept file is the one the log names `keeper`. Another value ranks the copies to replace, so `--priority most-recently-modified` keeps the copy changed longest ago and replaces the others. The [fclones README](https://github.com/pkolaczk/fclones#removing-files) has more examples.

Every file that matches `--keep-name` or `--keep-path` is kept, in place of the first file. With another `--priority` or a keep pattern, the `keeper` field of each `duplicate file` log line still names the first file in the group. So it can name a file fclones replaces.

fclones skips empty files and checks files of every other size. To leave small files such as subtitles alone, add a minimum size to `FCLONES_ARGS`, such as `--min 1MiB`.

## Time limits

`SCAN_TIMEOUT` applies to the scan and to the action separately, `12h` each by default. A phase that runs longer is stopped and the run fails. Raise it for a large library whose first scan takes longer than 12 hours, or set `0` for no limit. With a negative value, or one it cannot read, the container starts with the default of `12h` and logs a warning that names `SCAN_TIMEOUT`.

## A slow first scan

The image's healthcheck allows 15 seconds after start, which suits a small library and the outside-scheduler mode. With the built-in schedule and no recent successful scan on record, the container is unhealthy until its first scan succeeds. If that scan takes minutes, raise `start_period` in your compose file so the container is not reported unhealthy, and no alert fires, during the first scan:

```yaml
services:
  fclones:
    healthcheck:
      start_period: 10m  # how long your first scan takes
```

## The metrics page

Set `METRICS_LISTEN_ADDR` to serve Prometheus metrics at `/metrics`, a health check at `/healthz` and a readiness check at `/readyz`, and publish the port it names:

```yaml
services:
  fclones:
    environment:
      METRICS_LISTEN_ADDR: ":9469"
      ALLOWED_HOSTS: "fclones"
    ports:
      - "9469:9469"
```

The value is a `host:port` or `:port` address, read once at start. Empty, the default, opens no port. An address the container cannot listen on stops it at start with `cannot start the ops listener`. The page has no login, so keep the port on your network.

The port answers a request that calls it by an IP address or `localhost`. A name in the URL, such as the compose service name `fclones` in `http://fclones:9469/metrics`, has to be listed in `ALLOWED_HOSTS`, and any other name gets `403` with the code `host_not_allowed`. This keeps a web page in your browser from reading the port through a name of its own.

Each entry is a host name or IP address, with an optional port. Any other entry is dropped, such as `http://fclones`, `10.0.0.0/8` or `*.lan`. The start log shows `httpserver.ops_hosts.dropped` with the entry's position, never its text. The other entries still apply.

With `SCAN_INTERVAL=0` the page exists only while the one run lasts, so a scraper would see the container as down between runs. [Monitoring and alerts](monitoring.md#metrics) lists the series.

## Logs

`LOG_LEVEL` takes `debug`, `info`, `warn` or `warning`, and `error`. Any other value means `info` and logs a warning. The log alert rules read the `run finished` record, which is logged at INFO, so keep `LOG_LEVEL` at `info` or `debug` when you load `alerts/logql.yaml`. Log lines are logfmt with UTC times whatever `TZ` is set to, so the container needs no `TZ` setting.
