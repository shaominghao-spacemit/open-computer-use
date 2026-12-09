package main

// Input for a native Wayland app on a compositor whose portal has no RemoteDesktop: xdg-desktop-portal-wlr
// implements ScreenCast and Screenshot only, so the RemoteDesktop path (portal_input.go) cannot start there, and the
// two other paths cannot reach a native Wayland app either (XTest and the AT-SPI device event controller go through
// Xwayland). wtype drives the compositor's own virtual keyboard (zwp_virtual_keyboard_manager_v1, implemented by
// labwc 0.6+ and the other wlroots compositors), which types text and key chords without Xwayland.
//
// Pointer input is not here. The virtual pointer protocol carries a delta, not a position, so a click cannot be
// aimed at a screen point; it still goes by an AT-SPI element action (clicks.go).

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// wtypeBackend types through the wtype binary, which speaks to the compositor's virtual keyboard.
type wtypeBackend struct{ path string }

// wtypeLookup is the wtype binary this process found, asked once: the runtime's environment does not change, so a
// missing binary is not looked for again.
type wtypeLookup struct {
	sync.Mutex
	asked bool
	path  string
	err   error
}

var wtypeProbe wtypeLookup

// sharedWtype is the wtype path, or why this session has none. A missing binary leaves the path unavailable, so the
// caller's other input paths still get their turn (runInput).
func sharedWtype() (*wtypeBackend, error) {
	wtypeProbe.Lock()
	defer wtypeProbe.Unlock()
	if !wtypeProbe.asked {
		wtypeProbe.asked = true
		wtypeProbe.path, wtypeProbe.err = exec.LookPath("wtype")
		if wtypeProbe.err != nil {
			wtypeProbe.err = fmt.Errorf("wtype is not installed")
		}
	}
	if wtypeProbe.err != nil {
		return nil, wtypeProbe.err
	}
	return &wtypeBackend{path: wtypeProbe.path}, nil
}

// xkbModifierNames are the XKB keysym names of the modifiers a chord latches, by keysym: wtype presses a modifier
// with -M and lets go of every key it holds when it exits.
var xkbModifierNames = map[uint32]string{
	0xffe1: "Shift_L", 0xffe2: "Shift_R",
	0xffe3: "Control_L", 0xffe4: "Control_R",
	0xffe9: "Alt_L", 0xffea: "Alt_R",
	0xffeb: "Super_L", 0xffec: "Super_R",
}

// xkbKeyNames are the XKB keysym names (-P/-p) of the keys no character spells. A printable key is typed as its
// character instead, which also carries it through the layout (keys.go namedKeysyms is the tool-side spelling, and
// it is an alias table: two names can share a keysym, "minus" spells "-").
var xkbKeyNames = map[uint32]string{
	0xff0d: "Return", 0xff09: "Tab", 0xff1b: "Escape", 0xff08: "BackSpace", 0xffff: "Delete",
	0xff63: "Insert", 0xff50: "Home", 0xff57: "End", 0xff55: "Prior", 0xff56: "Next",
	0xff52: "Up", 0xff54: "Down", 0xff51: "Left", 0xff53: "Right",
	0xffe5: "Caps_Lock", 0xff7f: "Num_Lock", 0xff14: "Scroll_Lock",
	0xff61: "Print", 0xff13: "Pause", 0xff67: "Menu", 0xff6a: "Help",
	0xff8d: "KP_Enter", 0xffbd: "KP_Equal", 0xffaa: "KP_Multiply", 0xffab: "KP_Add",
	0xffad: "KP_Subtract", 0xffae: "KP_Decimal", 0xffaf: "KP_Divide", 0xff9f: "KP_Delete",
	0xff95: "KP_Home", 0xff96: "KP_Left", 0xff97: "KP_Up", 0xff98: "KP_Right", 0xff99: "KP_Down",
	0xff9a: "KP_Prior", 0xff9b: "KP_Next", 0xff9c: "KP_End", 0xff9e: "KP_Insert",
	0x1008ff13: "XF86AudioRaiseVolume", 0x1008ff11: "XF86AudioLowerVolume", 0x1008ff12: "XF86AudioMute",
}

