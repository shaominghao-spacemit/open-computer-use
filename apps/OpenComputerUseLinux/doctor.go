package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// runDoctor checks each piece the runtime depends on and says how to fix what
// is missing.
func runDoctor(stdout io.Writer) error {
	applyDesktopEnvironment()
	ok := true
	report := func(pass bool, name, detail string) {
		mark := "ok  "
		if !pass {
			mark = "FAIL"
		}
		fmt.Fprintf(stdout, "[%s] %s: %s\n", mark, name, detail)
	}
	fmt.Fprintf(stdout, "Open Computer Use %s for Linux (session: %s)\n", version, sessionKind())

	client, err := sharedATSPI()
	if err != nil {
		ok = false
		report(false, "AT-SPI accessibility bus", err.Error())
	} else {
		apps := listApps(client)
		report(true, "AT-SPI accessibility bus", fmt.Sprintf("%d accessible apps", len(apps)))
		if len(apps) == 0 {
			report(false, "accessible apps", "no app has registered with AT-SPI. GTK apps need toolkit-accessibility enabled; Qt apps need QT_LINUX_ACCESSIBILITY_ALWAYS_ON=1; Chromium/Electron need --force-renderer-accessibility")
		}
	}

	if isWaylandSession() {
		portalAvailable, portalDetail := waylandPortalStatus()
		wtypeAvailable, wtypeDetail := wtypeStatus()
		vpointerAvailable, vpointerDetail := vpointerStatus()
		switch {
		case portalAvailable:
			report(true, "xdg-desktop-portal", portalDetail)
		case vpointerAvailable:
			report(true, "xdg-desktop-portal RemoteDesktop", portalDetail+"; coordinate clicks, drags and scrolls go by the compositor's virtual pointer instead")
		case wtypeAvailable:
			report(true, "xdg-desktop-portal RemoteDesktop", portalDetail+"; type_text and press_key go by wtype instead, but there is no pointer route (clicks stay with element_index)")
		default:
			ok = false
			report(false, "xdg-desktop-portal RemoteDesktop", portalDetail+"; and neither the virtual pointer nor wtype is available, so nothing can reach a native Wayland app")
		}
		switch {
		case vpointerAvailable:
			report(true, "wlr virtual pointer", vpointerDetail)
		case portalAvailable:
			report(true, "wlr virtual pointer", vpointerDetail+"; the portal's RemoteDesktop places the pointer without it")
		default:
			ok = false
			report(false, "wlr virtual pointer", vpointerDetail)
		}
		if toplevel, err := sharedToplevel(); err != nil {
			report(true, "window activation", err.Error()+"; activation state alone is not evidence that a Wayland window receives keyboard input")
		} else {
			described := make([]string, 0, len(toplevel.handles))
			for _, handle := range toplevel.handles {
				if handle.closed {
					continue
				}
				state := "inactive"
				if handle.activated() {
					state = "activated"
				}
				described = append(described, fmt.Sprintf("%q (%s, %s)", handle.title, handle.appID, state))
			}
			detail := "no window is open"
			if len(described) > 0 {
				detail = strings.Join(described, ", ")
			}
			report(true, "window activation", "zwlr_foreign_toplevel_manager_v1: "+detail+"; activation does not authorize global key input")
		}
		switch {
		case wtypeAvailable:
			report(true, "wtype", wtypeDetail)
		case portalAvailable:
			report(true, "wtype", wtypeDetail+"; the portal's RemoteDesktop takes keys and text without it")
		default:
			ok = false
			report(false, "wtype", wtypeDetail)
		}
		if _, err := gnomeShellWindows(); err != nil {
			report(true, "window positions", "GNOME Shell does not share window positions with this process; coordinates come from AT-SPI, which on Wayland may be window-relative. Prefer element_index actions.")
		}
		if os.Getenv("DISPLAY") != "" {
			if _, err := sharedX11(); err == nil {
				report(true, "Xwayland", "XTest reaches X11 apps as a fallback")
			}
		}
	} else {
		if backend, err := sharedX11(); err != nil {
			ok = false
			report(false, "X11 display", err.Error())
		} else {
			w, h := backend.ScreenSize()
			report(true, "X11 display", fmt.Sprintf("%s, %dx%d, XTEST input, %d free keycodes for non-layout characters", os.Getenv("DISPLAY"), w, h, len(backend.spares)))
		}
	}
	if !ok {
		return fmt.Errorf("some checks failed")
	}
	return nil
}

// waylandPortalStatus says whether this session's portal can take input, and what it is: a portal that connects but
// whose backend has no RemoteDesktop — xdg-desktop-portal-wlr implements ScreenCast and Screenshot only — cannot
// carry a key or a pointer, whatever the connection says.
func waylandPortalStatus() (available bool, detail string) {
	portal, err := sharedPortal()
	if err != nil {
		return false, err.Error() + ". Install xdg-desktop-portal and the desktop's backend (xdg-desktop-portal-gnome or -kde)"
	}
	hasDesktop, err := portal.hasRemoteDesktop()
	if err != nil {
		return false, err.Error()
	}
	if !hasDesktop {
		return false, "the portal's backend offers ScreenCast and Screenshot but no RemoteDesktop (xdg-desktop-portal-wlr does this), so it cannot take keyboard or pointer input"
	}
	return true, "RemoteDesktop input and Screenshot capture; the first action asks for permission once"
}

// vpointerStatus says whether the compositor's own pointer can be placed, and how big the screen it is measured in is.
func vpointerStatus() (available bool, detail string) {
	pointer, err := sharedVpointer()
	if err != nil {
		return false, err.Error()
	}
	return true, fmt.Sprintf("zwlr_virtual_pointer_v1 on a %dx%d screen, which places the pointer exactly for coordinate clicks, drags and scrolls", pointer.width, pointer.height)
}

// wtypeStatus says whether text and keys have the virtual keyboard route of wtype_input.go, and how to get it.
func wtypeStatus() (available bool, detail string) {
	if _, err := sharedWtype(); err != nil {
		return false, "not installed, so type_text and press_key have no route into a native Wayland app without a RemoteDesktop portal. Install wtype; the compositor needs zwp_virtual_keyboard_manager_v1 (labwc 0.6+, sway, and other wlroots compositors implement it)"
	}
	return true, "the compositor's virtual keyboard, which types text and key chords into native Wayland apps"
}
