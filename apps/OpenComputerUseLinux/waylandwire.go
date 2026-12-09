package main

// A small Wayland client, enough for the virtual pointer: the wire format is one word of object id and one word
// carrying the message size in its upper 16 bits and the opcode in its lower 16, then the arguments, little-endian.
// Only the globals a pointer needs are understood (wl_display, wl_registry, wl_callback, wl_seat, wl_output), so the
// runtime carries hand-written bindings for those few objects instead of a generated Wayland client.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"time"
)

// wlDisplayID is the object every Wayland connection starts with; a client's own objects start at 2.
const wlDisplayID = 1

// The requests and events this client uses, by their opcode in each interface's declaration order.
const (
	wlDisplaySync        = 0
	wlDisplayGetRegistry = 1
	wlDisplayErrorEvent  = 0
	wlDisplayDeleteID    = 1

	wlRegistryBind         = 0
	wlRegistryGlobal       = 0
	wlRegistryGlobalRemove = 1

	wlCallbackDone = 0

	wlSeatCapabilities = 0

	wlOutputGeometry = 0
	wlOutputMode     = 1
	wlOutputScale    = 3

	// wireHeader is a message's fixed part: the object id and the size/opcode word.
	wireHeader = 8
	// wireMessageLimit refuses a size no compositor sends (an argument list is a few hundred bytes at most).
	wireMessageLimit = 1 << 20
)

// wlBody builds a message's arguments.
type wlBody struct{ buf []byte }

func (b *wlBody) uint(value uint32) *wlBody {
	b.buf = binary.LittleEndian.AppendUint32(b.buf, value)
	return b
}

func (b *wlBody) int(value int32) *wlBody {
	return b.uint(uint32(value))
}

// fixed writes a 24.8 fixed-point number, the format Wayland carries axis and motion amounts in.
func (b *wlBody) fixed(value float64) *wlBody {
	return b.int(int32(math.Round(value * 256)))
}

// text writes a string as its length including the terminating NUL, the bytes, the NUL, then padding to a word.
func (b *wlBody) text(value string) *wlBody {
	b.uint(uint32(len(value) + 1))
	b.buf = append(b.buf, value...)
	b.buf = append(b.buf, 0)
	for len(b.buf)%4 != 0 {
		b.buf = append(b.buf, 0)
	}
	return b
}

// wlArgs reads a message's arguments.
type wlArgs struct {
	buf []byte
	at  int
	err error
}

func (a *wlArgs) uint() uint32 {
	if a.err != nil || a.at+4 > len(a.buf) {
		a.err = errors.New("a Wayland message ended before its arguments did")
		return 0
	}
	value := binary.LittleEndian.Uint32(a.buf[a.at:])
	a.at += 4
	return value
}

func (a *wlArgs) int() int32 { return int32(a.uint()) }

func (a *wlArgs) text() string {
	length := int(a.uint())
	if a.err != nil || length <= 0 || a.at+length > len(a.buf) {
		a.err = errors.New("a Wayland string argument does not fit its message")
		return ""
	}
	value := string(a.buf[a.at : a.at+length-1])
	a.at += (length + 3) &^ 3
	return value
}

// wlMessage is one request or event.
type wlMessage struct {
	object uint32
	opcode uint16
	args   []byte
}

func (m wlMessage) reader() *wlArgs { return &wlArgs{buf: m.args} }

// wlConn is one Wayland connection: it allocates the object ids for what it binds and carries the messages.
type wlConn struct {
	conn   net.Conn
	nextID uint32
}

// dialWayland opens the compositor's socket.
func dialWayland(path string) (*wlConn, error) {
	conn, err := net.DialTimeout("unix", path, connectTimeout)
	if err != nil {
		return nil, err
	}
	return &wlConn{conn: conn, nextID: 2}, nil
}

// newID allocates the next object id: 1 is the display, so a client's own objects start at 2.
func (c *wlConn) newID() uint32 {
	id := c.nextID
	c.nextID++
	return id
}

func (c *wlConn) send(object uint32, opcode uint16, body *wlBody) error {
	var args []byte
	if body != nil {
		args = body.buf
	}
	message := make([]byte, wireHeader, wireHeader+len(args))
	binary.LittleEndian.PutUint32(message, object)
	binary.LittleEndian.PutUint32(message[4:], uint32(wireHeader+len(args))<<16|uint32(opcode))
	message = append(message, args...)
	_, err := c.conn.Write(message)
	return err
}