func init() {
	for i := 1; i <= 35; i++ {
		xkbKeyNames[uint32(0xffbe+i-1)] = fmt.Sprintf("F%d", i)
	}
	for i := 0; i <= 9; i++ {
		xkbKeyNames[uint32(0xffb0+i)] = fmt.Sprintf("KP_%d", i)
	}
}

// printableRune is the character an X keysym stands for when it spells one: Latin-1 keysyms are themselves, and the
// Unicode keysyms (keys.go keysymForRune) carry the rest. A key with a name of its own (Return, Tab, an arrow) is
// not a character.
func printableRune(keysym uint32) (rune, bool) {
	switch {
	case keysym >= 0x20 && keysym <= 0x7e, keysym >= 0xa0 && keysym <= 0xff:
		return rune(keysym), true
	case keysym >= 0x01000000:
		return rune(keysym - 0x01000000), true
	}
	return 0, false
}

// wtypeArgs is the command for a key chord and the text it reads from stdin, if any. The text goes through stdin
// ("wtype -") so a leading dash reaches the app as typed instead of as an option.
func wtypeArgs(key parsedKey) (args []string, stdin string, err error) {
	for _, modifier := range key.Modifiers {
		name, ok := xkbModifierNames[modifier.Keysym]
		if !ok {
			return nil, "", refusalf(codeNotSupported, "the %s modifier has no virtual-keyboard name, so this key cannot be pressed (nothing was typed)", modifier.Name)
		}
		args = append(args, "-M", name)
	}
	if r, printable := printableRune(key.Keysym); printable {
		return append(args, "-"), string(r), nil
	}
	name, ok := xkbKeyNames[key.Keysym]
	if !ok {
		// A modifier pressed on its own is a tap of that key.
		name, ok = xkbModifierNames[key.Keysym]
	}
	if !ok {
		return nil, "", refusalf(codeNotSupported, "the key 0x%x has no virtual-keyboard name; type its text with type_text or set the field's value instead (nothing was typed)", key.Keysym)
	}
	return append(args, "-P", name, "-p", name), "", nil
}

// run is one wtype call. wtype binds the compositor's virtual keyboard before it types and reports what the
// compositor refused, so a non-zero exit is a call that typed nothing: the error is a refusal, not an uncertain
// delivery.
func (w *wtypeBackend) run(stdin string, args ...string) error {
	// Warn about extremely long text that might cause issues or indicate a mistake
	if len(stdin) > 10000 {
		fmt.Fprintf(os.Stderr, "[wtype] warning: typing %d characters (>10KB), this will take time and might not be intended\n", len(stdin))
	}

	command := exec.Command(w.path, args...)
	if stdin != "" {
		command.Stdin = strings.NewReader(stdin)
	}
	var complaints bytes.Buffer
	command.Stderr = &complaints

	start := time.Now()
	if err := command.Run(); err != nil {
		message := strings.TrimSpace(complaints.String())
		if message == "" {
			message = err.Error()
		}
		return refusalf(codeNotSupported, "the compositor's virtual keyboard took no input (%s); this session needs wtype and a compositor that implements zwp_virtual_keyboard_manager_v1", message)
	}
	elapsed := time.Since(start)

	// Log slow operations (typing is usually fast, >2s suggests the compositor is busy or unresponsive)
	if elapsed > 2*time.Second {
		fmt.Fprintf(os.Stderr, "[wtype] typing took %v (compositor may be slow or busy)\n", elapsed)
	}
	return nil
}

// TypeText types the text as it is, Unicode included: wtype splits it into keysyms itself and -d is left at its
// default pace.
func (w *wtypeBackend) TypeText(text string) error {
	if text == "" {
		return nil
	}
	return w.run(text, "-")
}

// PressKey presses the modifiers, taps the key, and lets wtype release what it holds.
func (w *wtypeBackend) PressKey(key parsedKey) error {
	args, stdin, err := wtypeArgs(key)
	if err != nil {
		return err
	}
	return w.run(stdin, args...)
}
