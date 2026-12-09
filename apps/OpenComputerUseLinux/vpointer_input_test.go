package main

// A compositor stand-in for the virtual pointer and xdg-output: it speaks the Wayland wire format on its own, so what
// the runtime puts on the socket is checked against the protocol rather than against the runtime's own encoder. Each
// output is described in both coordinate spaces on purpose — wl_output's physical mode with an integer scale and a
// transform (which the runtime must not derive the layout from) and zxdg_output_v1's already turned and scaled logical
// rectangle (which it must use) — so a test where one stands in for the other fails.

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

// fakePanel is one output the stand-in advertises. The two coordinate spaces are deliberately different, so a test can
// tell which one the runtime used: logical is what zxdg_output_v1 reports, mode and scale are what wl_output says.
type fakePanel struct {
	// x, y, width and height are the rectangle zxdg_output_v1 reports: the output's place in the global logical space
	// with the rotation and the scale already applied.
	x, y, width, height int
	// modeW, modeH, scale and transform are what wl_output says: a physical mode, an integer scale and a transform.
	// A real compositor sends them, so the stand-in does too, but they cannot describe fractional scaling.
	modeW, modeH int
	scale        int
	transform    int
	// silent leaves this output's xdg_output without a rectangle: the compositor will not place it.
	silent bool
}

// wholeScreen is one monitor covering everything at scale 1, the ordinary single-monitor case.
func wholeScreen(width, height int) fakePanel {
	return fakePanel{x: 0, y: 0, width: width, height: height, modeW: width, modeH: height, scale: 1}
}

// compositorOption withdraws a global from the stand-in before it starts accepting connections.
type compositorOption func(*fakeCompositor)

// withoutVirtualPointer withdraws zwlr_virtual_pointer_manager_v1.
func withoutVirtualPointer() compositorOption {
	return func(f *fakeCompositor) { f.virtualPointer = false }
}

// withoutLogicalLayout withdraws zxdg_output_manager_v1.
func withoutLogicalLayout() compositorOption { return func(f *fakeCompositor) { f.xdgOutputs = false } }

type fakeCompositor struct {
	t   *testing.T
	dir string
	// panels are the outputs the registry advertises, in order. A test replaces them with setPanels between calls to
	// model a monitor rescaled or an output that stops being placed.
	panels []fakePanel
	// virtualPointer and xdgOutputs are the globals this compositor offers.
	virtualPointer bool
	xdgOutputs     bool

	mu       sync.Mutex
	recorded []recordedMessage

	errors []string
}

// newFakeCompositor is the common one-monitor compositor: an output of width x height at scale 1, both globals. The
// manager flag is the zwlr_virtual_pointer_manager_v1 global, which is what a compositor that cannot place a pointer
// withdraws.
func newFakeCompositor(t *testing.T, width, height int, manager bool) *fakeCompositor {
	var options []compositorOption
	if !manager {
		options = append(options, withoutVirtualPointer())
	}
	return newFakeCompositorWith(t, []fakePanel{wholeScreen(width, height)}, options...)
}

// newFakeCompositorWith is a compositor with the given outputs.
func newFakeCompositorWith(t *testing.T, panels []fakePanel, options ...compositorOption) *fakeCompositor {
	t.Helper()
	compositor := &fakeCompositor{
		t: t, dir: t.TempDir(), panels: panels,
		virtualPointer: true, xdgOutputs: true,
	}
	for _, option := range options {
		option(compositor)
	}
	listener, err := net.Listen("unix", filepath.Join(compositor.dir, "wayland-test"))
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
	var registry, manager, xdgManager, pointer uint32
	outputs := make(map[uint32]int)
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
		if pointer != 0 && message.object == pointer {
			f.mu.Lock()
			f.recorded = append(f.recorded, message)
			f.mu.Unlock()
		}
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
			name := reader.uint()
			iface := reader.text()
			reader.uint() // version
			id := reader.uint()
			switch iface {
			case "wl_output":
				index := int(name) - outputGlobalBase
				outputs[id] = index
				f.describeOutput(conn, id, index)
			case "wl_seat":
				conn.Write(serverMessage(id, wlSeatCapabilities, serverUint(1))) // a pointer
			case "zwlr_virtual_pointer_manager_v1":
				manager = id
			case xdgOutputManagerIface:
				xdgManager = id
			}
		case message.opcode == vlrCreatePointer && manager != 0 && message.object == manager:
			reader := &serverReader{buf: args}
			reader.uint() // seat
			pointer = reader.uint()
		case xdgManager != 0 && message.object == xdgManager && message.opcode == 1:
			reader := &serverReader{buf: args}
			xdg := reader.uint()
			output := reader.uint()
			if index, ok := outputs[output]; ok {
				f.describeLogicalOutput(conn, xdg, index)
			}
		}
	}
}

