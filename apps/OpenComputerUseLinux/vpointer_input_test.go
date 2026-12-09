package main

// A compositor stand-in for the virtual pointer: it speaks the Wayland wire format on its own, so what the runtime
// puts on the socket is checked against the protocol rather than against the runtime's own encoder.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- the compositor's own encoder and decoder ---------------------------------

func serverUint(value uint32) []byte { return binary.LittleEndian.AppendUint32(nil, value) }

func serverInt(value int32) []byte { return serverUint(uint32(value)) }

func serverFixed(value float64) []byte {
	return serverInt(int32(value * 256))
}

// serverText writes a string the way the protocol does: the length including its NUL, the bytes, the NUL, then the
// padding that reaches a word boundary.
func serverText(value string) []byte {
	out := serverUint(uint32(len(value) + 1))
	out = append(out, value...)
	out = append(out, 0)
	for len(out)%4 != 0 {
		out = append(out, 0)
	}
	return out
}

func serverMessage(object uint32, opcode uint16, parts ...[]byte) []byte {
	var args []byte
	for _, part := range parts {
		args = append(args, part...)
	}
	header := serverUint(object)
	header = append(header, serverUint(uint32(8+len(args))<<16|uint32(opcode))...)
	return append(header, args...)
}

type serverReader struct {
	buf []byte
	at  int
}

func (r *serverReader) uint() uint32 {
	if r.at+4 > len(r.buf) {
		return 0
	}
	value := binary.LittleEndian.Uint32(r.buf[r.at:])
	r.at += 4
	return value
}

func (r *serverReader) text() string {
	length := int(r.uint())
	if length < 1 || r.at+length > len(r.buf) {
		return ""
	}
	value := string(r.buf[r.at : r.at+length-1])
	r.at += (length + 3) &^ 3
	return value
}

// --- the stand-in -------------------------------------------------------------

type recordedMessage struct {
	object uint32
	opcode uint16
	args   []byte
}

func (m recordedMessage) uints() []uint32 {
	var values []uint32
	for at := 0; at+4 <= len(m.args); at += 4 {
		values = append(values, binary.LittleEndian.Uint32(m.args[at:]))
	}
	return values
}

type fakeCompositor struct {
	t      *testing.T
	dir    string
	width  int
	height int
	// manager, seat and output are what the registry advertises.
	manager bool

	mu       sync.Mutex
	recorded []recordedMessage
	// pointer is the object id the client created its virtual pointer as.
	pointer   uint32
	managerID uint32
	errors    []string
}

func newFakeCompositor(t *testing.T, width, height int, manager bool) *fakeCompositor {
	t.Helper()
	dir := t.TempDir()
	compositor := &fakeCompositor{t: t, dir: dir, width: width, height: height, manager: manager}
	listener, err := net.Listen("unix", filepath.Join(dir, "wayland-test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go compositor.serve(conn)
		}
	}()
	return compositor
}

