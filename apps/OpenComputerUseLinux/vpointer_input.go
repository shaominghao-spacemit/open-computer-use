package main

// Absolute pointer input on a wlroots compositor through zwlr_virtual_pointer_v1 (labwc 0.6+, sway and the other
// wlroots compositors). motion_absolute carries a position together with the coordinate space it is measured in, so a
// point taken from the screenshot is a place on screen — no pointer position has to be guessed from deltas, which is
// why this path exists at all: the wlroots virtual pointer protocol is the one route a native Wayland app has when
// the desktop's portal has no RemoteDesktop (xdg-desktop-portal-wlr implements ScreenCast and Screenshot only), and
// the only one that can put the pointer somewhere exactly.
//
// The coordinate space is the compositor's logical output layout as xdg-output reports it. zxdg_output_v1's
// logical_position and logical_size are a monitor's rectangle in the global logical space with the rotation and the
// (possibly fractional) scale already applied — 1920x1080 turned 90 degrees is 1080x1920, and 3840x2160 at 1.5 is
// 2560x1440 — which is the space a screenshot is measured in. wl_output's mode is in physical pixels and its scale is
// an integer, so neither of those can carry a fractional scale and the mode alone cannot carry a rotation; the layout
// is therefore read from xdg-output only, never inferred.
//
// Keyboard input stays with wtype (wtype_input.go): this protocol is pointer-only.

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The zwlr_virtual_pointer_v1 requests, by their opcode in the protocol's declaration order.
const (
	vlrMotion         = 0
	vlrMotionAbsolute = 1
	vlrButton         = 2
	vlrAxis           = 3
	vlrFrame          = 4
	vlrAxisSource     = 5
	vlrAxisDiscrete   = 7
	vlrDestroy        = 8
)

// The zwlr_virtual_pointer_manager_v1 requests.
const vlrCreatePointer = 0

// The xdg-output protocol, by the opcodes in its interfaces' declaration order. zxdg_output_manager_v1 makes one
// zxdg_output_v1 per wl_output, and that object reports the monitor's rectangle in the global logical space.
const (
	xdgOutputManagerIface = "zxdg_output_manager_v1"
	xdgOutputGet          = 1 // zxdg_output_manager_v1.get_xdg_output
	xdgOutputDestroy      = 0 // zxdg_output_v1.destroy

	xdgOutputLogicalPosition = 0
	xdgOutputLogicalSize     = 1
)

// The destructors this client sends after a layout read. Every read binds its own wl_output and xdg_output objects, so
// it releases them too; wl_output below version 3 has no release request, and that binding is left to the connection.
const (
	wlOutputRelease = 0
)

// The wl_pointer enumerations this protocol reuses.
const (
	pointerButtonReleased = 0
	pointerButtonPressed  = 1

	pointerAxisVertical   = 0
	pointerAxisHorizontal = 1

	// pointerAxisSourceWheel: a discrete scroll comes from a wheel, not a touchpad.
	pointerAxisSourceWheel = 0
)

// scrollStep is one wheel click in the units the axis request carries. The discrete request beside it carries the
// detents themselves, which is what a compositor acts on; the painted value keeps a client that reads only the axis
// amount scrolling by a conventional ten units per detent.
const scrollStep = 10.0

// logicalOutput is one monitor's rectangle in the compositor's global logical space, as zxdg_output_v1 reports it. It
// is the placed rectangle: rotation and scale are already applied, so the width and height are the monitor's size on
// screen and x and y are its top-left corner.
type logicalOutput struct{ x, y, width, height int }

// outputLayout is the coordinate space motion_absolute describes: the bounding box of every monitor, with each monitor
// kept relative to the box's top-left corner. The box's origin is not necessarily 0,0 (a monitor left of the primary
// one has a negative logical_position), and monitors that do not line up leave holes inside the box that no screen
// covers. wlroots maps the request onto the box as box.x + box.width * x / x_extent
// (wlr_cursor_absolute_to_layout_coords), so x and y are relative to the box's top-left corner and the extent is the
// box's size; the origin is added back by the compositor, not by the caller.
type outputLayout struct {
	width, height int
	outputs       []logicalOutput
}

// covers reports whether a box-relative point is on some monitor. A point inside the box but in a hole between
// monitors is not a place on the desktop: the compositor would clamp it to the nearest monitor's edge (wlr_cursor_move
// warps closest), which is not where the caller asked for, so it is refused before anything is sent.
func (l outputLayout) covers(x, y int) bool {
	for _, output := range l.outputs {
		if x >= output.x && x < output.x+output.width && y >= output.y && y < output.y+output.height {
			return true
		}
	}
	return false
}

