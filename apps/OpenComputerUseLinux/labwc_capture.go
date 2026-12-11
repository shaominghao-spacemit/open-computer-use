package main

import (
	"encoding/binary"
	"errors"
	"flag"
	"image"
	"image/png"
	"io"
	"net"
	"os"
	"syscall"
)

var errLabwcPixelsUnavailable = errors.New("labwc target window pixels unavailable")

const (
	labwcCaptureMaxPixels = 2 * 1024 * 1024
	// Linux fcntl constants not exposed by Go's syscall package.
	labwcFGetSeals    = 1034
	labwcCaptureSeals = 0x0f // SEAL, SHRINK, GROW, WRITE
)

// This diagnostic writes PNG only to the launcher's stdout. Public snapshot
// and input tools do not use this path or accept its image as a click token.
func runLabwcTestCapture(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("labwc-test-capture", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	fd := flags.Int("fd", -1, "inherited private capture socket")
	id := flags.Uint64("view-id", 0, "observed labwc view ID")
	geometry := flags.String("content", "", "observed x,y,width,height")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || flags.NFlag() != 3 || *fd < 3 {
		return errors.New("usage: labwc-test-capture --fd FD --view-id ID --content X,Y,W,H")
	}
	box, err := parseLabwcClickContent(*geometry)
	if err != nil {
		return err
	}
	conn, err := openLabwcPrivateChannel(*fd)
	if err != nil {
		return err
	}
	defer conn.Close()
	pid, err := verifyLabwcDiagnosticView(*id, box)
	if err != nil {
		return err
	}
	img, err := captureLabwcRoot(conn, pid, *id, box)
	if err != nil {
		return err
	}
	return png.Encode(stdout, img)
}

func captureLabwcRoot(conn *net.UnixConn, pid int, id uint64, box labwcBox) (*image.RGBA, error) {
	return requestLabwcRoot(conn, pid, id, box, nil)
}

func requestLabwcRoot(conn *net.UnixConn, pid int, id uint64, box labwcBox, token *labwcObservationToken) (*image.RGBA, error) {
	if box.Width <= 0 || box.Height <= 0 || box.Width > labwcCaptureMaxPixels/box.Height ||
		int(int32(box.X)) != box.X || int(int32(box.Y)) != box.Y {
		return nil, errors.New("labwc capture dimensions exceed the pixel limit")
	}
	if err := checkLabwcChannelIdentity(conn, pid); err != nil {
		return nil, err
	}
	var packet [28]byte
	copy(packet[:4], "LBS1")
	if token != nil {
		copy(packet[:4], "LBS2")
	}
	binary.LittleEndian.PutUint64(packet[4:12], id)
	for i, value := range [...]int{box.X, box.Y, box.Width, box.Height} {
		binary.LittleEndian.PutUint32(packet[12+4*i:], uint32(int32(value)))
	}
	if n, err := conn.Write(packet[:]); err != nil || n != len(packet) {
		return nil, errors.New("labwc capture request failed")
	}
	return readLabwcRootReply(conn, box, token)
}

func readLabwcCaptureReply(conn *net.UnixConn, box labwcBox) (*image.RGBA, error) {
	return readLabwcRootReply(conn, box, nil)
}

func readLabwcRootReply(conn *net.UnixConn, box labwcBox, token *labwcObservationToken) (*image.RGBA, error) {
	wantSize, wantTag := 16, "LBR1"
	if token != nil {
		*token = labwcObservationToken{}
		wantSize, wantTag = 16+len(*token), "LBR2"
	}
	var reply [33]byte
	oob := make([]byte, syscall.CmsgSpace(8))
	n, oobn, flags, _, err := conn.ReadMsgUnix(reply[:], oob)
	// Inspect ancillary data before checking the reply so delivered FDs are
	// closed even on a malformed or truncated response. ReadMsgUnix sets CLOEXEC.
	var fds []int
	defer func() {
		for _, fd := range fds {
			syscall.Close(fd)
		}
	}()
	messages, parseErr := syscall.ParseSocketControlMessage(oob[:oobn])
	for _, message := range messages {
		rights, rightsErr := syscall.ParseUnixRights(&message)
		if rightsErr != nil {
			parseErr = rightsErr
			continue
		}
		fds = append(fds, rights...)
	}
	if err != nil || parseErr != nil || flags&(syscall.MSG_TRUNC|syscall.MSG_CTRUNC) != 0 ||
		n != wantSize || string(reply[:4]) != wantTag {
		return nil, errors.New("invalid labwc capture reply")
	}
	var received labwcObservationToken
	if token != nil {
		copy(received[:], reply[16:])
	}
	status := binary.LittleEndian.Uint32(reply[4:8])
	w, h := binary.LittleEndian.Uint32(reply[8:12]), binary.LittleEndian.Uint32(reply[12:16])
	if status == 1 && w == 0 && h == 0 && len(fds) == 0 && received == (labwcObservationToken{}) {
		return nil, errLabwcPixelsUnavailable
	}
	if status != 0 || w != uint32(box.Width) || h != uint32(box.Height) || len(fds) != 1 ||
		(token != nil && received == (labwcObservationToken{})) {
		return nil, errors.New("labwc capture reply does not match the authorized window")
	}
	fd := fds[0]
	size := box.Width * box.Height * 4
	// Check seals first: the subsequent size check must remain true while reading.
	seals, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), labwcFGetSeals, 0)
	if errno != 0 || seals&labwcCaptureSeals != labwcCaptureSeals {
		return nil, errors.New("labwc capture buffer is not sealed")
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Size != int64(size) {
		return nil, errors.New("invalid labwc capture buffer size or type")
	}
	file := os.NewFile(uintptr(fd), "labwc window pixels")
	fds = nil // ownership transferred to file
	defer file.Close()
	pix := make([]byte, size)
	if _, err := file.ReadAt(pix, 0); err != nil {
		return nil, err
	}
	for i := 0; i < len(pix); i += 4 {
		pix[i], pix[i+2], pix[i+3] = pix[i+2], pix[i], 255
	}
	if token != nil {
		*token = received
	}
	return &image.RGBA{Pix: pix, Stride: box.Width * 4, Rect: image.Rect(0, 0, box.Width, box.Height)}, nil
}
