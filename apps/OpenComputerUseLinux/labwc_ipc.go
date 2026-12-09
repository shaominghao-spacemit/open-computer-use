package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// labwcViewsDocument matches the JSON schema exported by computer-usable-labwc.
type labwcViewsDocument struct {
	Version        int         `json:"version"`
	PID            int         `json:"pid"`
	WaylandDisplay string      `json:"wayland_display"`
	Views          []labwcView `json:"views"`
}

type labwcView struct {
	ID         uint64   `json:"id"`
	PID        int      `json:"pid"`
	AppID      string   `json:"app_id"`
	Title      string   `json:"title"`
	Type       string   `json:"type"`
	Workspace  string   `json:"workspace"`
	Output     string   `json:"output"`
	Activated  bool     `json:"activated"`
	Minimized  bool     `json:"minimized"`
	Maximized  bool     `json:"maximized"`
	Fullscreen bool     `json:"fullscreen"`
	Shaded     bool     `json:"shaded"`
	Visible    bool     `json:"visible"`
	Frame      labwcBox `json:"frame"`
	Content    labwcBox `json:"content"`
}

type labwcBox struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

func readLabwcViews() (*labwcViewsDocument, error) {
	if override := os.Getenv("LABWC_COMPUTER_USE_VIEWS_PATH"); override != "" {
		return readLabwcViewsFile(override)
	}

	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		return nil, os.ErrNotExist
	}
	paths, err := filepath.Glob(filepath.Join(runtimeDir, "labwc", "views-*.json"))
	if err != nil || len(paths) == 0 {
		return nil, os.ErrNotExist
	}

	waylandDisplay := os.Getenv("WAYLAND_DISPLAY")
	var live []*labwcViewsDocument
	for _, path := range paths {
		doc, err := readLabwcViewsFile(path)
		if err != nil || doc.Version != 1 || doc.PID <= 0 || !processIsAlive(doc.PID) {
			continue
		}
		if waylandDisplay != "" && doc.WaylandDisplay != waylandDisplay {
			continue
		}
		live = append(live, doc)
	}
	if len(live) == 1 {
		return live[0], nil
	}
	if len(live) > 1 {
		return nil, errors.New("multiple live labwc snapshots match this Wayland session")
	}
	return nil, os.ErrNotExist
}

func readLabwcViewsFile(path string) (*labwcViewsDocument, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc labwcViewsDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

func processIsAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// findLabwcView matches a view by PID, app title, and app_id.
func findLabwcView(doc *labwcViewsDocument, windowTitle, appName string, pid int) *labwcView {
	if doc == nil || len(doc.Views) == 0 {
		return nil
	}
	// 1. Direct PID match if valid
	if pid > 0 {
		for i := range doc.Views {
			v := &doc.Views[i]
			if v.PID == pid {
				return v
			}
		}
	}
	// 2. Match by window title (exact or contained)
	if windowTitle != "" {
		for i := range doc.Views {
			v := &doc.Views[i]
			if strings.EqualFold(v.Title, windowTitle) || strings.Contains(strings.ToLower(v.Title), strings.ToLower(windowTitle)) {
				return v
			}
		}
	}
	// 3. Match by app_id
	if appName != "" {
		for i := range doc.Views {
			v := &doc.Views[i]
			if strings.EqualFold(v.AppID, appName) {
				return v
			}
		}
	}
	return nil
}