// describe is the layout's monitors for a refusal, so the caller can pick a point that is really on a screen.
func (l outputLayout) describe() string {
	parts := make([]string, 0, len(l.outputs))
	for _, output := range l.outputs {
		parts = append(parts, fmt.Sprintf("%dx%d at (%d,%d)", output.width, output.height, output.x, output.y))
	}
	return strings.Join(parts, ", ")
}

// incompleteLayout is a compositor that did not say where its screens are. The connection is fine, so the backend is
// kept and the layout is read again on the next call, but no absolute event is sent until every output's rectangle is
// reported: a guessed extent would put the pointer on the wrong pixel.
type incompleteLayout struct{ text string }

func (e incompleteLayout) Error() string { return e.text }

// vpointerBackend places the pointer on a wlroots compositor.
type vpointerBackend struct {
	conn    *wlConn
	pointer uint32
	// socket identifies the same Wayland display used to create the pointer.
	socket string
	// layout is the coordinate space motion_absolute is measured in, with its bounding box size. It is re-read for
	// every input call (refreshLayout), so a monitor plugged in, rotated or rescaled after connect is not aimed at
	// with the extent that was current then. width and height are the screen size at connect, kept for the status
	// report and never written after the backend is shared.
	layout        outputLayout
	width, height int
	start         time.Time

	mu   sync.Mutex
	held heldInput
	gone atomic.Bool
}

// vpointerShared is the backend this process keeps, like portalShared: a connection is dialled again once it failed.
var vpointerShared struct {
	sync.Mutex
	backend *vpointerBackend
}

// sharedVpointer is the pointer backend, or why this session has none. A compositor that does not offer the protocol
// leaves the path unavailable, so the caller's other input paths still get their turn (runInput).
func sharedVpointer() (*vpointerBackend, error) {
	vpointerShared.Lock()
	defer vpointerShared.Unlock()
	if backend := vpointerShared.backend; backend != nil && !backend.gone.Load() {
		return backend, nil
	}
	backend, err := connectVpointer()
	if err != nil {
		vpointerShared.backend = nil
		return nil, err
	}
	vpointerShared.backend = backend
	return backend, nil
}

func connectVpointer() (*vpointerBackend, error) {
	path, err := waylandSocketPath()
	if err != nil {
		return nil, err
	}
	conn, err := dialWayland(path)
	if err != nil {
		return nil, fmt.Errorf("the Wayland socket %s did not take a connection: %w", path, err)
	}
	conn.conn.SetDeadline(time.Now().Add(connectTimeout))
	backend, err := setupVpointer(conn, path)
	if err != nil {
		conn.conn.Close()
		return nil, err
	}
	conn.conn.SetDeadline(time.Time{})
	return backend, nil
}

// setupVpointer binds the manager and a seat, creates the pointer, then learns the layout. Every step is one round
// trip, so a compositor that withdrew a global, or cannot say where its outputs are, is noticed here rather than on
// the first click.
func setupVpointer(conn *wlConn, path string) (*vpointerBackend, error) {
	registry, globals, err := listGlobals(conn)
	if err != nil {
		return nil, err
	}
	manager, ok := findGlobal(globals, "zwlr_virtual_pointer_manager_v1")
	if !ok {
		return nil, errors.New("this compositor does not advertise zwlr_virtual_pointer_manager_v1, so it cannot be told where the pointer is (labwc 0.6+, sway and the other wlroots compositors advertise it)")
	}
	seat, ok := findGlobal(globals, "wl_seat")
	if !ok {
		return nil, errors.New("this compositor advertises no wl_seat, so a virtual pointer cannot be attached to one")
	}
	logical, ok := findGlobal(globals, xdgOutputManagerIface)
	if !ok {
		return nil, errors.New("this compositor does not advertise zxdg_output_manager_v1, so it does not report the logical layout its screens are in (their rotation and fractional scale included); an absolute pointer position would be guesswork, so no pointer path is offered here (labwc, sway and the other wlroots compositors advertise it)")
	}
	managerID, err := conn.bind(registry, manager, min(manager.version, 2))
	if err != nil {
		return nil, err
	}
	seatID, err := conn.bind(registry, seat, min(seat.version, 1))
	if err != nil {
		return nil, err
	}
	xdgManagerID, err := conn.bind(registry, logical, min(logical.version, 3))
	if err != nil {
		return nil, err
	}
	pointer := conn.newID()
	if err := conn.send(managerID, vlrCreatePointer, (&wlBody{}).uint(seatID).uint(pointer)); err != nil {
		return nil, err
	}
	// The layout read's round trip is also what confirms the pointer was created: an error the compositor raised for
	// the request reaches roundTrip before its callback does.
	layout, err := readLayout(conn, xdgManagerID, registry, globals)
	if err != nil {
		return nil, err
	}
	return &vpointerBackend{conn: conn, pointer: pointer, socket: path, layout: layout, width: layout.width, height: layout.height, start: time.Now()}, nil
}

