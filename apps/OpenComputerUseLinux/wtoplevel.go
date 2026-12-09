package main

// Window activation on a wlroots compositor through zwlr_foreign_toplevel_management_v1. A Wayland session gives no
// other program a way to make a window active: EWMH needs an X server, and the AT-SPI grab_focus does nothing to a
// Wayland toplevel, so a key would be typed into whatever happened to be focused — measured on labwc 0.9.3, a
// freshly launched qterminal never became active and wtype typed into nothing. The protocol both asks for the
// activation and reports whether the compositor granted it, which is the proof the focus gate needs.

import (
	"errors"
	"strings"
	"sync"
	"time"
)

// The zwlr_foreign_toplevel_handle_v1 events and requests this client uses.
const (
	wtlTitle  = 0
	wtlAppID  = 1
	wtlState  = 4
	wtlDone   = 5
	wtlClosed = 6

	wtlActivate = 4
)

// The handle states that matter here (zwlr_foreign_toplevel_handle_v1.state).
const (
	wtlStateActivated = 2
)

// The manager's one event: a new toplevel handle.
const wtlManagerToplevel = 0

// wlrToplevel is one window as the compositor describes it.
type wlrToplevel struct {
	id     uint32
	title  string
	appID  string
	states map[uint32]bool
	closed bool
}

func (t *wlrToplevel) activated() bool { return t.states[wtlStateActivated] }

// toplevelBackend talks to the compositor's toplevel manager.
type toplevelBackend struct {
	conn    *wlConn
	manager uint32
	seat    uint32
	handles map[uint32]*wlrToplevel
}

var toplevelShared struct {
	sync.Mutex
	backend *toplevelBackend
}

// sharedToplevel connects to the compositor’s activation protocol when available.
func sharedToplevel() (*toplevelBackend, error) {
	toplevelShared.Lock()
	defer toplevelShared.Unlock()
	if backend := toplevelShared.backend; backend != nil && !backend.conn.connClosed() {
		return backend, nil
	}
	backend, err := connectToplevel()
	if err != nil {
		toplevelShared.backend = nil
		return nil, err
	}
	toplevelShared.backend = backend
	return backend, nil
}

func connectToplevel() (*toplevelBackend, error) {
	path, err := waylandSocketPath()
	if err != nil {
		return nil, err
	}
	conn, err := dialWayland(path)
	if err != nil {
		return nil, err
	}
	conn.conn.SetDeadline(time.Now().Add(connectTimeout))
	registry, globals, err := listGlobals(conn)
	if err != nil {
		conn.conn.Close()
		return nil, err
	}
	manager, ok := findGlobal(globals, "zwlr_foreign_toplevel_manager_v1")
	if !ok {
		conn.conn.Close()
		return nil, errors.New("this compositor does not advertise zwlr_foreign_toplevel_manager_v1, so a window cannot be made active through it")
	}
	seat, ok := findGlobal(globals, "wl_seat")
	if !ok {
		conn.conn.Close()
		return nil, errors.New("this compositor advertises no wl_seat, so there is nothing to activate a window on")
	}
	managerID, err := conn.bind(registry, manager, min(manager.version, 3))
	if err != nil {
		conn.conn.Close()
		return nil, err
	}
	seatID, err := conn.bind(registry, seat, min(seat.version, 1))
	if err != nil {
		conn.conn.Close()
		return nil, err
	}
	backend := &toplevelBackend{conn: conn, manager: managerID, seat: seatID, handles: map[uint32]*wlrToplevel{}}
	if err := backend.refresh(); err != nil {
		conn.conn.Close()
		return nil, err
	}
	conn.conn.SetDeadline(time.Time{})
	return backend, nil
}

// refresh reads what the compositor says about every window it manages.
func (t *toplevelBackend) refresh() error {
	return roundTrip(t.conn, func(message wlMessage) {
		args := message.reader()
		if message.object == t.manager && message.opcode == wtlManagerToplevel {
			handle := args.uint()
			if _, seen := t.handles[handle]; !seen {
				t.handles[handle] = &wlrToplevel{id: handle, states: map[uint32]bool{}}
			}
			return
		}
		handle := t.handles[message.object]
		if handle == nil {
			return
		}
		switch message.opcode {
		case wtlTitle:
			handle.title = args.text()
		case wtlAppID:
			handle.appID = args.text()
		case wtlState:
			// An array of uint32: its length in bytes, then the states it holds, which replace what was known.
			length := int(args.uint())
			states := map[uint32]bool{}
			for read := 0; read < length; read += 4 {
				states[args.uint()] = true
			}
			handle.states = states
		case wtlClosed:
			handle.closed = true
		}
	})
}

// matchWindow requires a single handle for the given app and exact window title.
func (t *toplevelBackend) matchWindow(title, appID string) *wlrToplevel {
	if appID == "" || title == "" {
		return nil
	}
	var match *wlrToplevel
	for _, handle := range t.handles {
		if handle.closed || handle.title != title || !strings.EqualFold(handle.appID, appID) {
			continue
		}
		if match != nil {
			return nil
		}
		match = handle
	}
	return match
}

func (t *toplevelBackend) handleActive(id uint32) bool {
	handle := t.handles[id]
	return handle != nil && !handle.closed && handle.activated()
}

// activateWindow returns the confirmed handle ID, or zero if activation is unconfirmed.
func (t *toplevelBackend) activateWindow(title, appID string) (uint32, error) {
	if err := t.refresh(); err != nil {
		return 0, err
	}
	handle := t.matchWindow(title, appID)
	if handle == nil {
		return 0, nil
	}
	if !handle.activated() {
		if err := t.conn.send(handle.id, wtlActivate, (&wlBody{}).uint(t.seat)); err != nil {
			return 0, err
		}
		if err := t.refresh(); err != nil {
			return 0, err
		}
	}
	if !t.handleActive(handle.id) {
		return 0, nil
	}
	return handle.id, nil
}