// The registry names the stand-in uses: one per non-output global, and outputGlobalBase per panel.
const (
	seatGlobal           = 1
	xdgManagerGlobal     = 3
	virtualPointerGlobal = 4
	outputGlobalBase     = 10
)

func (f *fakeCompositor) advertise(conn net.Conn, registry uint32) {
	f.mu.Lock()
	panels := append([]fakePanel(nil), f.panels...)
	f.mu.Unlock()
	conn.Write(serverMessage(registry, wlRegistryGlobal, serverUint(seatGlobal), serverText("wl_seat"), serverUint(7)))
	for i := range panels {
		conn.Write(serverMessage(registry, wlRegistryGlobal, serverUint(uint32(outputGlobalBase+i)), serverText("wl_output"), serverUint(4)))
	}
	if f.xdgOutputs {
		conn.Write(serverMessage(registry, wlRegistryGlobal, serverUint(xdgManagerGlobal), serverText(xdgOutputManagerIface), serverUint(3)))
	}
	if f.virtualPointer {
		conn.Write(serverMessage(registry, wlRegistryGlobal, serverUint(virtualPointerGlobal), serverText("zwlr_virtual_pointer_manager_v1"), serverUint(2)))
	}
}

// describeOutput sends what wl_output says about a panel: its physical mode, integer scale and transform. The runtime
// must not derive the layout from these — that is what the logical rectangle is for — but a real compositor sends
// them, so the stand-in does too.
func (f *fakeCompositor) describeOutput(conn net.Conn, id uint32, index int) {
	f.mu.Lock()
	var panel fakePanel
	ok := index >= 0 && index < len(f.panels)
	if ok {
		panel = f.panels[index]
	}
	f.mu.Unlock()
	if !ok {
		return
	}
	conn.Write(serverMessage(id, wlOutputGeometry,
		serverInt(0), serverInt(0), serverInt(300), serverInt(200), serverInt(0),
		serverText("fake"), serverText("panel"), serverInt(int32(panel.transform))))
	conn.Write(serverMessage(id, wlOutputMode,
		serverUint(1), serverInt(int32(panel.modeW)), serverInt(int32(panel.modeH)), serverInt(60000)))
	conn.Write(serverMessage(id, wlOutputScale, serverInt(int32(panel.scale))))
}

// describeLogicalOutput sends the logical rectangle of the output a get_xdg_output names, or nothing when the panel is
// silent: an output the compositor never placed.
func (f *fakeCompositor) describeLogicalOutput(conn net.Conn, xdg uint32, index int) {
	f.mu.Lock()
	var panel fakePanel
	ok := index >= 0 && index < len(f.panels)
	if ok {
		panel = f.panels[index]
	}
	f.mu.Unlock()
	if !ok || panel.silent {
		return
	}
	conn.Write(serverMessage(xdg, xdgOutputLogicalPosition, serverInt(int32(panel.x)), serverInt(int32(panel.y))))
	conn.Write(serverMessage(xdg, xdgOutputLogicalSize, serverInt(int32(panel.width)), serverInt(int32(panel.height))))
}

// setPanels replaces the outputs between calls, as a compositor does when a monitor is rescaled or stops being placed.
func (f *fakeCompositor) setPanels(panels ...fakePanel) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.panels = panels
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
		events := append([]recordedMessage(nil), f.recorded...)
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

// absoluteMotions is every motion_absolute the client sent on its virtual pointer: a compositor without a complete
// logical layout must receive none at all.
func (f *fakeCompositor) absoluteMotions() []recordedMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	var motions []recordedMessage
	for _, message := range f.recorded {
		if message.opcode == vlrMotionAbsolute {
			motions = append(motions, message)
		}
	}
	return motions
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

// A 1920x1080 monitor at 1.25 scale is 1536x864 in the logical space a screenshot and a click are measured in. The
// mode and the integer wl_output scale (2 here) would give 960x540, so the runtime must take xdg-output's rectangle
// and neither divide the mode by the scale nor infer a size from them.
func TestVirtualPointerUsesTheLogicalSizeOfAFractionalScale(t *testing.T) {
	compositor := newFakeCompositorWith(t, []fakePanel{{
		x: 0, y: 0, width: 1536, height: 864,
		modeW: 1920, modeH: 1080, scale: 2,
	}})
	compositor.pointAt(t)
	pointer, err := sharedVpointer()
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	if pointer.width != 1536 || pointer.height != 864 {
		t.Fatalf("screen %dx%d, want the logical 1536x864", pointer.width, pointer.height)
	}
	if err := pointer.Click(300, 200, "left", 1); err != nil {
		t.Fatalf("Click: %v", err)
	}
	events := compositor.pointerEvents(6, 3*time.Second)
	if len(events) != 6 {
		t.Fatalf("%d events, want 6: %+v", len(events), events)
	}
	if got := events[0].uints(); events[0].opcode != vlrMotionAbsolute || len(got) < 5 || got[1] != 300 || got[2] != 200 || got[3] != 1536 || got[4] != 864 {
		t.Fatalf("motion_absolute arguments %v, want the point and the 1536x864 logical extent", got)
	}
}

