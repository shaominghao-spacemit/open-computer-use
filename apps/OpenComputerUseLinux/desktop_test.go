package main

import (
	"errors"
	"image"
	"image/color"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// T36: a drag toolkits take for one: the pauses around the press, the moves spread over the travel, and the dwell
// before the release (drag and drop adds dndDwell when it starts, x11input.go Drag).
func TestDragPlanTiming(t *testing.T) {
	plan := dragPlan(10, 20, 110, 220, dragDefault)
	if first := plan[0]; first.x != 10 || first.y != 20 || first.button != 0 || first.pause != dragDefault.hover {
		t.Fatalf("first step %+v", first)
	}
	if press := plan[1]; press.button != 1 || press.pause != dragDefault.pickup {
		t.Fatalf("press %+v", press)
	}
	last := plan[len(plan)-1]
	if last.button != -1 || last.x != 110 || last.y != 220 {
		t.Fatalf("release %+v", last)
	}
	var travel time.Duration
	moves := plan[2 : len(plan)-1]
	for _, step := range moves[:len(moves)-1] {
		travel += step.pause
	}
	if len(moves) != dragMoves || moves[len(moves)-1].pause != dragDefault.dwell || travel < dragDefault.travel-2*dragDefault.travel/dragMoves {
		t.Fatalf("%d moves over %v, dwell %v", len(moves), travel, moves[len(moves)-1].pause)
	}
	if total := plan[0].pause + plan[1].pause + travel + moves[len(moves)-1].pause; total > 300*time.Millisecond {
		t.Fatalf("a drag that is no drag and drop pauses %v, more than the measured floors need", total)
	}
}

// T35: the display server is the one whose socket answers, not the one an environment variable names.
func TestSessionIsTheSocketThatAnswers(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "ocus")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	wayland, err := net.Listen("unix", filepath.Join(dir, "wayland-9"))
	if err != nil {
		t.Fatal(err)
	}
	defer wayland.Close()
	x, err := net.Listen("unix", filepath.Join(dir, "x")+":3")
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	env := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	for want, values := range map[string]map[string]string{
		"wayland": {"WAYLAND_DISPLAY": "wayland-9", "XDG_RUNTIME_DIR": dir, "XDG_SESSION_TYPE": "x11"},
		"x11":     {"WAYLAND_DISPLAY": "wayland-0", "XDG_RUNTIME_DIR": dir, "XDG_SESSION_TYPE": "wayland", "DISPLAY": filepath.Join(dir, "x") + ":3"},
		"unknown": {"XDG_SESSION_TYPE": "wayland", "DISPLAY": filepath.Join(dir, "x") + ":4"},
	} {
		if got := probeSession(env(values)); got != want {
			t.Errorf("%v = %s, want %s", values, got, want)
		}
	}
}

// B12, T24: a redirected pixmap counts as the window's paint only when the repaint covers what was hidden and the
// rest equals what the screen showed there.
func TestProvenPaint(t *testing.T) {
	fill := func(c color.RGBA) *image.RGBA {
		img := image.NewRGBA(image.Rect(0, 0, 10, 10))
		for i := 0; i < len(img.Pix); i += 4 {
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, 255
		}
		return img
	}
	red, blue := color.RGBA{R: 255}, color.RGBA{B: 255}
	screen := fill(red) // the window shows red where nothing covers it
	for y := 0; y < 5; y++ {
		for x := 0; x < 5; x++ {
			screen.Set(x, y, blue) // and another window's blue over its corner
		}
	}
	hidden := []image.Rectangle{image.Rect(0, 0, 5, 5)}
	own := fill(red)
	if reason := provenPaint(own, screen, image.Rect(0, 0, 6, 6), hidden); reason != "" {
		t.Errorf("a repaint over the hidden corner and the rest as shown is the window's own paint: %s", reason)
	}
	if provenPaint(own, screen, image.Rect(0, 0, 3, 3), hidden) == "" {
		t.Error("a repaint that does not cover the hidden corner proves nothing")
	}
	copied := fill(red)
	copied.Set(7, 7, blue)
	if provenPaint(copied, screen, image.Rect(0, 0, 5, 5), hidden) == "" {
		t.Error("a pixel outside the repaint that differs from the screen is not proven")
	}
}

