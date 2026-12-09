# Security

This page covers what the container accepts and refuses, a hardened compose example, and what the image contains. It is for readers who want to lock the container down further than the quick start does.

## What the container accepts

The image opens no port unless you set `METRICS_LISTEN_ADDR`. Then it serves `GET` and `HEAD` on `/metrics`, `/healthz` and `/readyz` on that address, with no login. Any other path answers 404 and any other method 405. Keep the port on your network, and publish it only to the machine that scrapes or probes it. The page reads nothing from a request and changes nothing. A slow client is cut off after 10 seconds of reading and 30 of writing.

The `scan` command reaches the main process through a socket at `/tmp/fclones-scheduler/trigger.sock`, in a directory only the container's own user can open. The server checks the user of every connection, so a command run as another user, root included, is refused. Run `docker exec --user` with the container's user. The image runs as `nonroot`, UID 65532, unless `user:` sets another user, on a distroless base with no shell and no package manager.

`FCLONES_ACTION` must be `group`, `link`, `remove` or `dedupe`. `--transform`, `--in-place` and `--no-copy` are refused in `FCLONES_ARGS`, `FCLONES_ACTION_ARGS` and `FCLONES_SCAN_PATHS`, because `--transform` runs a command and the other two change files in place. Set `ALLOW_UNSAFE_ARGS=true` only when you need one of these options, such as `--transform` for content-aware deduplication.

The container sets `--cache` and the report format itself, so `--cache`, `-f` and `--format` are refused in `FCLONES_ARGS` whatever `ALLOW_UNSAFE_ARGS` says. A word that is not a flag or a flag's value is refused too, because fclones would read it as one more folder to scan. Which flags take a value comes from the pinned fclones `--help`, so an option it does not list and `--` are refused as well. `link`, `remove` and `dedupe` would then change files outside `FCLONES_SCAN_PATHS`.

Options reach fclones as a list of arguments with no shell to expand them. The output the container captures from fclones is capped at 1 MB per stream, and the scan report is read as a stream, so memory stays bounded whatever the size of the report. A report that cannot be read fails the run.

## Hardened compose settings

These settings add to the quick start's `compose.yaml`. [Hardening a compose file](https://github.com/cplieger/docs/blob/main/docs/hardening.md) explains each setting. The container writes only to `/scandir`, `/cache`, `/tmp` and `/dev/shm`, so the rest of its filesystem can be read-only, and it runs with every Linux capability dropped:

```yaml
services:
  fclones:
    read_only: true
    cap_drop:
      - ALL
    security_opt:
      - "no-new-privileges:true"
    tmpfs:
      - "/tmp:size=128m,mode=1777,noexec,nosuid,nodev"
```

The `/tmp` tmpfs holds the trigger socket, its lock file `trigger.sock.lock` beside it, and the home folder the image sets with `HOME=/tmp`. Under a read-only root without it, the container cannot open the socket and stops at start, unless `SCAN_INTERVAL=0`. The health file goes to `/dev/shm`, which stays writable under a read-only root, so health needs no tmpfs of its own. If `/dev/shm` cannot be written, as under `ipc: none`, the healthcheck passes and the startup log says so, while `/healthz` on the metrics listener still gives the true answer.

## What the image contains

| Component | Source |
| --- | --- |
| Rust builder stage | [Rust](https://hub.docker.com/_/rust) |
| Go builder stage | [Go](https://hub.docker.com/_/golang) |
| Distroless static, nonroot | [Distroless](https://github.com/GoogleContainerTools/distroless) |
| fclones | [GitHub](https://github.com/pkolaczk/fclones) |

[Renovate](https://github.com/renovatebot/renovate) keeps these up to date. Base images are pinned by digest, and the fclones download is pinned too, by the tarball's sha256 on `amd64` and by commit on `arm64`, where the image builds fclones from source. Each image carries a signed SBOM and the build provenance Docker records. [Reading the software bill of materials](https://github.com/cplieger/docs/blob/main/docs/images.md#reading-the-software-bill-of-materials) and [Checking with the GitHub CLI](https://github.com/cplieger/docs/blob/main/docs/images.md#checking-with-the-github-cli) show how to check the SBOM.

## Accepted scanner findings

Live scan results are on the repository's Security tab. One finding is accepted. hadolint DL3008, unpinned `apt-get` packages, fires in the Rust builder stage, which is not part of the final image.
