package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// drmDir holds the DRM connectors, one directory per connector, such as
// card1-HDMI-A-1, with the kernel's hotplug state in its status file.
var drmDir = "/sys/class/drm"

// displayPoll is how often waitForDisplay reads the connectors.
var displayPoll = 2 * time.Second

// socketRestart is how long the launcher waits, after a display appears,
// for the compositor to restart with it.
const socketRestart = 10 * time.Second

// displayState reports whether a connector has a display connected, and
// whether the node has DRM connectors at all.
func displayState() (connected, connectors bool) {
	paths, _ := filepath.Glob(filepath.Join(drmDir, "card*-*", "status"))
	for _, p := range paths {
		status, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		connectors = true
		if string(bytes.TrimSpace(status)) == "connected" {
			return true, true
		}
	}
	return false, connectors
}

// waitForDisplay waits until a connector reports a display: a TV or
// receiver that is on and plugged in. A client started without a display
// gets a 0x0 window and exits. Without DRM connectors (a test, or another
// backend) it does not wait. If it waited, it returns the last time it saw
// no display, so the display appeared after it. Otherwise it returns the
// zero time.
//
// The kernel only knows the hotplug signal: a TV in standby that keeps it
// on counts as connected.
func waitForDisplay() time.Time {
	connected, connectors := displayState()
	if connected || !connectors {
		return time.Time{}
	}
	log.Print("no display connected, waiting for one")
	var absent time.Time
	for !connected {
		absent = time.Now()
		time.Sleep(displayPoll)
		connected, _ = displayState()
	}
	log.Print("display connected")
	return absent
}

// waitForNewSocket waits until the compositor socket at path was created
// after since, for at most timeout. Weston restarts when the displays
// change, and a client that connects to the weston that is about to stop
// would lose its display at once. If weston does not restart, the client
// starts anyway after the timeout.
func waitForNewSocket(path string, since time.Time, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fi, err := os.Stat(path); err == nil && fi.Mode()&os.ModeSocket != 0 && !fi.ModTime().Before(since) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// inputDir holds the input devices, one entry per device, such as event3.
var inputDir = "/sys/class/input"

// displaySnapshot describes the displays: the hotplug state and the EDID
// (the data block in which a display describes itself) of every
// connector. It changes when a cable moves to another port, and when
// another TV or receiver is connected to the same port.
func displaySnapshot() string {
	var b strings.Builder
	paths, _ := filepath.Glob(filepath.Join(drmDir, "card*-*"))
	for _, p := range paths {
		status, _ := os.ReadFile(filepath.Join(p, "status"))
		edid, _ := os.ReadFile(filepath.Join(p, "edid"))
		b.WriteString(filepath.Base(p))
		b.WriteByte(0)
		b.Write(status)
		b.WriteByte(0)
		b.Write(edid)
		b.WriteByte(0)
	}
	return b.String()
}

// inputSnapshot lists the input event devices.
func inputSnapshot() string {
	paths, _ := filepath.Glob(filepath.Join(inputDir, "event*"))
	return strings.Join(paths, " ")
}

// watchDisplay restarts the child of s when the displays change. A
// compositor learns about HDMI hotplug from udev events, and a container
// does not get those: they stay in the network namespace of the host. A
// compositor that starts again reads the connectors again.
//
// It also reports a change of the input devices. A device plugin hands
// them to the pod at pod start only, so a new keyboard or remote needs a
// new pod. It returns when done is closed.
func watchDisplay(s *supervisor, done <-chan struct{}) {
	displays, inputs := displaySnapshot(), inputSnapshot()
	for {
		select {
		case <-done:
			return
		case <-time.After(displayPoll):
		}
		if now := inputSnapshot(); now != inputs {
			inputs = now
			log.Print("the input devices changed since the start, delete the pod to use them")
		}
		if now := displaySnapshot(); now != displays {
			displays = now
			if s.restart() {
				log.Print("the displays changed, restarting")
			}
		}
	}
}