// B26: the visible frame of a window that draws a GTK shadow is the client rectangle less _GTK_FRAME_EXTENTS.
func TestVisibleFrameLeavesTheShadowOut(t *testing.T) {
	got := visibleFrame(frame{X: 37, Y: 79, Width: 482, Height: 626}, shadowOf([]byte{61, 0, 0, 0, 61, 0, 0, 0, 55, 0, 0, 0, 67, 0, 0, 0}))
	if want := (frame{X: 98, Y: 134, Width: 360, Height: 504}); got != want {
		t.Fatalf("visible frame = %+v, want %+v (Calculator under mutter)", got, want)
	}
	if got := visibleFrame(frame{X: 1, Y: 2, Width: 3, Height: 4}, shadowOf(nil)); got != (frame{X: 1, Y: 2, Width: 3, Height: 4}) {
		t.Fatalf("no shadow changed the frame: %+v", got)
	}
}

// T13: held input is tracked per call, and what is down is what was pressed and not released.
func TestHeldInputTracksTheCall(t *testing.T) {
	var held heldInput
	held.set(38, true)
	held.set(heldButton+1, true)
	held.set(38, false)
	if down := held.pressed(); len(down) != 1 || down[0] != heldButton+1 {
		t.Fatalf("pressed = %v", down)
	}
	if touched := held.endCall(); len(touched) != 2 {
		t.Fatalf("touched = %v", touched)
	}
	if touched := held.endCall(); len(touched) != 0 {
		t.Fatalf("a new call starts empty: %v", touched)
	}
	keymap := make([]byte, 32)
	keymap[38/8] |= 1 << (38 % 8)
	if !stillDown(38, keymap, 0) || stillDown(39, keymap, 0) || !stillDown(heldButton+1, keymap, 0x100) || stillDown(heldButton+3, keymap, 0x100) {
		t.Fatal("stillDown reads the keymap bits and the button mask wrong")
	}
}

// An input path that may have delivered, or refused, is the answer: only a path that could not start gives way to
// the next. If any error ran the next path, a refusal would be typed anyway and an unanswered input go twice.
func TestInputFallsThroughOnlyWhenAPathCouldNotStart(t *testing.T) {
	ran := 0
	second := inputAttempt{name: "second", run: func() error { ran++; return nil }}
	refused := inputAttempt{name: "first", run: func() error { return refusal(codeStateUnavailable, "Caps Lock is on") }}
	if _, err := runInput([]inputAttempt{refused, second}); err == nil || ran != 0 {
		t.Fatalf("a refusal went on to the next path: %v, ran %d", err, ran)
	}
	sent := inputAttempt{name: "first", run: func() error { return uncertain("the server stopped answering") }}
	if _, err := runInput([]inputAttempt{sent, second}); err == nil || ran != 0 {
		t.Fatalf("input that may have landed was sent again: %v, ran %d", err, ran)
	}
	down := inputAttempt{name: "first", run: func() error { return unavailable{refusal(codeStateUnavailable, "no display")} }}
	if _, err := runInput([]inputAttempt{down, second}); err != nil || ran != 1 {
		t.Fatalf("a path that could not start did not give way: %v, ran %d", err, ran)
	}
}

// T38: a path that started but has no way to carry this input — the RemoteDesktop keysym route dropping a character
// outside ASCII — gives way too, because nothing was sent: the virtual keyboard types what that route cannot.
func TestInputFallsThroughWhenARouteCannotCarryTheKey(t *testing.T) {
	carried := 0
	second := inputAttempt{name: "wtype", via: "wtype", run: func() error { carried++; return nil }}
	drops := inputAttempt{name: "portal", via: "portal", run: func() error {
		return unreachableKeys(0x4e2d) // 中, a Unicode keysym the portal accepts and drops
	}}
	if via, err := runInput([]inputAttempt{drops, second}); err != nil || carried != 1 || via != "wtype" {
		t.Fatalf("a route that cannot carry the key did not give way: via %q, err %v, ran %d", via, err, carried)
	}
	if err := unreachableKeys('a', 0xff0d); err != nil {
		t.Fatalf("ASCII and Return are carried: %v", err)
	}
	err := unreachableKeys(0x4e2d)
	var carry cannotCarry
	if !errors.As(err, &carry) {
		t.Fatalf("a dropped keysym is a refusal, not a route that cannot carry it: %v", err)
	}
	var typed *toolError
	if !errors.As(err, &typed) || typed.code != codeNotSupported || typed.delivery != deliveryNotDelivered {
		t.Fatalf("the reason kept its code: %v", err)
	}
	// With one path only, that reason is the answer.
	if _, err := runInput([]inputAttempt{drops}); err == nil || !strings.Contains(err.Error(), "keysym 0x4e2d") {
		t.Fatalf("a lone portal route lost its reason: %v", err)
	}
}
func TestKeyboardStateRefusal(t *testing.T) {
	const numLock = 0x10
	for mask, want := range map[uint16]string{0: "", numLock: "", 0x1: "Shift", 0x2: "Caps Lock", 0x4: "Control", 0x2000: "layout 2", 0x4000: "layout 3"} {
		err := keyboardStateRefusal(mask, numLock)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("mask 0x%x = %v, want %q", mask, err, want)
		}
	}
}

