package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeLabwcSnapshot(t *testing.T, path string, pid int, display string) {
	t.Helper()
	doc := labwcViewsDocument{
		Version:        1,
		PID:            pid,
		WaylandDisplay: display,
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestReadLabwcViewsMatchesFullSocketPath(t *testing.T) {
	runtimeDir := t.TempDir()
	otherDir := t.TempDir()
	labwcDir := filepath.Join(runtimeDir, "labwc")
	if err := os.Mkdir(labwcDir, 0700); err != nil {
		t.Fatal(err)
	}

	socket := filepath.Join(runtimeDir, "wayland-1")
	otherSocket := filepath.Join(otherDir, "wayland-1")
	for _, path := range []string{socket, otherSocket} {
		listener, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { listener.Close() })
	}

	t.Setenv("LABWC_COMPUTER_USE_VIEWS_PATH", "")
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	pid := os.Getpid()
	path := filepath.Join(labwcDir, fmt.Sprintf("views-%d.json", pid))
	// Both listeners have the same peer PID. Only path matching distinguishes them.
	for _, tc := range []struct {
		name, display, recorded string
		want                    bool
	}{
		{"relative name", "wayland-1", "wayland-1", true},
		{"absolute path to same socket", socket, "wayland-1", true},
		{"absolute path in snapshot", "wayland-1", socket, true},
		{"same basename in different directory", otherSocket, "wayland-1", false},
		{"missing display in snapshot", socket, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WAYLAND_DISPLAY", tc.display)
			writeLabwcSnapshot(t, path, pid, tc.recorded)
			doc, err := readLabwcViews()
			if !tc.want {
				if doc != nil || !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("got snapshot %v, error %v; want no matching snapshot", doc, err)
				}
				return
			}
			if err != nil || doc == nil || doc.PID != pid || doc.WaylandDisplay != tc.recorded {
				t.Fatalf("got snapshot %v, error %v; want matching peer and display", doc, err)
			}
		})
	}
}

func TestReadLabwcViewsRequiresSocketPeerPID(t *testing.T) {
	runtimeDir := t.TempDir()
	labwcDir := filepath.Join(runtimeDir, "labwc")
	if err := os.Mkdir(labwcDir, 0700); err != nil {
		t.Fatal(err)
	}
	const display = "wayland-1"
	listener, err := net.Listen("unix", filepath.Join(runtimeDir, display))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	t.Setenv("LABWC_COMPUTER_USE_VIEWS_PATH", "")
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("WAYLAND_DISPLAY", display)

	peerPID, otherPID := os.Getpid(), os.Getppid()
	peerPath := filepath.Join(labwcDir, fmt.Sprintf("views-%d.json", peerPID))
	otherPath := filepath.Join(labwcDir, fmt.Sprintf("views-%d.json", otherPID))
	// The parent is live but is not the socket peer, as in the stale PID reuse case.
	writeLabwcSnapshot(t, otherPath, otherPID, display)
	if doc, err := readLabwcViews(); doc != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("accepted non-peer snapshot %v, error %v", doc, err)
	}
	writeLabwcSnapshot(t, peerPath, peerPID, display)
	if doc, err := readLabwcViews(); err != nil || doc == nil || doc.PID != peerPID {
		t.Fatalf("did not select the peer's snapshot: %v, %v", doc, err)
	}
	writeLabwcSnapshot(t, peerPath, otherPID, display)
	if doc, err := readLabwcViews(); doc != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("accepted mismatched PID inside peer snapshot %v, error %v", doc, err)
	}
}

func TestReadLabwcViewsOverrideRemainsExplicit(t *testing.T) {
	tempDir := t.TempDir()
	jsonPath := filepath.Join(tempDir, "views.json")
	writeLabwcSnapshot(t, jsonPath, 1234, "wayland-0")

	t.Setenv("LABWC_COMPUTER_USE_VIEWS_PATH", jsonPath)
	doc, err := readLabwcViews()
	if err != nil {
		t.Fatalf("read override snapshot: %v", err)
	}
	if doc.PID != 1234 {
		t.Fatalf("expected explicit override pid 1234, got %d", doc.PID)
	}
}

func TestReadLabwcViewsRejectsFIFOWithoutWaitingForWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "views.json")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LABWC_COMPUTER_USE_VIEWS_PATH", path)

	type result struct {
		doc *labwcViewsDocument
		err error
	}
	done := make(chan result, 1)
	go func() {
		doc, err := readLabwcViews()
		done <- result{doc, err}
	}()
	select {
	case got := <-done:
		if got.doc != nil || got.err == nil || !strings.Contains(got.err.Error(), "not a regular file") {
			t.Fatalf("FIFO produced snapshot %v, error %v", got.doc, got.err)
		}
	case <-time.After(2 * time.Second):
		// Unblock a regressed reader before failing the test.
		if writer, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			writer.Close()
		}
		t.Fatal("snapshot read waited for a FIFO writer")
	}
}

func TestReadLabwcViewsFileSizeLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "views.json")
	const snapshot = `{"version":1,"views":[]}`
	for _, size := range []int{maxLabwcSnapshotBytes, maxLabwcSnapshotBytes + 1} {
		// Pad valid JSON so a parser error cannot masquerade as a size refusal.
		data := snapshot + strings.Repeat(" ", size-len(snapshot))
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		doc, err := readLabwcViewsFile(path)
		if size == maxLabwcSnapshotBytes {
			if err != nil || doc == nil || doc.Version != 1 {
				t.Fatalf("snapshot at limit: got %v, error %v", doc, err)
			}
		} else if doc != nil || err == nil || !strings.Contains(err.Error(), "exceeds the size limit") {
			t.Fatalf("snapshot above limit: got %v, error %v", doc, err)
		}
	}
}

func TestReadLabwcViews(t *testing.T) {
	tempDir := t.TempDir()
	jsonPath := filepath.Join(tempDir, "views.json")

	doc := labwcViewsDocument{
		Version:        1,
		PID:            os.Getpid(),
		WaylandDisplay: "wayland-0",
		Views: []labwcView{
			{
				ID:        1,
				PID:       1234,
				AppID:     "qterminal",
				Title:     "user@host: ~",
				Type:      "xdg_shell",
				Workspace: "1",
				Output:    "HDMI-A-1",
				Activated: true,
				Visible:   true,
				Frame:     labwcBox{X: 100, Y: 100, Width: 800, Height: 600},
				Content:   labwcBox{X: 102, Y: 130, Width: 796, Height: 566},
			},
			{
				ID:      2,
				PID:     5678,
				AppID:   "bibit-gui",
				Title:   "BiBit 悬浮球",
				Type:    "xdg_shell",
				Visible: false,
				Frame:   labwcBox{X: 1800, Y: 20, Width: 100, Height: 100},
			},
		},
	}

	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jsonPath, data, 0600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("LABWC_COMPUTER_USE_VIEWS_PATH", jsonPath)

	readDoc, err := readLabwcViews()
	if err != nil {
		t.Fatalf("readLabwcViews failed: %v", err)
	}
	if len(readDoc.Views) != 2 {
		t.Fatalf("expected 2 views, got %d", len(readDoc.Views))
	}

	v := findLabwcView(readDoc, "", "", 1234)
	if v == nil || v.AppID != "qterminal" {
		t.Fatalf("find by PID 1234 failed: %v", v)
	}

	v = findLabwcView(readDoc, "BiBit 悬浮球", "", 0)
	if v == nil || v.PID != 5678 {
		t.Fatalf("find by title failed: %v", v)
	}

	v = findLabwcView(readDoc, "", "qterminal", 0)
	if v == nil || v.PID != 1234 {
		t.Fatalf("find by app_id failed: %v", v)
	}
}

func TestFindLabwcViewDisambiguatesSamePID(t *testing.T) {
	for _, firstVisible := range []bool{true, false} {
		doc := &labwcViewsDocument{Views: []labwcView{
			{ID: 1, PID: 1234, Title: "Other", AppID: "editor", Visible: firstVisible},
			{ID: 2, PID: 1234, Title: "Target", AppID: "editor", Visible: true},
			{ID: 3, PID: 5678, Title: "Target", AppID: "editor", Visible: true},
		}}
		match := findLabwcView(doc, "Target", "editor", 1234)
		if match == nil || match.ID != 2 || !match.Visible {
			t.Fatalf("first visible=%v: selected wrong view: %v", firstVisible, match)
		}
		if match := findLabwcView(doc, "", "editor", 1234); match != nil {
			t.Fatalf("PID and app ID matched more than one window: %v", match)
		}
		if match := findLabwcView(doc, "Target", "", 9999); match != nil {
			t.Fatalf("matched a different process: %v", match)
		}
		if match := findLabwcView(doc, "Targ", "", 1234); match != nil {
			t.Fatalf("matched a title fragment: %v", match)
		}
		doc.Views[0].Title = "Target"
		if match := findLabwcView(doc, "Target", "editor", 1234); match != nil {
			t.Fatalf("visibility must not break a tie between identical titles: %v", match)
		}
	}
}

func TestLabwcElementCoordinatesUseContentOrigin(t *testing.T) {
	t.Cleanup(sessionKindForTest("wayland"))
	bus := startFakeBus(t, "")
	app := newFakeApp(t, bus, "qt")
	app.add(t, &fakeNode{path: "/f/window", name: "Editor"})
	window := bus.client(t).node(app.name, "/f/window")

	snapshot := labwcViewsDocument{Views: []labwcView{{
		PID: os.Getpid(), Title: "Editor", Visible: true,
		Frame:   labwcBox{X: 100, Y: 50, Width: 402, Height: 327},
		Content: labwcBox{X: 101, Y: 76, Width: 400, Height: 300},
	}}}
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "views.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LABWC_COMPUTER_USE_VIEWS_PATH", path)

	bounds, fromLabwc := windowScreenFrame(window, os.Getpid())
	if !fromLabwc || bounds == nil || *bounds != (frame{X: 101, Y: 76, Width: 400, Height: 300}) {
		t.Fatalf("expected client-area bounds from labwc, got %v, %v", bounds, fromLabwc)
	}
	element := &elementRecord{Frame: &frame{X: 7, Y: 8, Width: 20, Height: 10}}
	if x, y, err := screenPoint(bounds, element, nil, nil); err != nil || x != 118 || y != 89 {
		t.Fatalf("client-relative element center = %d,%d (%v), want 118,89", x, y, err)
	}
}