// connClosed reports whether the connection is gone, so a cached backend is not reused after the compositor hung up.
func (c *wlConn) connClosed() bool {
	one := []byte{0}
	c.conn.SetReadDeadline(time.Now())
	_, err := c.conn.Read(one)
	c.conn.SetReadDeadline(time.Time{})
	return err != nil && !errors.Is(err, os.ErrDeadlineExceeded)
}

// receive reads one message. A deadline is set by the caller that waits for a round trip.
func (c *wlConn) receive() (wlMessage, error) {
	header := make([]byte, wireHeader)
	if _, err := io.ReadFull(c.conn, header); err != nil {
		return wlMessage{}, err
	}
	word := binary.LittleEndian.Uint32(header[4:])
	size := int(word >> 16)
	if size < wireHeader || size > wireMessageLimit {
		return wlMessage{}, fmt.Errorf("the compositor sent a message of %d bytes", size)
	}
	message := wlMessage{object: binary.LittleEndian.Uint32(header), opcode: uint16(word)}
	if size > wireHeader {
		message.args = make([]byte, size-wireHeader)
		if _, err := io.ReadFull(c.conn, message.args); err != nil {
			return wlMessage{}, err
		}
	}
	return message, nil
}

// wlGlobal is one entry the registry advertised.
type wlGlobal struct {
	name    uint32
	iface   string
	version uint32
}

// findGlobal is the first global of an interface, if the compositor advertised one.
func findGlobal(globals []wlGlobal, iface string) (wlGlobal, bool) {
	for _, global := range globals {
		if global.iface == iface {
			return global, true
		}
	}
	return wlGlobal{}, false
}

// roundTrip waits until the compositor has answered everything sent before it, which is how a bind or a create
// is known to have landed without polling. What comes back meanwhile is handled by the caller's collector.
func roundTrip(conn *wlConn, handle func(wlMessage)) error {
	callback := conn.newID()
	if err := conn.send(wlDisplayID, wlDisplaySync, (&wlBody{}).uint(callback)); err != nil {
		return err
	}
	for {
		message, err := conn.receive()
		if err != nil {
			return err
		}
		if message.object == wlDisplayID && message.opcode == wlDisplayErrorEvent {
			args := message.reader()
			args.uint() // the object the compositor complained about
			args.uint() // its error code
			return fmt.Errorf("the compositor closed the connection: %s", args.text())
		}
		if message.object == callback && message.opcode == wlCallbackDone {
			return nil
		}
		if message.object == wlDisplayID && message.opcode == wlDisplayDeleteID {
			continue
		}
		if handle != nil {
			handle(message)
		}
	}
}

// listGlobals asks for the registry and collects what it advertises. The registry object id is the caller's, since
// every later bind goes through it.
func listGlobals(conn *wlConn) (uint32, []wlGlobal, error) {
	registry := conn.newID()
	if err := conn.send(wlDisplayID, wlDisplayGetRegistry, (&wlBody{}).uint(registry)); err != nil {
		return 0, nil, err
	}
	var globals []wlGlobal
	err := roundTrip(conn, func(message wlMessage) {
		if message.object != registry || message.opcode != wlRegistryGlobal {
			return
		}
		args := message.reader()
		global := wlGlobal{name: args.uint(), iface: args.text(), version: args.uint()}
		if args.err == nil {
			globals = append(globals, global)
		}
	})
	if err != nil {
		return 0, nil, err
	}
	return registry, globals, nil
}

// bind asks the compositor for an object of an interface, at no higher a version than it advertised.
func (c *wlConn) bind(registry uint32, global wlGlobal, version uint32) (uint32, error) {
	id := c.newID()
	body := (&wlBody{}).uint(global.name).text(global.iface).uint(version).uint(id)
	if err := c.send(registry, wlRegistryBind, body); err != nil {
		return 0, err
	}
	return id, nil
}

// waylandSocketPath is the compositor's socket: WAYLAND_DISPLAY's, under XDG_RUNTIME_DIR unless it is a path.
func waylandSocketPath() (string, error) {
	name := os.Getenv("WAYLAND_DISPLAY")
	if name == "" {
		return "", errors.New("WAYLAND_DISPLAY is not set, so this is not a Wayland session")
	}
	if filepath.IsAbs(name) {
		return name, nil
	}
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		return "", errors.New("XDG_RUNTIME_DIR is not set, so WAYLAND_DISPLAY cannot be resolved")
	}
	return filepath.Join(runtime, name), nil
}
