package main

// Absolute pointer input on a wlroots compositor through zwlr_virtual_pointer_v1 (labwc 0.6+, sway and the other
// wlroots compositors). motion_absolute carries a position together with the coordinate space it is measured in, so a
// point taken from the screenshot is a place on screen — no pointer position has to be guessed from deltas, which is
// why this path exists at all: the wlroots virtual pointer protocol is the one route a native Wayland app has when
// the desktop's portal has no RemoteDesktop (xdg-desktop-portal-wlr implements ScreenCast and Screenshot only), and
// the only one that can put the pointer somewhere exactly.
//
// Keyboard input stays with wtype (wtype_input.go): this protocol is pointer-only.

import (
	"errors"
	"fmt"
	"os"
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

// The wl_pointer enumerations this protocol reuses.
const (
	pointerButtonReleased = 0
	pointerButtonPressed  = 1

	pointerAxisVertical   = 0
	pointerAxisHorizontal = 1

	// pointerAxisSourceWheel: a discrete scroll comes from a wheel, not a touchpad.
	pointerAxisSourceWheel = 0
)

// outputModeCurrent marks the mode a wl_output is in, among the modes it lists.
const outputModeCurrent = 0x1

// scrollStep is one wheel click in the units the axis request carries. The discrete request beside it carries the
// detents themselves, which is what a compositor acts on; the painted value keeps a client that reads only the axis
// amount scrolling by a conventional ten units per detent.
const scrollStep = 10.0

// vpointerBackend places the pointer on a wlroots compositor.
type vpointerBackend struct {
	conn    *wlConn
	pointer uint32
	// width and height are the output layout in logical pixels: the coordinate space motion_absolute is told.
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
	backend, err := setupVpointer(conn)
	if err != nil {
		conn.conn.Close()
		return nil, err
	}
	conn.conn.SetDeadline(time.Time{})
	return backend, nil
}

// setupVpointer binds the manager and a seat, learns the screen, then creates the pointer. Every step is one round trip,
// so a compositor that withdrew a global is noticed here rather than on the first click.
func setupVpointer(conn *wlConn) (*vpointerBackend, error) {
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
	managerID, err := conn.bind(registry, manager, min(manager.version, 2))
	if err != nil {
		return nil, err
	}
	seatID, err := conn.bind(registry, seat, min(seat.version, 1))
	if err != nil {
		return nil, err
	}
	width, height, err := outputExtent(conn, registry, globals)
	if err != nil {
		return nil, err
	}
	pointer := conn.newID()
	if err := conn.send(managerID, vlrCreatePointer, (&wlBody{}).uint(seatID).uint(pointer)); err != nil {
		return nil, err
	}
	if err := roundTrip(conn, nil); err != nil {
		return nil, err
	}
	return &vpointerBackend{conn: conn, pointer: pointer, width: width, height: height, start: time.Now()}, nil
}

// outputExtent is the output layout in logical pixels: motion_absolute maps its position and extent onto it, so this
// is the size a screenshot coordinate is expressed in.
func outputExtent(conn *wlConn, registry uint32, globals []wlGlobal) (int, int, error) {
	type output struct {
		x, y               int
		modeW, modeH       int
		current            bool
		currentW, currentH int
		scale              int
	}
	bound := map[uint32]*output{}
	for _, global := range globals {
		if global.iface != "wl_output" {
			continue
		}
		id, err := conn.bind(registry, global, min(global.version, 4))
		if err != nil {
			return 0, 0, err
		}
		bound[id] = &output{scale: 1}
	}
	if len(bound) == 0 {
		return 0, 0, errors.New("this compositor advertises no wl_output, so there is no screen to aim the pointer at")
	}
	err := roundTrip(conn, func(message wlMessage) {
		screen := bound[message.object]
		if screen == nil {
			return
		}
		args := message.reader()
		switch message.opcode {
		case wlOutputGeometry:
			screen.x, screen.y = int(args.int()), int(args.int())
			args.int()  // physical width
			args.int()  // physical height
			args.int()  // subpixel
			args.text() // make
			args.text() // model
			args.int()  // transform
		case wlOutputMode:
			flags := args.uint()
			width, height := int(args.int()), int(args.int())
			screen.modeW, screen.modeH = width, height
			if flags&outputModeCurrent != 0 {
				screen.current, screen.currentW, screen.currentH = true, width, height
			}
		case wlOutputScale:
			screen.scale = max(1, int(args.int()))
		}
	})
	if err != nil {
		return 0, 0, err
	}
	left, top, right, bottom, placed := 0, 0, 0, 0, false
	for _, screen := range bound {
		width, height := screen.currentW, screen.currentH
		if !screen.current {
			width, height = screen.modeW, screen.modeH
		}
		if width <= 0 || height <= 0 {
			continue
		}
		// The mode is in physical pixels and the layout in logical ones.
		width, height = width/screen.scale, height/screen.scale
		if !placed {
			left, top, right, bottom, placed = screen.x, screen.y, screen.x+width, screen.y+height, true
			continue
		}
		left, top = min(left, screen.x), min(top, screen.y)
		right, bottom = max(right, screen.x+width), max(bottom, screen.y+height)
	}
	if !placed {
		return 0, 0, errors.New("the compositor reported no current output mode, so an absolute pointer position has no scale")
	}
	return right - left, bottom - top, nil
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

// moveTo puts the pointer at a screen coordinate and closes the frame.
func (v *vpointerBackend) moveTo(x, y int) error {
	if v.width <= 0 || v.height <= 0 {
		return refusal(codeStateUnavailable, "the compositor reports no screen size, so an absolute pointer position has no scale")
	}
	if x < 0 || y < 0 || x >= v.width || y >= v.height {
		// Provide specific guidance for common off-by-one errors at screen boundaries
		if (x == v.width || y == v.height) && x >= 0 && y >= 0 {
			return refusalf(codeInvalidArgs, "(%d,%d) is outside the %dx%d screen (valid range: 0-%d, 0-%d); coordinates are 0-indexed, so the rightmost pixel is at x=%d and the bottommost at y=%d",
				x, y, v.width, v.height, v.width-1, v.height-1, v.width-1, v.height-1)
		}
		return refusalf(codeInvalidArgs, "(%d,%d) is outside the %dx%d screen the compositor reports; valid range is 0-%d, 0-%d. Take coordinates from the screenshot",
			x, y, v.width, v.height, v.width-1, v.height-1)
	}
	// Warn about coordinates very close to edges (might indicate calculation issues)
	if x >= v.width-5 || y >= v.height-5 {
		fmt.Fprintf(os.Stderr, "[vpointer] info: clicking near screen edge at (%d,%d) in %dx%d screen\n", x, y, v.width, v.height)
	}
	body := (&wlBody{}).uint(v.stamp()).uint(uint32(x)).uint(uint32(y)).uint(uint32(v.width)).uint(uint32(v.height))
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

// begin takes the backend for one input call. The returned finish lets go of what the call still holds on every path,
// and turns an error after the first event went out into "may have landed".
func (v *vpointerBackend) begin() (func(*error), error) {
	v.mu.Lock()
	v.held.endCall()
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
