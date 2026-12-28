# Troubleshooting

This page covers when the container reports unhealthy and the failures its log shows, with the fix for each. It is for readers whose container is unhealthy, restarts or fails its runs.

## When the container is unhealthy

The container is unhealthy when:

- the last scan failed.
- its action failed or changed none of the duplicates the scan found.
- fclones' report was unreadable.

It turns healthy again after the next good scan, with no restart.

With the built-in schedule, the container also turns unhealthy after 30 hours without a good scan. It counts them from its last good scan or its start, whichever is later. The 30 hours are twice `SCAN_INTERVAL` plus twice `SCAN_TIMEOUT` at the defaults, and [How it works](how-it-works.md#health) has the full rules. An unhealthy container notifies nobody. [Knowing the app is alive](monitoring.md#knowing-the-app-is-alive) says what does.

## Failures and fixes

- The container restarts in a loop with `cache directory verification failed`. `/cache` is missing, a symlink or a file, belongs to another user, is read-only, or its filesystem is full. [The cache folder](configuration.md#the-cache-folder) gives the fix for each kind of mount.
- A run fails with `action reclaimed nothing`. With the shipped alert rules loaded, `FclonesRunFailed` fires too. The container's user cannot write to the scanned folder, or, for `dedupe`, the filesystem has no reflink support. A copy that changed after the scan can be the cause too, when it was the only one. The next run is good again then.
- The container exits with `positional argument not allowed`. Give each pattern its own flag, as in `--name '*.mp4' --name '*.mkv'`. [Extra fclones options](configuration.md#extra-fclones-options) says which words are refused.
- A scrape or a probe gets `403` with `host_not_allowed`, and the log shows `httpserver: host not allowed` with the `host` it sent. Add that name to `ALLOWED_HOSTS`.
- The log shows `httpserver: dropped the ops host entries no Host can match`. The entries of `ALLOWED_HOSTS` at `positions`, counted from 1, are not host names or IP addresses, such as one with a scheme, path, CIDR prefix or wildcard. The other entries still apply. Write each as a bare name or address, such as `fclones` for `http://fclones:9469`.
- The container shows unhealthy during a long first scan. Raise `start_period`, as [A slow first scan](configuration.md#a-slow-first-scan) shows.
