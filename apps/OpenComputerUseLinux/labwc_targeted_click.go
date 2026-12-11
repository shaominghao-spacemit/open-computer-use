package main

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// runLabwcTestClick is a launcher-only diagnostic for known fixture coordinates.
// Public click and drag tools still require their existing observation and input gates.
func runLabwcTestClick(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("labwc-test-click", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	fd := flags.Int("fd", -1, "inherited private click socket")
	id := flags.Uint64("view-id", 0, "observed labwc view ID")
	geometry := flags.String("content", "", "observed x,y,width,height")
	x := flags.Int("x", -1, "content-local logical x")
	y := flags.Int("y", -1, "content-local logical y")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || flags.NFlag() != 5 || *fd < 3 {
		return errors.New("usage: labwc-test-click --fd FD --view-id ID --content X,Y,W,H --x X --y Y")
	}
	content, err := parseLabwcClickContent(*geometry)
	if err != nil {
		return err
	}
	if *x < 0 || *y < 0 || *x >= content.Width || *y >= content.Height {
		return errors.New("point is outside the observed client area; no input sent")
	}
	conn, err := openLabwcPrivateChannel(*fd)
	if err != nil {
		return err
	}
	defer conn.Close()
	pid, err := verifyLabwcDiagnosticView(*id, content)
	if err != nil {
		return err
	}
	if err := sendLabwcTestClick(conn, pid, *id, content, *x, *y); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "Targeted click queued; application effect unverified.")
	return err
}

func verifyLabwcDiagnosticView(id uint64, content labwcBox) (int, error) {
	if os.Getenv("LABWC_COMPUTER_USE_VIEWS_PATH") != "" {
		return 0, errors.New("snapshot overrides cannot be used for the private labwc channel")
	}
	doc, err := readLabwcViews()
	if err != nil {
		return 0, fmt.Errorf("could not verify labwc snapshot: %w", err)
	}
	var view *labwcView
	for i := range doc.Views {
		if doc.Views[i].ID == id {
			if view != nil {
				return 0, errors.New("duplicate view ID in snapshot")
			}
			view = &doc.Views[i]
		}
	}
	if view == nil || view.Type != "xdg_shell" || !view.Visible || view.Minimized || view.Shaded || view.Content != content {
		return 0, errors.New("window or client area changed")
	}
	return doc.PID, nil
}

func parseLabwcClickContent(geometry string) (labwcBox, error) {
	parts := strings.Split(geometry, ",")
	if len(parts) != 4 {
		return labwcBox{}, errors.New("content must be x,y,width,height")
	}
	var values [4]int
	for i, part := range parts {
		value, err := strconv.ParseInt(part, 10, 32)
		if err != nil {
			return labwcBox{}, fmt.Errorf("invalid content rectangle: %w", err)
		}
		values[i] = int(value)
	}
	if values[2] <= 0 || values[3] <= 0 {
		return labwcBox{}, errors.New("content dimensions must be positive")
	}
	return labwcBox{X: values[0], Y: values[1], Width: values[2], Height: values[3]}, nil
}

func openLabwcPrivateChannel(fd int) (*net.UnixConn, error) {
	if typ, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_TYPE); err != nil || typ != syscall.SOCK_SEQPACKET {
		return nil, errors.New("private labwc channel requires an inherited Unix SOCK_SEQPACKET socket")
	}
	syscall.CloseOnExec(fd)
	file := os.NewFile(uintptr(fd), "private labwc channel")
	defer file.Close()
	conn, err := net.FileConn(file)
	if err != nil {
		return nil, fmt.Errorf("open private labwc channel: %w", err)
	}
	unix, ok := conn.(*net.UnixConn)
	if !ok || unix.LocalAddr().String() != "@" || unix.RemoteAddr() == nil || unix.RemoteAddr().String() != "@" {
		conn.Close()
		return nil, errors.New("private labwc channel requires a connected unnamed Unix socketpair")
	}
	return unix, nil
}

func checkLabwcChannelIdentity(conn *net.UnixConn, pid int) error {
	if err := conn.SetDeadline(time.Now().Add(connectTimeout)); err != nil {
		return err
	}
	var reply [9]byte
	if n, err := conn.Write([]byte("LBH1")); err != nil || n != 4 {
		return errors.New("private labwc channel identity request failed")
	}
	n, _, flags, _, err := conn.ReadMsgUnix(reply[:], nil)
	if err != nil || n != 8 || flags&(syscall.MSG_TRUNC|syscall.MSG_CTRUNC) != 0 ||
		string(reply[:4]) != "LBH1" || int(binary.LittleEndian.Uint32(reply[4:8])) != pid {
		return errors.New("private labwc channel did not identify the Wayland compositor")
	}
	return nil
}

func sendLabwcTestClick(conn *net.UnixConn, compositorPID int, id uint64, box labwcBox, x, y int) error {
	if err := checkLabwcChannelIdentity(conn, compositorPID); err != nil {
		return errors.New("click channel did not identify the Wayland compositor; no input sent")
	}
	var packet [36]byte
	copy(packet[:4], "LBC1")
	binary.LittleEndian.PutUint64(packet[4:12], id)
	for i, value := range [...]int{box.X, box.Y, box.Width, box.Height, x, y} {
		binary.LittleEndian.PutUint32(packet[12+4*i:], uint32(int32(value)))
	}
	return exchangeLabwcClick(conn, packet[:])
}

func exchangeLabwcClick(conn *net.UnixConn, packet []byte) error {
	return exchangeLabwcPointer(conn, packet, "click", "point")
}

func exchangeLabwcPointer(conn *net.UnixConn, packet []byte, action, hit string) error {
	if n, err := conn.Write(packet); err != nil || n != len(packet) {
		return uncertain(action + " request could not be confirmed; observe before trying again")
	}
	var reply [2]byte
	n, _, flags, _, err := conn.ReadMsgUnix(reply[:], nil)
	if err != nil || n != 1 || flags&(syscall.MSG_TRUNC|syscall.MSG_CTRUNC) != 0 || reply[0] > 4 {
		return uncertain(action + " reply missing or invalid; observe before trying again")
	}
	switch reply[0] {
	case 0:
		return nil
	case 1:
		return refusalf(codeInvalidArgs, "invalid targeted %s; no %s sent", action, action)
	case 2:
		return refusalf(codeStale, "window or observation changed; no %s sent", action)
	case 3:
		return refusalf(codeStateUnavailable, "seat not available; no %s sent", action)
	default:
		return refusalf(codeStateUnavailable, "%s does not hit the target surface; no %s sent", hit, action)
	}
}
