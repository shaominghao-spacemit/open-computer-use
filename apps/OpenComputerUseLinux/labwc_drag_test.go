package main

import (
	"testing"
	"time"
)

func TestControlledLabwcMCPDragGate(t *testing.T) {
	t.Setenv("OPEN_COMPUTER_USE_ACTION_READ_BACK", "0")
	for _, tc := range []struct {
		name, id     string
		endX, endY   float64
		wantDispatch bool
	}{
		{"fresh", "image", 70, 90, true},
		{"missing ID", "", 70, 90, false},
		{"foreign ID", "other", 70, 90, false},
		{"outside image", "image", 3000, 90, false},
		{"fractional", "image", 70.5, 90, false},
		{"zero movement", "image", 10, 20, false},
		{"excessive movement", "image", 2059, 90, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			window := atspiRef{Dest: ":1.9", Path: "/editor"}
			obs := &labwcToolObservation{id: "image", window: window,
				content: labwcBox{Width: 3000, Height: 100}, expires: time.Now().Add(time.Minute)}
			box := labwcContentFrame(obs.content)
			svc := newService()
			svc.labwc = &labwcToolSession{active: obs}
			svc.rememberSnapshot("Editor", &appSnapshot{App: appDescriptor{Name: "Editor", PID: 123},
				window: window, WindowBounds: &box, ScreenshotPNGBase64: "aW1hZ2U=", observationID: obs.id})
			sent := 0
			svc.run = func(req linuxRequest) (*linuxResponse, error) {
				sent++
				if req.Tool != "drag" || req.observation != obs || req.labwc != svc.labwc || svc.labwc.active != nil ||
					req.screenshotWindow != window || *req.FromX != 10 || *req.FromY != 20 || *req.ToX != 70 || *req.ToY != 90 {
					t.Fatalf("unexpected dispatch for %q", tc.name)
				}
				return &linuxResponse{OK: true}, nil
			}
			args := map[string]any{"app": "Editor", "from_x": 10, "from_y": 20, "to_x": tc.endX, "to_y": tc.endY}
			if tc.id != "" {
				args["observation_id"] = tc.id
			}
			result := svc.callTool("drag", args)
			if result.IsError == tc.wantDispatch || (sent == 1) != tc.wantDispatch {
				t.Fatalf("dispatches=%d result=%+v", sent, result)
			}
			if tc.id == obs.id && svc.labwc.active != nil {
				t.Fatal("recognized observation was not consumed")
			}
			if tc.wantDispatch && (!svc.callTool("drag", args).IsError || sent != 1) {
				t.Fatal("replayed observation dispatched")
			}
		})
	}
}
