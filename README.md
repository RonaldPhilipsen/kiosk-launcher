# kiosk-launcher

The entrypoint (PID 1) of a kiosk image: an image that shows one client,
such as Jellyfin Desktop or Grayjay Desktop, fullscreen on a TV. The
launcher is one static program, so the image needs no shell.

```text
kiosk-launcher <client> [arguments...]
```

The launcher runs the client as its child. Before every start of the
client, it does these steps:

1. It waits for a connected display and for the Wayland socket of the
   compositor.
2. It deletes the files that match `KIOSK_CLEAN`.
3. With `KIOSK_AUDIO=hdmi`, it finds the HDMI output with a sink connected
   and makes it the ALSA default in `$HOME/.asoundrc`.

While the client runs, the launcher forwards SIGTERM and SIGINT to it and
reaps orphaned processes. After a crash or a lost display, it starts the
client again, with a delay of 1 second that grows to 30 seconds. With an
OTLP endpoint, it sends metrics and one trace per client start.

## Install

In a Dockerfile, pin a version:

```dockerfile
FROM docker.io/library/golang:1.27 AS launcher
ARG VERSION=devel
RUN CGO_ENABLED=0 go install -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
    git.rphilipsen.nl/ronald245/kiosk-launcher@v1.0.0
# The program is /go/bin/kiosk-launcher.
```

`main.version` is the version of the image. The launcher reports it as the
service version in its telemetry.

## Environment

| Variable | Effect |
| --- | --- |
| `QT_QPA_PLATFORM`, `XDG_SESSION_TYPE` | If one is `wayland`, wait for a display and the Wayland socket. |
| `WAYLAND_WAIT` | `0` skips both waits. |
| `XDG_RUNTIME_DIR`, `WAYLAND_DISPLAY` | The directory and the name of the Wayland socket (default `wayland-0`). |
| `HOME` | The home directory. The launcher writes `.asoundrc` there. |
| `KIOSK_RESTART` | `always` also restarts the client after a clean exit (code 0). |
| `KIOSK_STOP_TIMEOUT` | A duration such as `3s`. If the client still runs this long after a stop signal, the launcher kills it. |
| `KIOSK_CLEAN` | File patterns, separated by spaces, to delete before every start of the client. |
| `KIOSK_POST_START` | A command with arguments, separated by spaces. The launcher runs it after every start of the client and stops it when the client exits. |
| `KIOSK_WATCH` | `display` restarts the client when the state or the EDID of a display connector changes. Use it for the compositor (weston), which gets no hotplug events in a container. |
| `KIOSK_AUDIO` | `hdmi` makes the connected HDMI sink the ALSA default. |
| `KIOSK_AUDIO_SINK` | Sink names to prefer, separated by commas. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | An OTLP/HTTP collector for the metrics and the traces. The other `OTEL_*` variables work as in every OpenTelemetry SDK. |

The package comment in `main.go` has the full list, with the variables
that apply only to Jellyfin Desktop.

## Develop

```sh
gofmt -l .
go vet ./...
go test ./...
```

## Release

The `Release` workflow on Forgejo makes the versions. After a merge to
`main`, semVersie reads the commit messages since the last tag: `fix:`
gives a patch version, `feat:` a minor version, and `!` (a breaking change)
a major version. The workflow then creates the release and its tag on
Forgejo, and copies the release to the GitHub mirror.
