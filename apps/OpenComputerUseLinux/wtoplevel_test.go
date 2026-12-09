package main

import (
	"net"
	"path/filepath"
	"strings"
	"testing"
)

func resetToplevel() {
	toplevelShared.Lock()
	defer toplevelShared.Unlock()
	if backend := toplevelShared.backend; backend != nil {
		backend.conn.conn.Close()
	}
	toplevelShared.backend = nil
}

func TestForeignToplevelActivatesWithOpcode4(t *testing.T) {
	runToplevelActivationTest(t, true)
}

func TestForeignToplevelUnconfirmedActivationIsRejected(t *testing.T) {
	runToplevelActivationTest(t, false)
}

func runToplevelActivationTest(t *testing.T, grant bool) {
	dir := t.TempDir()
	listener, err := net.Listen("unix", filepath.Join(dir, "wayland-test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })

	var activateOpcodes []uint16
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var registry, manager, handleID uint32
		handleID = 100
		for {
			msg, err := readServerMsg(conn)
			if err != nil {
				return
			}
			switch {
			case msg.object == wlDisplayID && msg.opcode == wlDisplayGetRegistry:
				r := &serverReader{buf: msg.args}
				registry = r.uint()
				conn.Write(serverMessage(registry, wlRegistryGlobal, serverUint(1), serverText("wl_seat"), serverUint(7)))
				conn.Write(serverMessage(registry, wlRegistryGlobal, serverUint(2), serverText("zwlr_foreign_toplevel_manager_v1"), serverUint(3)))
			case msg.object == wlDisplayID && msg.opcode == wlDisplaySync:
				r := &serverReader{buf: msg.args}
				cb := r.uint()
				conn.Write(serverMessage(cb, wlCallbackDone, serverUint(1)))
			case msg.object == registry && msg.opcode == wlRegistryBind:
				r := &serverReader{buf: msg.args}
				r.uint()
				iface := r.text()
				r.uint()
				id := r.uint()
				if iface == "zwlr_foreign_toplevel_manager_v1" {
					manager = id
					conn.Write(serverMessage(manager, wtlManagerToplevel, serverUint(handleID)))
					conn.Write(serverMessage(handleID, wtlAppID, serverText("qterminal")))
					conn.Write(serverMessage(handleID, wtlTitle, serverText("Shell No. 1")))
					conn.Write(serverMessage(handleID, wtlState, serverUint(0))) // empty state array
					conn.Write(serverMessage(handleID, wtlDone))
				}
			case msg.object == handleID:
				activateOpcodes = append(activateOpcodes, msg.opcode)
				if msg.opcode == wtlActivate && grant {
					conn.Write(serverMessage(handleID, wtlState, serverUint(4), serverUint(wtlStateActivated)))
					conn.Write(serverMessage(handleID, wtlDone))
				}
			}
		}
	}()

	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("WAYLAND_DISPLAY", "wayland-test")
	resetToplevel()
	t.Cleanup(resetToplevel)

	backend, err := sharedToplevel()
	if err != nil {
		t.Fatalf("sharedToplevel: %v", err)
	}
	if backend.handleActive(100) {
		t.Fatal("new handle unexpectedly active")
	}
	handle, err := backend.activateWindow("Shell No. 1", "qterminal")
	if grant && (err != nil || handle != 100) {
		t.Fatalf("activateWindow = %v, %v, want handle 100", handle, err)
	}
	if !grant && (err != nil || handle != 0) {
		t.Fatalf("unconfirmed activation = %v, %v, want no handle", handle, err)
	}
	if backend.handleActive(100) != grant {
		t.Fatalf("handle active = %v, want %v", backend.handleActive(100), grant)
	}
	resetToplevel()
	<-done
	if len(activateOpcodes) != 1 || activateOpcodes[0] != wtlActivate {
		t.Fatalf("opcodes sent = %v, want [%d] (wtlActivate)", activateOpcodes, wtlActivate)
	}
}

func readServerMsg(conn net.Conn) (recordedMessage, error) {
	header := make([]byte, 8)
	if _, err := ioReadFull(conn, header); err != nil {
		return recordedMessage{}, err
	}
	r := &serverReader{buf: header}
	obj := r.uint()
	word := r.uint()
	size := int(word >> 16)
	args := make([]byte, size-8)
	if len(args) > 0 {
		if _, err := ioReadFull(conn, args); err != nil {
			return recordedMessage{}, err
		}
	}
	return recordedMessage{object: obj, opcode: uint16(word), args: args}, nil
}

func ioReadFull(conn net.Conn, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := conn.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func TestWaylandKeyRefusesEvenWhenToolkitReportsActive(t *testing.T) {
	t.Cleanup(sessionKindForTest("wayland"))
	bus := startFakeBus(t, "")
	peer := newFakeApp(t, bus, "gtk")
	peer.add(t, &fakeNode{path: "/f/window", name: "Editor", grabFocus: true,
		states: states(stateActive, stateShowing, stateVisible)})
	window := bus.client(t).node(peer.name, "/f/window")
	backend, args, stdin := fakeWtype(t, 0, "")
	wtypeProbe.Lock()
	asked, path, probeErr := wtypeProbe.asked, wtypeProbe.path, wtypeProbe.err
	wtypeProbe.asked, wtypeProbe.path, wtypeProbe.err = true, backend.path, nil
	wtypeProbe.Unlock()
	t.Cleanup(func() {
		wtypeProbe.Lock()
		wtypeProbe.asked, wtypeProbe.path, wtypeProbe.err = asked, path, probeErr
		wtypeProbe.Unlock()
	})
	_, err := performKey(appInfo{name: "Editor"}, window, "Return")
	if err == nil || !strings.Contains(err.Error(), "keyboard receiver cannot be verified") {
		t.Fatalf("unverified key delivery: %v", err)
	}
	if peer.called("Component.GrabFocus") || len(args()) != 0 || stdin() != "" {
		t.Fatal("unverified Wayland input reached an input backend")
	}
}

func TestForeignToplevelRequiresUniqueAppAndTitle(t *testing.T) {
	target := &wlrToplevel{id: 1, appID: "editor", title: "Target"}
	other := &wlrToplevel{id: 2, appID: "editor", title: "Other", states: map[uint32]bool{wtlStateActivated: true}}
	backend := toplevelBackend{handles: map[uint32]*wlrToplevel{1: target, 2: other}}
	if got := backend.matchWindow("Target", "editor"); got != target {
		t.Fatalf("matched %v rather than target window", got)
	}
	other.title = "Target"
	if got := backend.matchWindow("Target", "editor"); got != nil {
		t.Fatalf("accepted ambiguous window: %v", got)
	}
}
