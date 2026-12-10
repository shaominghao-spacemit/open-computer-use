package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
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
	socket, err := waylandSocketPath()
	if err != nil {
		return nil, err
	}
	pid, err := waylandPeerPID(socket)
	if err != nil {
		return nil, fmt.Errorf("identify Wayland socket peer: %w", err)
	}

	// The exporter names the file after its own PID. Other live processes, including
	// those that reused a crashed compositor's PID, cannot supply candidates here.
	path := filepath.Join(runtimeDir, "labwc", fmt.Sprintf("views-%d.json", pid))
	doc, err := readLabwcViewsFile(path)
	if err != nil {
		return nil, err
	}
	if doc.Version != 1 || doc.PID != pid || doc.WaylandDisplay == "" {
		return nil, os.ErrNotExist
	}
	display := doc.WaylandDisplay
	if !filepath.IsAbs(display) {
		display = filepath.Join(runtimeDir, display)
	}
	if filepath.Clean(display) != filepath.Clean(socket) {
		return nil, os.ErrNotExist
	}
	return doc, nil
}

// Read kernel credentials from the connected socket without issuing any Wayland requests.
func waylandPeerPID(path string) (int, error) {
	conn, err := net.DialTimeout("unix", path, connectTimeout)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	if cred.Pid <= 0 {
		return 0, errors.New("Wayland peer PID is unavailable")
	}
	return int(cred.Pid), nil
}

// A geometry snapshot is optional; bound memory and JSON parsing even if a file grows after Stat.
const maxLabwcSnapshotBytes = 4 * 1024 * 1024

func readLabwcViewsFile(path string) (*labwcViewsDocument, error) {
	// A misconfigured path may name a FIFO. Open without waiting for a writer,
	// then validate the opened object rather than checking the path before open.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("labwc snapshot is not a regular file")
	}
	if info.Size() > maxLabwcSnapshotBytes {
		return nil, errors.New("labwc snapshot exceeds the size limit")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxLabwcSnapshotBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxLabwcSnapshotBytes {
		return nil, errors.New("labwc snapshot exceeds the size limit")
	}
	var doc labwcViewsDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

// findLabwcView requires a unique match for all supplied identifiers.
func findLabwcView(doc *labwcViewsDocument, windowTitle, appName string, pid int) *labwcView {
	if doc == nil || (pid <= 0 && windowTitle == "" && appName == "") {
		return nil
	}
	var match *labwcView
	for i := range doc.Views {
		view := &doc.Views[i]
		if (pid > 0 && view.PID != pid) ||
			(windowTitle != "" && view.Title != windowTitle) ||
			(appName != "" && !strings.EqualFold(view.AppID, appName)) {
			continue
		}
		if match != nil {
			return nil
		}
		match = view
	}
	return match
}
