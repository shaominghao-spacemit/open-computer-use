package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"image/png"
	"io"
	"net"
)

type labwcObservationToken [16]byte

var errLabwcObservedClickIdentity = refusal(codeStateUnavailable, "click channel did not identify the Wayland compositor; no input sent")

// The launcher receives a length-prefixed PNG and may send one pixel point.
// The token stays in this process and never goes into stdout or a file.
func runLabwcTestObservedClick(args []string, stdin io.Reader, stdout io.Writer) error {
	flags := flag.NewFlagSet("labwc-test-observed-click", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	captureFD := flags.Int("capture-fd", -1, "inherited private capture socket")
	clickFD := flags.Int("click-fd", -1, "inherited private click socket")
	id := flags.Uint64("view-id", 0, "observed labwc view ID")
	geometry := flags.String("content", "", "observed x,y,width,height")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || flags.NFlag() != 4 || *captureFD < 3 || *clickFD < 3 || *captureFD == *clickFD {
		return errors.New("usage: labwc-test-observed-click --capture-fd FD --click-fd FD --view-id ID --content X,Y,W,H")
	}
	box, err := parseLabwcClickContent(*geometry)
	if err != nil {
		return err
	}
	capture, err := openLabwcPrivateChannel(*captureFD)
	if err != nil {
		return err
	}
	defer capture.Close()
	click, err := openLabwcPrivateChannel(*clickFD)
	if err != nil {
		return err
	}
	defer click.Close()
	pid, err := verifyLabwcDiagnosticView(*id, box)
	if err != nil {
		return err
	}
	return runLabwcObservation(capture, click, pid, *id, box, stdin, stdout)
}

func runLabwcObservation(capture, click *net.UnixConn, pid int, id uint64, box labwcBox, stdin io.Reader, stdout io.Writer) error {
	var token labwcObservationToken
	img, err := requestLabwcRoot(capture, pid, id, box, &token)
	if err != nil {
		return err
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		return err
	}
	var size [4]byte
	binary.LittleEndian.PutUint32(size[:], uint32(encoded.Len()))
	if n, err := stdout.Write(size[:]); err != nil {
		return err
	} else if n != len(size) {
		return io.ErrShortWrite
	}
	if _, err := encoded.WriteTo(stdout); err != nil {
		return err
	}
	var point [8]byte
	if _, err := io.ReadFull(stdin, point[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil // Observe-only: the launcher did not request a click.
		}
		return fmt.Errorf("incomplete pixel point; no click sent: %w", err)
	}
	x := int(int32(binary.LittleEndian.Uint32(point[:4])))
	y := int(int32(binary.LittleEndian.Uint32(point[4:])))
	if x < 0 || y < 0 || x >= img.Bounds().Dx() || y >= img.Bounds().Dy() {
		return refusal(codeInvalidArgs, "point is outside the returned image; no click sent")
	}
	if err := sendLabwcObservedClick(click, pid, token, x, y); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "Targeted click queued; application effect unverified.")
	return err
}

func sendLabwcObservedClick(conn *net.UnixConn, pid int, token labwcObservationToken, x, y int) error {
	if token == (labwcObservationToken{}) || x < 0 || y < 0 || int(int32(x)) != x || int(int32(y)) != y {
		return refusal(codeInvalidArgs, "invalid observation or pixel point; no click sent")
	}
	if err := checkLabwcChannelIdentity(conn, pid); err != nil {
		return errLabwcObservedClickIdentity
	}
	var packet [28]byte
	copy(packet[:4], "LBC2")
	copy(packet[4:20], token[:])
	binary.LittleEndian.PutUint32(packet[20:24], uint32(x))
	binary.LittleEndian.PutUint32(packet[24:28], uint32(y))
	return exchangeLabwcClick(conn, packet[:])
}

const labwcMaxDragDistance = 2048

func sendLabwcObservedDrag(conn *net.UnixConn, pid int, token labwcObservationToken, points [4]int) error {
	if token == (labwcObservationToken{}) {
		return refusal(codeInvalidArgs, "invalid observation; no drag sent")
	}
	for _, value := range points {
		if value < 0 || int(int32(value)) != value {
			return refusal(codeInvalidArgs, "invalid pixel coordinate; no drag sent")
		}
	}
	dx, dy := points[0]-points[2], points[1]-points[3]
	if dx == 0 && dy == 0 || dx < -labwcMaxDragDistance || dx > labwcMaxDragDistance ||
		dy < -labwcMaxDragDistance || dy > labwcMaxDragDistance {
		return refusal(codeInvalidArgs, "invalid drag distance; no drag sent")
	}
	if err := checkLabwcChannelIdentity(conn, pid); err != nil {
		return errLabwcObservedClickIdentity
	}
	var packet [36]byte
	copy(packet[:4], "LBD1")
	copy(packet[4:20], token[:])
	for i, value := range points {
		binary.LittleEndian.PutUint32(packet[20+4*i:], uint32(value))
	}
	return exchangeLabwcPointer(conn, packet[:], "drag", "drag path")
}