// serve answers what the client asks for and records everything.
func (f *fakeCompositor) serve(conn net.Conn) {
	defer conn.Close()
	registry := uint32(0)
	for {
		header := make([]byte, 8)
		if _, err := io.ReadFull(conn, header); err != nil {
			return
		}
		word := binary.LittleEndian.Uint32(header[4:])
		size := int(word >> 16)
		if size < 8 || size > 1<<20 {
			f.fail(fmt.Sprintf("a client message of %d bytes", size))
			return
		}
		args := make([]byte, size-8)
		if _, err := io.ReadFull(conn, args); err != nil {
			return
		}
		message := recordedMessage{object: binary.LittleEndian.Uint32(header), opcode: uint16(word), args: args}
		f.mu.Lock()
		f.recorded = append(f.recorded, message)
		f.mu.Unlock()
		switch {
		case message.object == wlDisplayID && message.opcode == wlDisplayGetRegistry:
			reader := &serverReader{buf: args}
			registry = reader.uint()
			f.advertise(conn, registry)
		case message.object == wlDisplayID && message.opcode == wlDisplaySync:
			reader := &serverReader{buf: args}
			callback := reader.uint()
			conn.Write(serverMessage(callback, wlCallbackDone, serverUint(1)))
		case message.object == registry && message.opcode == wlRegistryBind:
			reader := &serverReader{buf: args}
			reader.uint() // global name
			iface := reader.text()
			reader.uint() // version
			id := reader.uint()
			switch iface {
			case "wl_output":
				f.describeOutput(conn, id)
			case "wl_seat":
				conn.Write(serverMessage(id, wlSeatCapabilities, serverUint(1))) // a pointer
			case "zwlr_virtual_pointer_manager_v1":
				f.mu.Lock()
				f.managerID = id
				f.mu.Unlock()
			}
		case message.opcode == vlrCreatePointer && message.object == f.managerOf():
			reader := &serverReader{buf: args}
			reader.uint() // seat
			pointer := reader.uint()
			f.mu.Lock()
			f.pointer = pointer
			f.mu.Unlock()
		}
	}
}

func (f *fakeCompositor) managerOf() uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.managerID
}

func (f *fakeCompositor) advertise(conn net.Conn, registry uint32) {
	conn.Write(serverMessage(registry, wlRegistryGlobal, serverUint(1), serverText("wl_seat"), serverUint(7)))
	conn.Write(serverMessage(registry, wlRegistryGlobal, serverUint(2), serverText("wl_output"), serverUint(4)))
	if f.manager {
		conn.Write(serverMessage(registry, wlRegistryGlobal, serverUint(3), serverText("zwlr_virtual_pointer_manager_v1"), serverUint(2)))
	}
}

func (f *fakeCompositor) describeOutput(conn net.Conn, id uint32) {
	conn.Write(serverMessage(id, wlOutputGeometry,
		serverInt(0), serverInt(0), serverInt(300), serverInt(200), serverInt(0),
		serverText("fake"), serverText("panel"), serverInt(0)))
	conn.Write(serverMessage(id, wlOutputMode,
		serverUint(1), serverInt(int32(f.width)), serverInt(int32(f.height)), serverInt(60000)))
	conn.Write(serverMessage(id, wlOutputScale, serverInt(1)))
}

func (f *fakeCompositor) fail(message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errors = append(f.errors, message)
}

