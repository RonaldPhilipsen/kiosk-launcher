package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWaylandSocket(t *testing.T) {
	tests := []struct {
		runtimeDir, display, want string
		wantErr                   bool
	}{
		{"/tmp/run", "wayland-1", "/tmp/run/wayland-1", false},
		{"/tmp/run", "", "/tmp/run/wayland-0", false},
		{"", "/sock/wayland-1", "/sock/wayland-1", false},
		{"", "wayland-1", "", true},
	}
	for _, tt := range tests {
		got, err := waylandSocket(tt.runtimeDir, tt.display)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("waylandSocket(%q, %q) = %q, %v; want %q, error %v",
				tt.runtimeDir, tt.display, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestNSSFiles(t *testing.T) {
	passwd, group := nssFiles(100, 103, "/config")
	if passwd != "kiosk:x:100:103:kiosk:/config:/nonexistent\n" {
		t.Errorf("passwd = %q", passwd)
	}
	if group != "kiosk:x:103:\n" {
		t.Errorf("group = %q", group)
	}
}

func TestWaitForSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sock")
	if waitForSocket(path, 200*time.Millisecond) {
		t.Fatal("expected a timeout without a socket")
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if !waitForSocket(path, time.Second) {
		t.Fatal("expected the socket to be found")
	}
}

func TestClean(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"SingletonLock", "SingletonCookie", "Cookies"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A dangling link, as Chromium's lock is.
	if err := os.Symlink("host-42", filepath.Join(dir, "SingletonSocket")); err != nil {
		t.Fatal(err)
	}
	clean([]string{filepath.Join(dir, "Singleton*"), filepath.Join(dir, "none*"), "[bad"})
	left, _ := os.ReadDir(dir)
	if len(left) != 1 || left[0].Name() != "Cookies" {
		t.Errorf("after clean: %v; want only Cookies", left)
	}
}
