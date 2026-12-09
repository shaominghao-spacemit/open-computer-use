package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeWtype installs a wtype stand-in that records the arguments and the stdin it was given, and answers with the
// exit status and complaint asked for. Each case gets its own install, so one call's record cannot be read as
// another's.
func fakeWtype(t *testing.T, status int, complaint string) (*wtypeBackend, func() []string, func() string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		": > '" + dir + "/args'\n" +
		"for argument in \"$@\"; do printf '%s\\n' \"$argument\" >> '" + dir + "/args'; done\n" +
		"cat > '" + dir + "/stdin'\n"
	if complaint != "" {
		script += "printf '%s\\n' '" + complaint + "' >&2\n"
	}
	script += "exit " + itoa(status) + "\n"
	path := filepath.Join(dir, "wtype")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			return "" // wtype never ran: the record is empty, not missing
		}
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		return string(data)
	}
	return &wtypeBackend{path: path}, func() []string {
		text := strings.TrimSuffix(read("args"), "\n")
		if text == "" {
			return nil
		}
		return strings.Split(text, "\n")
	}, func() string { return read("stdin") }
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	digits := ""
	for value > 0 {
		digits = string(rune('0'+value%10)) + digits
		value /= 10
	}
	return digits
}

// The text reaches wtype on stdin ("wtype -"), so a leading dash, a newline and anything outside ASCII arrive as
// typed instead of being parsed as options.
func TestWtypeTypesTextVerbatim(t *testing.T) {
	backend, args, stdin := fakeWtype(t, 0, "")
	text := "-leading dash\n中文 🎉 tab\tend"
	if err := backend.TypeText(text); err != nil {
		t.Fatalf("TypeText: %v", err)
	}
	if got := args(); len(got) != 1 || got[0] != "-" {
		t.Fatalf("arguments = %q, want [\"-\"]", got)
	}
	if got := stdin(); got != text {
		t.Fatalf("stdin = %q, want %q", got, text)
	}
}

func TestWtypeTypesNothingForEmptyText(t *testing.T) {
	backend, args, _ := fakeWtype(t, 0, "")
	if err := backend.TypeText(""); err != nil {
		t.Fatalf("empty text: %v", err)
	}
	if got := args(); got != nil {
		t.Fatalf("empty text ran wtype with %q", got)
	}
}

// A chord latches its modifiers by their XKB names and types the key's character from stdin.
func TestWtypePressesChord(t *testing.T) {
	backend, args, stdin := fakeWtype(t, 0, "")
	key, err := parseKeySpec("ctrl+shift+t")
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.PressKey(key); err != nil {
		t.Fatalf("PressKey: %v", err)
	}
	got := args()
	want := []string{"-M", "Control_L", "-M", "Shift_L", "-"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("arguments = %q, want %q", got, want)
	}
	if text := stdin(); text != "t" {
		t.Fatalf("stdin = %q, want %q", text, "t")
	}
}

// A key with no character of its own goes by its XKB keysym name, pressed and released.
func TestWtypePressesNamedKey(t *testing.T) {
	for spec, want := range map[string]string{"Return": "Return", "Tab": "Tab", "escape": "Escape", "Left": "Left", "F5": "F5"} {
		backend, args, stdin := fakeWtype(t, 0, "")
		key, err := parseKeySpec(spec)
		if err != nil {
			t.Fatalf("%s: %v", spec, err)
		}
		if err := backend.PressKey(key); err != nil {
			t.Fatalf("%s: %v", spec, err)
		}
		if got := strings.Join(args(), " "); got != "-P "+want+" -p "+want {
			t.Errorf("%s = %q, want \"-P %s -p %s\"", spec, got, want, want)
		}
		if text := stdin(); text != "" {
			t.Errorf("%s passed %q on stdin", spec, text)
		}
	}
}

// A modifier pressed on its own — Shift to select the next cell, Super to open the overview — is a tap of that key.
func TestWtypeTapsALoneModifier(t *testing.T) {
	backend, args, _ := fakeWtype(t, 0, "")
	key, err := parseKeySpec("shift")
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.PressKey(key); err != nil {
		t.Fatalf("PressKey: %v", err)
	}
	if got := strings.Join(args(), " "); got != "-P Shift_L -p Shift_L" {
		t.Fatalf("arguments = %q", got)
	}
}

// A key with no name is refused before wtype runs: nothing is typed, and the model is told to set the value
// instead.
func TestWtypeRefusesAKeyItCannotName(t *testing.T) {
	backend, args, _ := fakeWtype(t, 0, "")
	err := backend.PressKey(parsedKey{Keysym: 0x1234})
	var typed *toolError
	if !errors.As(err, &typed) || typed.code != codeNotSupported || typed.delivery != deliveryNotDelivered {
		t.Fatalf("error = %v", err)
	}
	if !strings.Contains(err.Error(), "type_text") {
		t.Fatalf("error does not say what to do instead: %v", err)
	}
	if got := args(); got != nil {
		t.Fatalf("a refused key still ran wtype with %q", got)
	}
}

// What the compositor refuses comes back with its own words: the session has no virtual keyboard, and saying so is
// what lets the caller fix it instead of retrying.
func TestWtypeReportsWhatTheCompositorRefused(t *testing.T) {
	backend, _, _ := fakeWtype(t, 1, "Compositor does not support the virtual keyboard protocol")
	err := backend.TypeText("hello")
	var typed *toolError
	if !errors.As(err, &typed) || typed.code != codeNotSupported || typed.delivery != deliveryNotDelivered {
		t.Fatalf("error = %v", err)
	}
	if !strings.Contains(err.Error(), "virtual keyboard protocol") || !strings.Contains(err.Error(), "zwp_virtual_keyboard_manager_v1") {
		t.Fatalf("error = %v", err)
	}
}

// A session without wtype leaves the path unavailable so the caller's other paths still get their turn.
func TestWtypeMissingLeavesThePathUnavailable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	wtypeProbe = wtypeLookup{}
	t.Cleanup(func() { wtypeProbe = wtypeLookup{} })
	if _, err := sharedWtype(); err == nil {
		t.Fatal("sharedWtype found a wtype that is not on PATH")
	}
	attempt := pathAttempt("wtype", "wtype", sharedWtype, func(*wtypeBackend) error { return nil })
	if err := attempt.run(); err == nil {
		t.Fatal("the path ran without a backend")
	} else {
		var skip unavailable
		if !errors.As(err, &skip) {
			t.Fatalf("a missing wtype is not an unavailable path: %v", err)
		}
	}
}

// The virtual keyboard is a Wayland route and goes last, so a portal that does have RemoteDesktop keeps the first
// turn on every platform.
func TestVirtualKeyboardGoesLastAndOnlyOnWayland(t *testing.T) {
	first := inputAttempt{name: "first", via: "portal"}
	run := func(*wtypeBackend) error { return nil }
	if got := appendVirtualKeyboard(false, []inputAttempt{first}, run); len(got) != 1 || got[0].via != "portal" {
		t.Fatalf("an X11 session got %+v", got)
	}
	if got := appendVirtualKeyboard(true, []inputAttempt{first}, nil); len(got) != 1 {
		t.Fatalf("no route still added a path: %+v", got)
	}
	got := appendVirtualKeyboard(true, []inputAttempt{first}, run)
	if len(got) != 2 || got[0].via != "portal" || got[1].via != "wtype" {
		t.Fatalf("wayland paths = %+v", got)
	}
}