// readLayout reads the compositor's logical output layout in one go. Every wl_output is bound and given a
// zxdg_output_v1, whose logical_position and logical_size events are the monitor's rectangle. The round trip after
// them is the barrier that says every event the compositor owed has arrived (xdg-output version 3 no longer sends its
// own done event), so an output whose rectangle is missing can be told apart from one whose events are still on the
// way. A layout with such an output is incomplete: incompleteLayout is returned and no extent is guessed.
func readLayout(conn *wlConn, xdgManager uint32, registry uint32, globals []wlGlobal) (outputLayout, error) {
	type rectangle struct {
		x, y, width, height int
		placed, sized       bool
	}
	// boxes is keyed by the zxdg_output_v1 object id, the object the compositor sends the rectangle to.
	boxes := map[uint32]*rectangle{}
	missing := func(box rectangle) string {
		switch {
		case !box.placed && !box.sized:
			return "it reported neither a logical position nor a logical size"
		case !box.placed:
			return "it reported no logical position"
		case !box.sized:
			return "it reported no logical size"
		default:
			return fmt.Sprintf("its logical size is empty (%dx%d)", box.width, box.height)
		}
	}
	var outputs []wlGlobal
	for _, global := range globals {
		if global.iface == "wl_output" {
			outputs = append(outputs, global)
		}
	}
	if len(outputs) == 0 {
		return outputLayout{}, incompleteLayout{"this compositor advertises no wl_output, so there is no screen to aim the pointer at"}
	}
	outputIDs := make([]uint32, 0, len(outputs))
	xdgIDs := make([]uint32, 0, len(outputs))
	for _, global := range outputs {
		output, err := conn.bind(registry, global, min(global.version, 4))
		if err != nil {
			return outputLayout{}, err
		}
		outputIDs = append(outputIDs, output)
		xdg := conn.newID()
		if err := conn.send(xdgManager, xdgOutputGet, (&wlBody{}).uint(xdg).uint(output)); err != nil {
			return outputLayout{}, err
		}
		xdgIDs = append(xdgIDs, xdg)
		boxes[xdg] = &rectangle{}
	}
	err := roundTrip(conn, func(message wlMessage) {
		box := boxes[message.object]
		if box == nil {
			return
		}
		args := message.reader()
		switch message.opcode {
		case xdgOutputLogicalPosition:
			box.x, box.y = int(args.int()), int(args.int())
			box.placed = args.err == nil
		case xdgOutputLogicalSize:
			box.width, box.height = int(args.int()), int(args.int())
			box.sized = args.err == nil
		}
	})
	// Release what this read created, whatever it said: a call that finds the layout incomplete reads it again.
	for _, xdg := range xdgIDs {
		_ = conn.send(xdg, xdgOutputDestroy, nil)
	}
	for i, output := range outputIDs {
		if outputs[i].version >= 3 {
			_ = conn.send(output, wlOutputRelease, nil)
		}
	}
	if err != nil {
		return outputLayout{}, err
	}
	left, top, right, bottom, placed := 0, 0, 0, 0, false
	for i, xdg := range xdgIDs {
		box := boxes[xdg]
		if !box.placed || !box.sized || box.width <= 0 || box.height <= 0 {
			return outputLayout{}, incompleteLayout{fmt.Sprintf("the compositor did not say where output %d of %d is (%s), so an absolute pointer position would be guesswork", i+1, len(xdgIDs), missing(*box))}
		}
		if !placed {
			left, top, right, bottom, placed = box.x, box.y, box.x+box.width, box.y+box.height, true
			continue
		}
		left, top = min(left, box.x), min(top, box.y)
		right, bottom = max(right, box.x+box.width), max(bottom, box.y+box.height)
	}
	layout := outputLayout{width: right - left, height: bottom - top}
	for _, xdg := range xdgIDs {
		box := boxes[xdg]
		layout.outputs = append(layout.outputs, logicalOutput{x: box.x - left, y: box.y - top, width: box.width, height: box.height})
	}
	return layout, nil
}