// xdg-output already applies the rotation: 1920x1080 turned 90 degrees is 1080x1920, and the runtime must take that
// size as it is instead of turning the mode a second time (which would give 1920x1080 again).
func TestVirtualPointerUsesTheTurnedLogicalSize(t *testing.T) {
	compositor := newFakeCompositorWith(t, []fakePanel{{
		x: 0, y: 0, width: 1080, height: 1920,
		modeW: 1920, modeH: 1080, scale: 1, transform: 1, // 90 degrees
	}})
	compositor.pointAt(t)
	pointer, err := sharedVpointer()
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	if pointer.width != 1080 || pointer.height != 1920 {
		t.Fatalf("screen %dx%d, want the logical 1080x1920 of a turned output", pointer.width, pointer.height)
	}
	if err := pointer.Click(500, 1500, "left", 1); err != nil {
		t.Fatalf("Click: %v", err)
	}
	events := compositor.pointerEvents(6, 3*time.Second)
	if got := events[0].uints(); events[0].opcode != vlrMotionAbsolute || len(got) < 5 || got[1] != 500 || got[2] != 1500 || got[3] != 1080 || got[4] != 1920 {
		t.Fatalf("motion_absolute arguments %v, want the point and the 1080x1920 logical extent", got)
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

// A compositor that does not advertise zxdg_output_manager_v1 cannot say where its screens are in logical space. The
// path is unavailable instead of inferred from the physical mode, so the caller's next input path gets its turn.
func TestVirtualPointerWithoutALogicalLayoutIsUnavailable(t *testing.T) {
	compositor := newFakeCompositorWith(t, []fakePanel{wholeScreen(800, 600)}, withoutLogicalLayout())
	compositor.pointAt(t)
	if _, err := sharedVpointer(); err == nil {
		t.Fatal("a compositor without xdg-output produced a backend")
	} else if !strings.Contains(err.Error(), "zxdg_output_manager_v1") {
		t.Fatalf("error does not name what is missing: %v", err)
	}
	attempt := pathAttempt("wlr virtual pointer", "wlr_virtual_pointer", sharedVpointer, func(*vpointerBackend) error { return nil })
	var skip unavailable
	if err := attempt.run(); err == nil || !errors.As(err, &skip) {
		t.Fatalf("a missing logical layout is not an unavailable path: %v", err)
	}
	if motions := compositor.absoluteMotions(); len(motions) != 0 {
		t.Fatalf("an unavailable path still sent an absolute motion: %+v", motions)
	}
}

// An output whose xdg_output never reports a rectangle leaves the layout incomplete. The next call sends no
// motion_absolute at all: the pointer is not guessed into a space the compositor did not describe.
func TestVirtualPointerDoesNotSendAnAbsoluteMotionWithoutACompleteLayout(t *testing.T) {
	compositor := newFakeCompositor(t, 800, 600, true)
	compositor.pointAt(t)
	pointer, err := sharedVpointer()
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	// The compositor stops placing the output, as one in the middle of a reconfiguration would.
	compositor.setPanels(fakePanel{x: 0, y: 0, width: 800, height: 600, modeW: 800, modeH: 600, scale: 1, silent: true})
	err = pointer.Click(100, 100, "left", 1)
	var typed *toolError
	if !errors.As(err, &typed) || typed.code != codeStateUnavailable {
		t.Fatalf("error = %v, want a STATE_UNAVAILABLE refusal", err)
	}
	if typed.delivery != deliveryNotDelivered {
		t.Fatalf("delivery = %q, want not_delivered: nothing was sent", typed.delivery)
	}
	// Nothing was sent, so the path could not start the call: runInput may try the portal instead.
	var skip unavailable
	if !errors.As(err, &skip) {
		t.Fatalf("error = %v, want the path to be unavailable so another path gets its turn", err)
	}
	if motions := compositor.absoluteMotions(); len(motions) != 0 {
		t.Fatalf("an incomplete layout still sent an absolute motion: %+v", motions)
	}
}

// logical_position is in the global space, so a monitor left of the primary one has a negative x. The extent is the
// layout's bounding box and a point is relative to its top-left corner; the compositor adds the origin back
// (wlr_cursor_absolute_to_layout_coords multiplies by the box and offsets by box.x), so a screenshot coordinate needs
// no translation by the caller — and the extent must not be sent as the bare union of sizes without that origin.
func TestVirtualPointerPlacesThePointerInANonZeroOriginLayout(t *testing.T) {
	compositor := newFakeCompositorWith(t, []fakePanel{
		{x: -1920, y: 0, width: 1920, height: 1080, modeW: 1920, modeH: 1080, scale: 1},
		{x: 0, y: 0, width: 1920, height: 1080, modeW: 1920, modeH: 1080, scale: 1},
	})
	compositor.pointAt(t)
	pointer, err := sharedVpointer()
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	if pointer.width != 3840 || pointer.height != 1080 {
		t.Fatalf("screen %dx%d, want the 3840x1080 bounding box", pointer.width, pointer.height)
	}
	if err := pointer.Click(10, 20, "left", 1); err != nil {
		t.Fatalf("Click: %v", err)
	}
	events := compositor.pointerEvents(6, 3*time.Second)
	if got := events[0].uints(); events[0].opcode != vlrMotionAbsolute || len(got) < 5 || got[1] != 10 || got[2] != 20 || got[3] != 3840 || got[4] != 1080 {
		t.Fatalf("motion_absolute arguments %v, want the point and the 3840x1080 bounding box as the extent", got)
	}
}

// Monitors that do not line up leave a hole inside the bounding box that no screen covers. A point in the hole is
// refused instead of being sent, because the compositor would clamp it to the nearest edge and the click would land
// somewhere the caller did not ask for.
func TestVirtualPointerRefusesAPointInAGapBetweenScreens(t *testing.T) {
	compositor := newFakeCompositorWith(t, []fakePanel{
		{x: 0, y: 0, width: 1920, height: 1080, modeW: 1920, modeH: 1080, scale: 1},
		{x: 3000, y: 0, width: 1920, height: 1080, modeW: 1920, modeH: 1080, scale: 1},
	})
	compositor.pointAt(t)
	pointer, err := sharedVpointer()
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	if pointer.width != 4920 || pointer.height != 1080 {
		t.Fatalf("screen %dx%d, want the 4920x1080 bounding box", pointer.width, pointer.height)
	}
	err = pointer.Click(2500, 100, "left", 1)
	var typed *toolError
	if !errors.As(err, &typed) || typed.code != codeInvalidArgs || !strings.Contains(err.Error(), "gap") {
		t.Fatalf("error = %v, want an INVALID_ARGS refusal about the gap", err)
	}
	if motions := compositor.absoluteMotions(); len(motions) != 0 {
		t.Fatalf("a point in a gap still sent an absolute motion: %+v", motions)
	}
	if err := pointer.Click(3100, 100, "left", 1); err != nil {
		t.Fatalf("a point on the right screen: %v", err)
	}
	events := compositor.pointerEvents(6, 3*time.Second)
	if len(events) != 6 {
		t.Fatalf("got %d pointer events, want six from the valid click only", len(events))
	}
	if got := events[0].uints(); events[0].opcode != vlrMotionAbsolute || len(got) < 5 || got[1] != 3100 || got[2] != 100 || got[3] != 4920 || got[4] != 1080 {
		t.Fatalf("motion_absolute arguments %v, want the point and the 4920x1080 bounding box", got)
	}
}

// The layout is read again for every input call: a monitor rescaled after the backend connected must not keep being
// aimed at with the extent that was current then.
func TestVirtualPointerReadsTheLayoutAgainForEveryCall(t *testing.T) {
	compositor := newFakeCompositor(t, 1920, 1080, true)
	compositor.pointAt(t)
	pointer, err := sharedVpointer()
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	if err := pointer.Click(100, 100, "left", 1); err != nil {
		t.Fatalf("first Click: %v", err)
	}
	// The same monitor is rescaled to 1.25: the screenshot, and so the point, is now measured in 1536x864.
	compositor.setPanels(fakePanel{x: 0, y: 0, width: 1536, height: 864, modeW: 1920, modeH: 1080, scale: 2})
	if err := pointer.Click(100, 100, "left", 1); err != nil {
		t.Fatalf("second Click: %v", err)
	}
	events := compositor.pointerEvents(12, 3*time.Second)
	if len(events) != 12 {
		t.Fatalf("%d events, want two clicks of six", len(events))
	}
	first, second := events[0].uints(), events[6].uints()
	if len(first) < 5 || first[3] != 1920 || first[4] != 1080 {
		t.Fatalf("first extent %v, want 1920x1080", first[3:])
	}
	if len(second) < 5 || second[3] != 1536 || second[4] != 864 {
		t.Fatalf("second extent %v, want the rescaled 1536x864", second[3:])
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
