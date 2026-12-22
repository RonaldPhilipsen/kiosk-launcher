// Command kiosk-launcher starts a kiosk client, such as Jellyfin Desktop or
// Grayjay Desktop, or the kiosk compositor (weston), in an image without a
// shell entrypoint.
//
// Usage: kiosk-launcher <client> [arguments...]
//
// It runs the client as its child. Before every start of the client it
// waits for a connected display (a DRM connector with a TV or receiver on)
// and the compositor's Wayland socket, and makes the connected HDMI audio
// output the ALSA default. It stays PID 1: it forwards SIGTERM and SIGINT
// to the client, reaps orphaned processes, and restarts the client after a
// crash or a lost display (weston restarts on HDMI hotplug), without the
// growing restart delay of Kubernetes. A clean exit (code 0) ends it,
// unless KIOSK_RESTART is "always".
//
// If the image has /usr/bin/dbus-daemon, the launcher also starts a private
// D-Bus session bus for the client.
//
// Environment:
//
//	QT_QPA_PLATFORM      if "wayland", wait for a display and the Wayland
//	                     socket
//	XDG_SESSION_TYPE     if "wayland", the same
//	WAYLAND_WAIT         "0" skips both waits (the smoke test uses it)
//	XDG_RUNTIME_DIR      directory of the Wayland socket
//	WAYLAND_DISPLAY      socket name or absolute path (default wayland-0)
//	HOME                 home directory: the launcher writes .asoundrc
//	                     there, and it goes into the passwd entry
//	KIOSK_RESTART        "always" also restarts the client after a clean
//	                     exit. Grayjay exits with code 0 when it loses its
//	                     display
//	KIOSK_STOP_TIMEOUT   a duration such as "3s": if the client still runs
//	                     this long after SIGTERM or SIGINT, the launcher
//	                     kills it. Grayjay catches both and keeps running
//	KIOSK_CLEAN          file patterns, separated by spaces, that the
//	                     launcher deletes before every start of the
//	                     client, for example the lock that a killed
//	                     Chromium leaves in its profile
//	KIOSK_POST_START     a command with arguments, separated by spaces. The
//	                     launcher runs it after every start of the client
//	                     and stops it when the client exits
//	KIOSK_WATCH          "display" restarts the client when the displays
//	                     change: the state or the EDID of a connector.
//	                     This is for a compositor such as weston, which
//	                     gets no hotplug events in a container. It also
//	                     logs a change of the input devices
//	KIOSK_AUDIO          "hdmi" detects the connected HDMI sink and makes it
//	                     the ALSA default in $HOME/.asoundrc
//	KIOSK_AUDIO_SINK     sink names to prefer, separated by commas, for
//	                     example "marantz,denon": with a TV and an
//	                     amplifier on separate HDMI ports, the first name
//	                     that matches a connected sink wins
//	OTEL_EXPORTER_OTLP_ENDPOINT
//	                     an OTLP/HTTP collector: the launcher sends metrics
//	                     (client starts, exits, uptime, the audio sink) and
//	                     a trace per client start. The other OTEL_*
//	                     variables (OTEL_SERVICE_NAME,
//	                     OTEL_RESOURCE_ATTRIBUTES, OTEL_METRIC_EXPORT_INTERVAL
//	                     and so on) work as in every OTel SDK. The default
//	                     service name is the file name of the client
//
// Only for Jellyfin Desktop, which keeps its settings in a profile:
//
//	XDG_DATA_HOME        data directory (default $HOME/.local/share)
//	JELLYFIN_SERVER_URL  if set, the server the client connects to
//	JELLYFIN_AUDIO       "hdmi" does what KIOSK_AUDIO does, and also sets
//	                     the channels and passthrough of the profile to
//	                     match the sink
//	JELLYFIN_AUDIO_SINK  the older name of KIOSK_AUDIO_SINK
package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	dbusDaemon = "/usr/bin/dbus-daemon"
	busSocket  = "/tmp/dbus-session"
	nssDir     = "/tmp/nss"
	busWait    = 5 * time.Second
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("launcher: ")
	if len(os.Args) < 2 {
		log.Fatal("usage: launcher <client> [arguments...]")
	}
	serviceName = filepath.Base(os.Args[1])
	restartAlways = os.Getenv("KIOSK_RESTART") == "always"
	if v := os.Getenv("KIOSK_STOP_TIMEOUT"); v != "" {
		var err error
		if stopTimeout, err = time.ParseDuration(v); err != nil {
			log.Fatalf("KIOSK_STOP_TIMEOUT: %v", err)
		}
	}
	postStart = strings.Fields(os.Getenv("KIOSK_POST_START"))
	s := newSupervisor()
	if err := setupTelemetry(context.Background()); err != nil {
		log.Printf("telemetry: %v, continuing without it", err)
	}

	socket := ""
	wayland := os.Getenv("QT_QPA_PLATFORM") == "wayland" || os.Getenv("XDG_SESSION_TYPE") == "wayland"
	if wayland && os.Getenv("WAYLAND_WAIT") != "0" {
		var err error
		if socket, err = waylandSocket(os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("WAYLAND_DISPLAY")); err != nil {
			log.Fatal(err)
		}
	}

	// One session bus for every run of the client, if the image has the
	// daemon.
	if _, err := os.Stat(dbusDaemon); err == nil {
		if err := startBus(); err != nil {
			log.Printf("%v, continuing without a session bus", err)
		} else {
			os.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+busSocket)
		}
	}

	// Before every start: wait for a display and for the compositor, which
	// restarts on hotplug, and detect the HDMI sink again.
	prepare := func(ctx context.Context) {
		if socket != "" {
			_, span := tracer.Start(ctx, "display.wait")
			if since := waitForDisplay(); !since.IsZero() {
				waitForNewSocket(socket, since, socketRestart)
			}
			span.End()
			_, span = tracer.Start(ctx, "wayland.wait")
			waitForSocket(socket, 0)
			span.End()
		}
		clean(strings.Fields(os.Getenv("KIOSK_CLEAN")))
		configure(ctx)
	}
	if os.Getenv("KIOSK_WATCH") == "display" {
		go watchDisplay(s, nil)
	}
	exit(supervise(s, os.Args[1:], prepare))
}