// refreshLayout opens a short-lived Wayland connection to read the compositor's logical output layout. Rebinding the
// output objects for every input call prevents both stale fractional-scale geometry and unbounded protocol objects on
// the long-lived virtual-pointer connection. A layout that did not come back in full leaves no absolute event sent.
func (v *vpointerBackend) refreshLayout() error {
	conn, err := dialWayland(v.socket)
	if err != nil {
		return unavailable{fmt.Errorf("cannot refresh the compositor's logical output layout: %w", err)}
	}
	defer conn.conn.Close()
	conn.conn.SetDeadline(time.Now().Add(connectTimeout))
	registry, globals, err := listGlobals(conn)
	if err != nil {
		return unavailable{err}
	}
	logical, ok := findGlobal(globals, xdgOutputManagerIface)
	if !ok {
		return unavailable{errors.New("the compositor no longer reports its logical output layout")}
	}
	manager, err := conn.bind(registry, logical, min(logical.version, 3))
	if err != nil {
		return unavailable{err}
	}
	layout, err := readLayout(conn, manager, registry, globals)
	if err != nil {
		var incomplete incompleteLayout
		if errors.As(err, &incomplete) {
			return refusal(codeStateUnavailable, incomplete.text)
		}
		return unavailable{fmt.Errorf("the compositor's logical output layout could not be read: %w", err)}
	}
	v.layout = layout
	return nil
}

// stamp is the millisecond timestamp the protocol asks for; compositors time the event themselves, and a monotonic
// count from this connection's start keeps the ordering visible.
func (v *vpointerBackend) stamp() uint32 {
	return uint32(time.Since(v.start).Milliseconds())
}

// request sends one pointer event. A socket that will not take it leaves the backend gone, so the next call dials
// again instead of writing into a dead connection.
func (v *vpointerBackend) request(opcode uint16, body *wlBody) error {
	if err := v.conn.send(v.pointer, opcode, body); err != nil {
		v.gone.Store(true)
		return fmt.Errorf("the Wayland socket would not take a pointer event: %w", err)
	}
	return nil
}

// moveTo puts the pointer at a screen coordinate and closes the frame. The coordinate is in the logical layout the
// screenshot is measured in, and the extent on the wire is the layout's bounding box. A point in a hole between
// monitors is refused like a point outside the box: the compositor would clamp it to the nearest edge, and a click
// that lands somewhere the caller did not ask for is worse than a refusal.
func (v *vpointerBackend) moveTo(x, y int) error {
	width, height := v.layout.width, v.layout.height
	if width <= 0 || height <= 0 {
		return refusal(codeStateUnavailable, "the compositor reports no logical screen size, so an absolute pointer position has no scale")
	}
	if x < 0 || y < 0 || x >= width || y >= height {
		// Provide specific guidance for common off-by-one errors at screen boundaries
		if (x == width || y == height) && x >= 0 && y >= 0 {
			return refusalf(codeInvalidArgs, "(%d,%d) is outside the %dx%d screen (valid range: 0-%d, 0-%d); coordinates are 0-indexed, so the rightmost pixel is at x=%d and the bottommost at y=%d",
				x, y, width, height, width-1, height-1, width-1, height-1)
		}
		return refusalf(codeInvalidArgs, "(%d,%d) is outside the %dx%d screen the compositor reports; valid range is 0-%d, 0-%d. Take coordinates from the screenshot",
			x, y, width, height, width-1, height-1)
	}
	if !v.layout.covers(x, y) {
		return refusalf(codeInvalidArgs, "(%d,%d) is in a gap between the screens of the %dx%d logical layout (%s); no screen is there, so take coordinates from a monitor's screenshot",
			x, y, width, height, v.layout.describe())
	}
	// Warn about coordinates very close to edges (might indicate calculation issues)
	if x >= width-5 || y >= height-5 {
		fmt.Fprintf(os.Stderr, "[vpointer] info: clicking near screen edge at (%d,%d) in %dx%d screen\n", x, y, width, height)
	}
	body := (&wlBody{}).uint(v.stamp()).uint(uint32(x)).uint(uint32(y)).uint(uint32(width)).uint(uint32(height))
	if err := v.request(vlrMotionAbsolute, body); err != nil {
		return err
	}
	return v.request(vlrFrame, nil)
}

// button presses or releases a button and closes the frame.
func (v *vpointerBackend) button(code int32, down bool) error {
	state := uint32(pointerButtonReleased)
	if down {
		state = pointerButtonPressed
	}
	err := v.request(vlrButton, (&wlBody{}).uint(v.stamp()).uint(uint32(code)).uint(state))
	if err == nil || down {
		v.held.set(int(code), down) // a failed press may have landed; a failed release is still held
	}
	if err != nil {
		return err
	}
	return v.request(vlrFrame, nil)
}

