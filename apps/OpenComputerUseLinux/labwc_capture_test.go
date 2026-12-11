package main

import (
	"encoding/binary"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLabwcCaptureRejectsInvalidReplies(t *testing.T) {
	box := labwcBox{Width: 2, Height: 2}
	file, err := os.CreateTemp(t.TempDir(), "unsealed")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := file.Truncate(16); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                  string
		status, width, height uint32
		fds                   []int
		want                  string
	}{
		{"unavailable", 1, 0, 0, nil, "pixels unavailable"},
		{"unavailable with fd", 1, 0, 0, []int{int(file.Fd())}, "does not match"},
		{"wrong size", 0, 3, 2, []int{int(file.Fd())}, "does not match"},
		{"missing fd", 0, 2, 2, nil, "does not match"},
		{"extra fd", 0, 2, 2, []int{int(file.Fd()), int(file.Fd())}, "does not match"},
		{"truncated rights", 0, 2, 2, []int{int(file.Fd()), int(file.Fd()), int(file.Fd())}, "invalid labwc capture reply"},
		{"unsealed", 0, 2, 2, []int{int(file.Fd())}, "not sealed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			conn, err := openLabwcPrivateChannel(fds[0])
			if err != nil {
				syscall.Close(fds[1])
				t.Fatal(err)
			}
			defer conn.Close()
			peer, err := openLabwcPrivateChannel(fds[1])
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			if err := conn.SetReadDeadline(time.Now().Add(connectTimeout)); err != nil {
				t.Fatal(err)
			}
			var reply [16]byte
			copy(reply[:], "LBR1")
			for i, value := range [...]uint32{tc.status, tc.width, tc.height} {
				binary.LittleEndian.PutUint32(reply[4+4*i:], value)
			}
			var rights []byte
			if len(tc.fds) > 0 {
				rights = syscall.UnixRights(tc.fds...)
			}
			if _, _, err := peer.WriteMsgUnix(reply[:], rights, nil); err != nil {
				t.Fatal(err)
			}
			img, err := readLabwcCaptureReply(conn, box)
			if img != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("capture returned image=%t error=%v; want %q", img != nil, err, tc.want)
			}
		})
	}
}