// clean deletes the files that match the patterns. Chromium keeps a lock in
// its profile, a link named after the host and the process. A Chromium that
// was killed leaves it, and the next one, in a new container, takes the
// profile for one in use and does not start.
func clean(patterns []string) {
	for _, pattern := range patterns {
		paths, err := filepath.Glob(pattern)
		if err != nil {
			log.Printf("KIOSK_CLEAN %s: %v", pattern, err)
			continue
		}
		for _, path := range paths {
			if err := os.Remove(path); err != nil {
				log.Printf("KIOSK_CLEAN: %v", err)
			}
		}
	}
}

// configure makes the detected HDMI output the ALSA default, and writes the
// server address and the audio settings into the default profile of
// Jellyfin Desktop. A failure is logged: the client starts anyway.
func configure(ctx context.Context) {
	values := map[string]map[string]any{}
	if url := os.Getenv("JELLYFIN_SERVER_URL"); url != "" {
		values["main"] = map[string]any{"userWebClient": url}
		log.Printf("server: %s", url)
	}
	jellyfin := os.Getenv("JELLYFIN_AUDIO") == "hdmi"
	if jellyfin || os.Getenv("KIOSK_AUDIO") == "hdmi" {
		preferred := sinkNames(cmp.Or(os.Getenv("KIOSK_AUDIO_SINK"), os.Getenv("JELLYFIN_AUDIO_SINK")))
		s := configureAudio(ctx, "/sys/class/input", "/dev/snd", os.Getenv("HOME"), preferred)
		if s != nil && jellyfin {
			values["audio"] = s
		}
	}
	if len(values) == 0 {
		return
	}
	_, span := tracer.Start(ctx, "settings.write")
	defer span.End()
	path, err := profileSettingsPath(dataDir())
	if err == nil {
		err = setSettings(path, values)
	}
	if err != nil {
		spanError(span, err)
		log.Printf("write the settings: %v", err)
	}
}

// sinkNames splits a comma-separated list of sink names into lower-case
// names, without spaces and empty names.
func sinkNames(list string) []string {
	var names []string
	for n := range strings.SplitSeq(list, ",") {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" {
			names = append(names, n)
		}
	}
	return names
}

// dataDir is where jellyfin-desktop keeps its profiles.
func dataDir() string {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		base = filepath.Join(os.Getenv("HOME"), ".local", "share")
	}
	return filepath.Join(base, "jellyfin-desktop")
}

// waylandSocket returns the path of the compositor socket, as libwayland
// resolves it: an absolute WAYLAND_DISPLAY is used as is, otherwise it is a
// name in XDG_RUNTIME_DIR.
func waylandSocket(runtimeDir, display string) (string, error) {
	if display == "" {
		display = "wayland-0"
	}
	if filepath.IsAbs(display) {
		return display, nil
	}
	if runtimeDir == "" {
		return "", fmt.Errorf("XDG_RUNTIME_DIR is not set")
	}
	return filepath.Join(runtimeDir, display), nil
}

// waitForSocket waits until path is a socket. A timeout of 0 waits forever.
// It reports whether the socket appeared.
func waitForSocket(path string, timeout time.Duration) bool {
	start := time.Now()
	lastLog := time.Time{}
	for {
		if fi, err := os.Stat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return true
		}
		if timeout > 0 && time.Since(start) >= timeout {
			return false
		}
		if timeout == 0 && time.Since(lastLog) >= 30*time.Second {
			log.Printf("waiting for %s", path)
			lastLog = time.Now()
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// nssFiles returns a passwd and a group file with one entry for uid and gid.
func nssFiles(uid, gid int, home string) (passwd, group string) {
	passwd = fmt.Sprintf("kiosk:x:%d:%d:kiosk:%s:/nonexistent\n", uid, gid, home)
	group = fmt.Sprintf("kiosk:x:%d:\n", gid)
	return passwd, group
}

// startBus starts dbus-daemon in the background and waits for its socket.
//
// dbus-daemon refuses to start if the uid has no passwd entry, and the pod
// can run as any uid. nss_wrapper gives dbus-daemon an entry for the
// current uid. Only dbus-daemon gets the preload. The daemon is a child of
// the launcher and serves every run of the client.
func startBus() error {
	passwd, group := nssFiles(os.Getuid(), os.Getgid(), os.Getenv("HOME"))
	if err := os.MkdirAll(nssDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(nssDir, "passwd"), []byte(passwd), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(nssDir, "group"), []byte(group), 0o600); err != nil {
		return err
	}
	_ = os.Remove(busSocket)

	cmd := exec.Command(dbusDaemon, "--session", "--address=unix:path="+busSocket,
		"--nofork", "--nopidfile", "--syslog-only")
	cmd.Env = append(os.Environ(),
		"LD_PRELOAD=libnss_wrapper.so",
		"NSS_WRAPPER_PASSWD="+filepath.Join(nssDir, "passwd"),
		"NSS_WRAPPER_GROUP="+filepath.Join(nssDir, "group"),
	)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start dbus-daemon: %w", err)
	}
	if !waitForSocket(busSocket, busWait) {
		return fmt.Errorf("dbus-daemon did not start within %s", busWait)
	}
	return nil
}