// pointerEvents is what the client sent on its virtual pointer, once that many have arrived or the budget is spent.
func (f *fakeCompositor) pointerEvents(want int, within time.Duration) []recordedMessage {
	f.t.Helper()
	deadline := time.Now().Add(within)
	for {
		f.mu.Lock()
		pointer := f.pointer
		var events []recordedMessage
		for _, message := range f.recorded {
			if message.object == pointer && pointer != 0 {
				events = append(events, message)
			}
		}
		problems := append([]string(nil), f.errors...)
		f.mu.Unlock()
		for _, problem := range problems {
			f.t.Errorf("the client broke the protocol: %s", problem)
		}
		if len(events) >= want || time.Now().After(deadline) {
			return events
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// pointAt makes this process talk to the stand-in.
func (f *fakeCompositor) pointAt(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", f.dir)
	t.Setenv("WAYLAND_DISPLAY", "wayland-test")
	resetVpointer()
	t.Cleanup(resetVpointer)
}

// sessionKindForTest pins the display server the runtime believes it is on, and returns what restores it.
func sessionKindForTest(kind string) func() {
	sessionProbe.Lock()
	previous := sessionProbe.kind
	sessionProbe.kind = kind
	sessionProbe.Unlock()
	return func() {
		sessionProbe.Lock()
		sessionProbe.kind = previous
		sessionProbe.Unlock()
	}
}

func resetVpointer() {
	vpointerShared.Lock()
	defer vpointerShared.Unlock()
	if backend := vpointerShared.backend; backend != nil {
		backend.conn.conn.Close()
	}
	vpointerShared.backend = nil
}

// --- the tests ----------------------------------------------------------------

// A click is the pointer placed at the screenshot point, then a press and a release, each closed by a frame.
func TestVirtualPointerClicksWhereTheScreenshotSays(t *testing.T) {
	compositor := newFakeCompositor(t, 1920, 1080, true)
	compositor.pointAt(t)
	pointer, err := sharedVpointer()
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	if pointer.width != 1920 || pointer.height != 1080 {
		t.Fatalf("screen %dx%d, want 1920x1080", pointer.width, pointer.height)
	}
	if err := pointer.Click(400, 300, "left", 1); err != nil {
		t.Fatalf("Click: %v", err)
	}
	events := compositor.pointerEvents(6, 3*time.Second)
	if len(events) != 6 {
		t.Fatalf("%d events, want 6: %+v", len(events), events)
	}
	if events[0].opcode != vlrMotionAbsolute {
		t.Fatalf("first event opcode %d, want motion_absolute", events[0].opcode)
	}
	// time is the first word; the position and the space it is measured in follow.
	if got := events[0].uints()[1:]; len(got) < 4 || got[0] != 400 || got[1] != 300 || got[2] != 1920 || got[3] != 1080 {
		t.Fatalf("motion_absolute arguments %v, want [400 300 1920 1080]", got)
	}
	if events[1].opcode != vlrFrame || events[3].opcode != vlrFrame || events[5].opcode != vlrFrame {
		t.Fatalf("events are not closed by frames: %+v", events)
	}
	if events[2].opcode != vlrButton || events[2].uints()[1] != 0x110 || events[2].uints()[2] != pointerButtonPressed {
		t.Fatalf("press %+v", events[2].uints())
	}
	if events[4].opcode != vlrButton || events[4].uints()[2] != pointerButtonReleased {
		t.Fatalf("release %+v", events[4].uints())
	}
}

// A scroll carries its detents in the same frame as the amount, and the sign says which way the wheel turned.
func TestVirtualPointerScrollsWithDetents(t *testing.T) {
	for _, c := range []struct {
		direction string
		axis      uint32
		detents   int32
	}{{"down", pointerAxisVertical, 2}, {"up", pointerAxisVertical, -2}, {"right", pointerAxisHorizontal, 2}, {"left", pointerAxisHorizontal, -2}} {
		compositor := newFakeCompositor(t, 800, 600, true)
		compositor.pointAt(t)
		pointer, err := sharedVpointer()
		if err != nil {
			t.Fatalf("%s: connecting: %v", c.direction, err)
		}
		if err := pointer.Scroll(100, 120, c.direction, 2); err != nil {
			t.Fatalf("%s: Scroll: %v", c.direction, err)
		}
		events := compositor.pointerEvents(6, 3*time.Second)
		// motion_absolute and its frame come from placing the pointer; the axis part follows.
		if len(events) != 6 {
			t.Fatalf("%s: %d events, want 6", c.direction, len(events))
		}
		if events[2].opcode != vlrAxisSource || events[2].uints()[0] != pointerAxisSourceWheel {
			t.Fatalf("%s: axis source is not a wheel: %+v", c.direction, events[2].uints())
		}
		axis := events[3].uints()
		if events[3].opcode != vlrAxis || axis[1] != c.axis || int32(axis[2]) != int32(float64(c.detents)*scrollStep*256) {
			t.Fatalf("%s: axis %+v", c.direction, axis)
		}
		discrete := events[4].uints()
		if events[4].opcode != vlrAxisDiscrete || discrete[1] != c.axis || int32(discrete[3]) != c.detents {
			t.Fatalf("%s: axis_discrete %+v", c.direction, discrete)
		}
		if events[5].opcode != vlrFrame {
			t.Fatalf("%s: the scroll is not closed by a frame", c.direction)
		}
		resetVpointer()
	}
}

// A drag presses, moves across the travel in steps, then releases over the target.
func TestVirtualPointerDrags(t *testing.T) {
	compositor := newFakeCompositor(t, 1280, 720, true)
	compositor.pointAt(t)
	pointer, err := sharedVpointer()
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	plan := dragPlan(10, 20, 210, 120, dragTiming{hover: time.Millisecond, pickup: time.Millisecond, travel: 15 * time.Millisecond, dwell: time.Millisecond})
	if err := pointer.Drag(plan); err != nil {
		t.Fatalf("Drag: %v", err)
	}
	events := compositor.pointerEvents(len(plan)*2, 3*time.Second)
	var moves, presses, releases int
	for _, event := range events {
		switch event.opcode {
		case vlrMotionAbsolute:
			moves++
		case vlrButton:
			if event.uints()[2] == pointerButtonPressed {
				presses++
			} else {
				releases++
			}
		}
	}
	if presses != 1 || releases != 1 {
		t.Fatalf("%d presses and %d releases, want one each", presses, releases)
	}
	if moves != 1+dragMoves {
		t.Fatalf("%d moves, want the hover and %d across the travel", moves, dragMoves)
	}
	var last recordedMessage
	for _, event := range events {
		if event.opcode == vlrMotionAbsolute {
			last = event
		}
	}
	if got := last.uints(); len(got) < 3 || got[1] != 210 || got[2] != 120 {
		t.Fatalf("the last move is not the target: %+v", got)
	}
}

// A point outside the screen is refused before anything is sent: a clamped click would land somewhere the caller did
// not ask for.
func TestVirtualPointerRefusesAPointOffScreen(t *testing.T) {
	compositor := newFakeCompositor(t, 800, 600, true)
	compositor.pointAt(t)
	pointer, err := sharedVpointer()
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	err = pointer.Click(5000, 100, "left", 1)
	var typed *toolError
	if !errors.As(err, &typed) || typed.code != codeInvalidArgs {
		t.Fatalf("error = %v", err)
	}
	if !strings.Contains(err.Error(), "800x600") {
		t.Fatalf("the refusal does not say how big the screen is: %v", err)
	}
	if events := compositor.pointerEvents(1, 150*time.Millisecond); len(events) != 0 {
		t.Fatalf("a refused point still sent %+v", events)
	}
}

// A compositor without the global leaves the path unavailable, so the caller's other paths still get their turn.
func TestVirtualPointerWithoutTheGlobalIsUnavailable(t *testing.T) {
	compositor := newFakeCompositor(t, 800, 600, false)
	compositor.pointAt(t)
	if _, err := sharedVpointer(); err == nil {
		t.Fatal("a compositor without the protocol produced a backend")
	} else if !strings.Contains(err.Error(), "zwlr_virtual_pointer_manager_v1") {
		t.Fatalf("error does not name what is missing: %v", err)
	}
	attempt := pathAttempt("wlr virtual pointer", "wlr_virtual_pointer", sharedVpointer, func(*vpointerBackend) error { return nil })
	var skip unavailable
	if err := attempt.run(); err == nil || !errors.As(err, &skip) {
		t.Fatalf("a missing protocol is not an unavailable path: %v", err)
	}
}

// The compositor's own pointer is a native Wayland app's first path, and the portal is still behind it for a session
// whose compositor has the protocol withdrawn.
func TestVirtualPointerLeadsTheNativeWaylandPaths(t *testing.T) {
	previous := sessionKindForTest("wayland")
	t.Cleanup(previous)
	previousTarget := inputTargetPID
	inputTargetPID = 0
	t.Cleanup(func() { inputTargetPID = previousTarget })
	paths := inputPaths("xtest_click", nil, nil, nil, func(*vpointerBackend) error { return nil })
	if len(paths) != 2 || paths[0].name != "wlr virtual pointer" || paths[1].name != "RemoteDesktop portal" {
		t.Fatalf("native Wayland paths = %+v", paths)
	}
}
