package main

import (
	"encoding/binary"
	"net"
	"syscall"
)

type labwcKeyStroke struct {
	sym, modifiers uint32
}

var errLabwcKeyboardIdentity = refusal(codeStateUnavailable, "keyboard channel did not identify the Wayland compositor; no key sent")

func parseLabwcKeyStroke(spec string) (labwcKeyStroke, error) {
	key, err := parseKeySpec(spec)
	if err != nil {
		return labwcKeyStroke{}, refusal(codeInvalidArgs, err.Error())
	}
	// Command aliases have special terminal behavior in the default backend.
	// Require explicit Ctrl here instead of guessing which shortcut is intended.
	if key.Command {
		return labwcKeyStroke{}, refusal(codeNotSupported, "use explicit Ctrl or Win in the private labwc keyboard channel; no key sent")
	}
	sym := key.Keysym
	if !(sym >= 0x20 && sym <= 0x7e || sym >= 0xffbe && sym <= 0xffc9 ||
		sym >= 0xff50 && sym <= 0xff57 || sym == 0xff63 || sym == 0xffff ||
		sym == 0xff1b || sym == 0xff0d || sym == 0xff09 || sym == 0xff08) {
		return labwcKeyStroke{}, refusal(codeNotSupported, "the key is not supported by the private labwc keyboard channel; no key sent")
	}
	stroke := labwcKeyStroke{sym: sym}
	for _, modifier := range key.Modifiers {
		switch modifier.Name {
		case "shift":
			stroke.modifiers |= 1
		case "ctrl":
			stroke.modifiers |= 2
		case "alt":
			stroke.modifiers |= 4
		case "super":
			stroke.modifiers |= 8
		default:
			return labwcKeyStroke{}, refusal(codeNotSupported, "unsupported modifier; no key sent")
		}
	}
	return stroke, nil
}

func sendLabwcObservedKey(conn *net.UnixConn, pid int, token labwcObservationToken, stroke labwcKeyStroke) error {
	if conn == nil || token == (labwcObservationToken{}) || stroke.sym == 0 || stroke.modifiers > 15 {
		return refusal(codeInvalidArgs, "invalid key observation or chord; no key sent")
	}
	if err := checkLabwcChannelIdentity(conn, pid); err != nil {
		return errLabwcKeyboardIdentity
	}
	var packet [28]byte
	copy(packet[:4], "LBK1")
	copy(packet[4:20], token[:])
	binary.LittleEndian.PutUint32(packet[20:24], stroke.sym)
	binary.LittleEndian.PutUint32(packet[24:28], stroke.modifiers)
	if n, err := conn.Write(packet[:]); err != nil || n != len(packet) {
		return uncertain("keyboard request could not be confirmed; observe before trying again")
	}
	var reply [2]byte
	n, _, flags, _, err := conn.ReadMsgUnix(reply[:], nil)
	if err != nil || n != 1 || flags&(syscall.MSG_TRUNC|syscall.MSG_CTRUNC) != 0 || reply[0] > 4 {
		return uncertain("keyboard reply missing or invalid; observe before trying again")
	}
	switch reply[0] {
	case 0:
		return nil
	case 1:
		return refusal(codeNotSupported, "key is not available in the current labwc keymap; no key sent")
	case 2:
		return refusal(codeStale, "window or observation changed; no key sent")
	case 3:
		return refusal(codeStateUnavailable, "seat not available; no key sent")
	default:
		return refusal(codeStateUnavailable, "target window does not hold keyboard focus; no key sent")
	}
}
