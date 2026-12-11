package main

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestControlledLabwcMCPObservationGate(t *testing.T) {
	t.Setenv("OPEN_COMPUTER_USE_ACTION_READ_BACK", "0")
	for _, tc := range []struct {
		name         string
		adjust       func(*service, *labwcToolObservation, map[string]any)
		wantDispatch bool
	}{
		{name: "fresh", wantDispatch: true},
		{name: "missing", adjust: func(_ *service, _ *labwcToolObservation, args map[string]any) { delete(args, "observation_id") }},
		{name: "replaced", adjust: func(s *service, _ *labwcToolObservation, _ map[string]any) {
			s.labwc.active = &labwcToolObservation{id: "new"}
		}},
		{name: "expired", adjust: func(_ *service, obs *labwcToolObservation, _ map[string]any) {
			obs.expires = time.Now().Add(-time.Second)
		}},
		{name: "other window", adjust: func(s *service, _ *labwcToolObservation, _ map[string]any) {
			s.currentSnapshot("Editor").window.Path = "/other"
		}},
		{name: "global", adjust: func(_ *service, _ *labwcToolObservation, args map[string]any) { args["click_method"] = "global" }},
		{name: "right button", adjust: func(_ *service, _ *labwcToolObservation, args map[string]any) { args["mouse_button"] = "right" }},
		{name: "fractional count", adjust: func(_ *service, _ *labwcToolObservation, args map[string]any) { args["click_count"] = 1.5 }},
		{name: "fractional pixel", adjust: func(_ *service, _ *labwcToolObservation, args map[string]any) { args["x"] = 5.5 }},
		{name: "nonfinite pixel", adjust: func(_ *service, _ *labwcToolObservation, args map[string]any) { args["x"] = math.NaN() }},
		{name: "outside image", adjust: func(_ *service, _ *labwcToolObservation, args map[string]any) { args["x"] = 32 }},
		{name: "no screenshot", adjust: func(s *service, _ *labwcToolObservation, _ map[string]any) {
			s.currentSnapshot("Editor").ScreenshotPNGBase64 = ""
		}},
		{name: "default session", adjust: func(s *service, _ *labwcToolObservation, _ map[string]any) { s.labwc = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box := labwcBox{X: -50, Y: 80, Width: 32, Height: 24}
			window := atspiRef{Dest: ":1.9", Path: "/editor"}
			obs := &labwcToolObservation{id: "public-id", window: window, content: box,
				expires: time.Now().Add(time.Minute), token: labwcObservationToken{42}}
			bounds := labwcContentFrame(box)
			svc := newService()
			svc.labwc = &labwcToolSession{active: obs}
			snapshot := &appSnapshot{App: appDescriptor{Name: "Editor", PID: 123}, window: window,
				WindowBounds: &bounds, ScreenshotPNGBase64: "aW1hZ2U=", observationID: obs.id}
			svc.rememberSnapshot("Editor", snapshot)
			dispatches := 0
			svc.run = func(request linuxRequest) (*linuxResponse, error) {
				dispatches++
				if request.Tool != "click" || request.observation != obs || request.labwc != svc.labwc || request.Element != nil ||
					request.screenshotWindow != window || *request.WindowBounds != bounds || *request.X != 5 || *request.Y != 7 || svc.labwc.active != nil {
					t.Fatalf("unexpected dispatch: %+v", request)
				}
				return &linuxResponse{OK: true}, nil
			}
			args := map[string]any{"app": "Editor", "x": 5, "y": 7, "observation_id": obs.id}
			if tc.adjust != nil {
				tc.adjust(svc, obs, args)
			}
			request := map[string]any{"id": 1, "method": "tools/call", "params": map[string]any{"name": "click", "arguments": args}}
			result := handleMCPRequest(request, svc)["result"].(toolCallResult)
			if result.IsError == tc.wantDispatch || (dispatches == 1) != tc.wantDispatch {
				t.Fatalf("dispatches=%d result=%+v", dispatches, result)
			}
			if tc.wantDispatch {
				if !handleMCPRequest(request, svc)["result"].(toolCallResult).IsError || dispatches != 1 {
					t.Fatal("replayed observation dispatched")
				}
			}
		})
	}
}

func TestControlledLabwcMCPAdvertisesObservationOnlyWhenEnabled(t *testing.T) {
	svc := newService()
	req := map[string]any{"id": 1, "method": "tools/list"}
	for _, enabled := range []bool{false, true} {
		if enabled {
			svc.labwc = &labwcToolSession{}
		}
		data, err := json.Marshal(handleMCPRequest(req, svc))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), `"observation_id"`) != enabled {
			t.Fatalf("observation_id presence does not match enabled=%t", enabled)
		}
	}
}
