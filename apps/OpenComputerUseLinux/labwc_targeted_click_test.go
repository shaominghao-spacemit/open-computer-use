package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"syscall"
	"testing"
	"time"
)

func TestLabwcTargetedClickProtocol(t *testing.T) {
	const pid = 482
	const id = 1<<35 | 29
	box := labwcBox{X: -10, Y: 50, Width: 80, Height: 46}
	for _, tc := range []struct {
		name    string
		peerPID uint32
		reply   []byte
		want    string
	}{
		{"queued", pid, []byte{0}, ""},
		{"covered", pid, []byte{4}, deliveryNotDelivered},
		{"lost reply", pid, nil, deliveryUncertain},
		{"oversized reply", pid, make([]byte, 10), deliveryUncertain},
		{"wrong compositor", pid + 1, nil, deliveryNotDelivered},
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
			if err := peer.SetDeadline(time.Now().Add(connectTimeout)); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				defer peer.Close()
				var packet [37]byte
				n, err := peer.Read(packet[:])
				if err != nil || string(packet[:n]) != "LBH1" {
					done <- fmt.Errorf("bad hello: %q (%v)", packet[:n], err)
					return
				}
				var hello [8]byte
				copy(hello[:], "LBH1")
				binary.LittleEndian.PutUint32(hello[4:], tc.peerPID)
				if _, err := peer.Write(hello[:]); err != nil {
					done <- err
					return
				}
				n, err = peer.Read(packet[:])
				if tc.peerPID != pid {
					if n != 0 || !errors.Is(err, io.EOF) {
						done <- fmt.Errorf("input after mismatched hello: %x (%v)", packet[:n], err)
						return
					}
					done <- nil
					return
				}
				if err != nil || n != 36 || string(packet[:4]) != "LBC1" || binary.LittleEndian.Uint64(packet[4:12]) != id {
					done <- fmt.Errorf("bad click packet: %x (%v)", packet[:n], err)
					return
				}
				for i, want := range [...]int{box.X, box.Y, box.Width, box.Height, 20, 21} {
					if got := int(int32(binary.LittleEndian.Uint32(packet[12+4*i:]))); got != want {
						done <- fmt.Errorf("field %d: got %d, want %d", i, got, want)
						return
					}
				}
				if tc.reply != nil {
					if _, err := peer.Write(tc.reply); err != nil {
						done <- err
						return
					}
				} else if err := peer.CloseWrite(); err != nil {
					done <- err
					return
				}
				if n, err := peer.Read(packet[:]); n != 0 || !errors.Is(err, io.EOF) {
					done <- fmt.Errorf("unexpected retry: %x (%v)", packet[:n], err)
					return
				}
				done <- nil
			}()
			err = sendLabwcTestClick(conn, pid, id, box, 20, 21)
			conn.Close()
			if fixtureErr := <-done; fixtureErr != nil {
				t.Fatal(fixtureErr)
			}
			if tc.peerPID != pid {
				if err == nil || err.Error() != "click channel did not identify the Wayland compositor; no input sent" {
					t.Fatalf("wrong peer: %v", err)
				}
				return
			}
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || kindOf(err)["delivery"] != tc.want {
				t.Fatalf("click error = %v, want %s delivery", err, tc.want)
			}
		})
	}
}