// A control reporting neither ENABLED nor SENSITIVE is disabled (GTK4 sets SENSITIVE alone); a label without either,
// or an element with no states read, is not.
func TestIsDisabled(t *testing.T) {
	sensitiveOnly, enabledSensitive, neither := states(stateSensitive, stateShowing), states(stateEnabled, stateSensitive), states(stateShowing, stateVisible)
	cases := []struct {
		states  [2]uint32
		control bool
		want    bool
	}{{sensitiveOnly, true, false}, {enabledSensitive, true, false}, {neither, true, true}, {neither, false, false}, {[2]uint32{}, true, false}}
	for _, c := range cases {
		if got := isDisabled(stateSet(c.states), c.control); got != c.want {
			t.Errorf("states %v control %v: disabled %v, want %v", c.states, c.control, got, c.want)
		}
	}
}

func TestScreenPointRequiresWindowOrigin(t *testing.T) {
	x, y := 20.0, 30.0
	if _, _, err := screenPoint(nil, nil, &x, &y); err == nil {
		t.Fatal("coordinates were interpreted as absolute without a window origin")
	}
	window := frame{X: 100, Y: 50, Width: 600, Height: 420}
	if gotX, gotY, err := screenPoint(&window, nil, &x, &y); err != nil || gotX != 120 || gotY != 80 {
		t.Fatalf("window-relative point = %d,%d (%v), want 120,80", gotX, gotY, err)
	}
	if _, _, err := screenPoint(nil, nil, nil, nil); err == nil {
		t.Fatal("a coordinate action without x/y was not refused")
	}
}

func TestWindowPictureRequiresVerifiedWaylandBounds(t *testing.T) {
	t.Cleanup(sessionKindForTest("wayland"))
	for _, tc := range []struct {
		name      string
		bounds    *frame
		fromLabwc bool
	}{
		{name: "missing bounds"},
		{name: "invalid bounds", bounds: &frame{Width: 20}},
		{name: "labwc bounds", bounds: &frame{Width: 20, Height: 20}, fromLabwc: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if picture, reason := windowPicture(0, tc.bounds, tc.fromLabwc); picture != "" || reason == "" {
				t.Fatalf("unverified capture: image present=%v, unavailable reason=%q", picture != "", reason)
			}
		})
	}
}

func TestWaylandPointerFallbackFailsClosedWithoutEvents(t *testing.T) {
	t.Cleanup(sessionKindForTest("wayland"))
	compositor := newFakeCompositor(t, 800, 600, true)
	compositor.pointAt(t)
	bus := startFakeBus(t, "")
	peer := newFakeApp(t, bus, "gtk")
	peer.add(t, &fakeNode{path: "/f/window", name: "Editor", states: states(stateActive, stateShowing, stateVisible)})
	peer.add(t, &fakeNode{path: "/f/control", name: "Control", parent: "/f/window"})
	client := bus.client(t)
	window, element := client.node(peer.name, "/f/window"), client.node(peer.name, "/f/control")
	bounds := &frame{X: 10, Y: 20, Width: 120, Height: 80}
	request := linuxRequest{Element: &elementRecord{Index: 7, Frame: &frame{X: 5, Y: 5, Width: 40, Height: 20}}}
	_, err := performClick(appInfo{}, window, bounds, request, element)
	if err == nil || !strings.Contains(err.Error(), "cannot verify the surface under the pointer") {
		t.Fatalf("element click fallback = %v", err)
	}
	request.Direction = "down"
	_, err = performScroll(appInfo{}, window, bounds, request, element)
	if err == nil || !strings.Contains(err.Error(), "scroll receiver cannot be verified") {
		t.Fatalf("scroll fallback = %v", err)
	}
	if events := compositor.pointerEvents(1, 75*time.Millisecond); len(events) != 0 {
		t.Fatalf("unverified input sent pointer events: %+v", events)
	}
}

func TestWaylandPointerReceiverCheckFailsClosed(t *testing.T) {
	t.Cleanup(sessionKindForTest("wayland"))
	if err := (inputTarget{}).pointerReaches(100, 100); err == nil || !strings.Contains(err.Error(), "cannot verify what is under the pointer") {
		t.Fatalf("Wayland pointer receiver check = %v", err)
	}
}