// releaseHeld lets go of every button this backend still holds.
func (v *vpointerBackend) releaseHeld() {
	for _, code := range v.held.pressed() {
		if err := v.button(int32(code), false); err != nil {
			// Log but don't propagate: cleanup errors should not block the main operation.
			fmt.Fprintf(os.Stderr, "[vpointer] warning: failed to release button %d during cleanup: %v\n", code, err)
		}
	}
}

// begin takes the backend for one input call and re-reads the compositor's logical layout, so every motion in the call
// is measured in the space the screenshot the caller looked at was taken from. A layout that cannot be read before an
// event goes out leaves the path unable to start this call: nothing was sent, so it is reported as unavailable and the
// caller's other paths still get their turn (runInput). The returned finish lets go of what the call still holds on
// every path, and turns an error after the first event went out into "may have landed".
func (v *vpointerBackend) begin() (func(*error), error) {
	v.mu.Lock()
	v.held.endCall()
	if err := v.refreshLayout(); err != nil {
		v.mu.Unlock()
		return nil, unavailable{err}
	}
	return func(err *error) {
		sent := len(v.held.endCall()) > 0
		v.releaseHeld()
		v.mu.Unlock()
		var typed *toolError
		if *err != nil && sent && !errors.As(*err, &typed) {
			*err = uncertain(fmt.Sprintf("the Wayland pointer connection failed after input went out (%v); read the screen before going on", *err))
		}
	}, nil
}

// Click places the pointer and presses the button count times.
func (v *vpointerBackend) Click(x, y int, button string, count int) (err error) {
	finish, err := v.begin()
	if err != nil {
		return err
	}
	defer finish(&err)
	if err := v.moveTo(x, y); err != nil {
		return err
	}
	code := evdevButton(button)
	for i := 0; i < max(count, 1); i++ {
		if err := v.button(code, true); err != nil {
			return err
		}
		time.Sleep(portalPressHold)
		if err := v.button(code, false); err != nil {
			return err
		}
		time.Sleep(portalClickGap)
	}
	return nil
}

// Move puts the pointer at the point and presses nothing.
func (v *vpointerBackend) Move(x, y int) (err error) {
	finish, err := v.begin()
	if err != nil {
		return err
	}
	defer finish(&err)
	return v.moveTo(x, y)
}

// Drag runs a drag plan (desktop.go dragPlan) with the left button.
func (v *vpointerBackend) Drag(plan []dragStep) (err error) {
	finish, err := v.begin()
	if err != nil {
		return err
	}
	defer finish(&err)
	for _, step := range plan {
		if step.button == 0 {
			err = v.moveTo(step.x, step.y)
		} else {
			err = v.button(evdevBtnLeft, step.button > 0)
		}
		if err != nil {
			return err
		}
		time.Sleep(step.pause)
	}
	return nil
}

// Scroll puts the pointer at the point and turns the wheel there: the source and the detents go in the same frame, so
// a compositor that only reads discrete steps still scrolls by the clicks asked for.
func (v *vpointerBackend) Scroll(x, y int, direction string, clicks int) (err error) {
	finish, err := v.begin()
	if err != nil {
		return err
	}
	defer finish(&err)
	if err := v.moveTo(x, y); err != nil {
		return err
	}
	axis, steps := uint32(pointerAxisVertical), int32(max(clicks, 1))
	switch direction {
	case "up":
		steps = -steps
	case "left":
		axis, steps = pointerAxisHorizontal, -steps
	case "right":
		axis = pointerAxisHorizontal
	}
	if err := v.request(vlrAxisSource, (&wlBody{}).uint(pointerAxisSourceWheel)); err != nil {
		return err
	}
	value := scrollStep * float64(steps)
	if err := v.request(vlrAxis, (&wlBody{}).uint(v.stamp()).uint(axis).fixed(value)); err != nil {
		return err
	}
	if err := v.request(vlrAxisDiscrete, (&wlBody{}).uint(v.stamp()).uint(axis).fixed(value).int(steps)); err != nil {
		return err
	}
	return v.request(vlrFrame, nil)
}

// Close destroys the pointer and hangs up, for the tests and for a runtime that finishes with a session.
func (v *vpointerBackend) Close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.releaseHeld()
	_ = v.conn.send(v.pointer, vlrDestroy, nil)
	v.conn.conn.Close()
	v.gone.Store(true)
}
