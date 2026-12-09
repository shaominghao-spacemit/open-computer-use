package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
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

func TestReadLabwcViewsSelectsLiveWaylandInstance(t *testing.T) {
	runtimeDir := t.TempDir()
	labwcDir := filepath.Join(runtimeDir, "labwc")
	if err := os.Mkdir(labwcDir, 0700); err != nil {
		t.Fatal(err)
	}

	writeLabwcSnapshot(t, filepath.Join(labwcDir, "views-101.json"), 101, "wayland-0")
	writeLabwcSnapshot(t, filepath.Join(labwcDir, "views-202.json"), os.Getpid(), "wayland-1")
	writeLabwcSnapshot(t, filepath.Join(labwcDir, "views-303.json"), 99999999, "wayland-1")

	t.Setenv("LABWC_COMPUTER_USE_VIEWS_PATH", "")
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("WAYLAND_DISPLAY", "wayland-1")

	doc, err := readLabwcViews()
	if err != nil {
		t.Fatalf("readLabwcViews failed: %v", err)
	}
	if doc.PID != os.Getpid() || doc.WaylandDisplay != "wayland-1" {
		t.Fatalf("selected wrong compositor snapshot: pid=%d display=%q", doc.PID, doc.WaylandDisplay)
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
