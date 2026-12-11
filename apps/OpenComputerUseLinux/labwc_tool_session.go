package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"image/png"
	"io"
	"math"
	"net"
	"os"
	"syscall"
	"time"
)

const labwcObservationLifetime = 2 * time.Second

// Only the serial MCP dispatcher owns this session and its latest observation.
// The public ID is a selector, not the private compositor token.
type labwcToolSession struct {
	capture, click *net.UnixConn
	keyboard       *net.UnixConn
	active         *labwcToolObservation
}

type labwcToolObservation struct {
	id       string
	token    labwcObservationToken
	expires  time.Time
	window   atspiRef
	instance int
	view     uint64
	content  labwcBox
}

func runControlledLabwcMCP(args []string, stdin io.Reader, stdout io.Writer) error {
	flags := flag.NewFlagSet("mcp", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	captureFD := flags.Int("labwc-capture-fd", -1, "inherited private capture socket")
	clickFD := flags.Int("labwc-click-fd", -1, "inherited private click socket")
	keyboardFD := flags.Int("labwc-keyboard-fd", -1, "optional inherited private keyboard socket")
	if err := flags.Parse(args); err != nil {
		return err
	}
	keyboardEnabled := false
	flags.Visit(func(f *flag.Flag) { keyboardEnabled = keyboardEnabled || f.Name == "labwc-keyboard-fd" })
	if flags.NArg() != 0 || *captureFD < 3 || *clickFD < 3 || (keyboardEnabled && *keyboardFD < 3) {
		return errors.New("usage: mcp --labwc-capture-fd FD --labwc-click-fd FD [--labwc-keyboard-fd FD]")
	}
	fds := []int{*captureFD, *clickFD}
	if keyboardEnabled {
		fds = append(fds, *keyboardFD)
	}
	seen := make(map[[2]uint64]bool, len(fds))
	for _, fd := range fds {
		var stat syscall.Stat_t
		if err := syscall.Fstat(fd, &stat); err != nil {
			return fmt.Errorf("inspect inherited labwc channel: %w", err)
		}
		identity := [2]uint64{uint64(stat.Dev), uint64(stat.Ino)}
		if seen[identity] {
			return errors.New("controlled labwc MCP requires distinct inherited sockets")
		}
		seen[identity] = true
	}
	channels := make([]*net.UnixConn, 0, len(fds))
	for _, fd := range fds {
		conn, err := openLabwcPrivateChannel(fd)
		if err != nil {
			return err
		}
		defer conn.Close()
		channels = append(channels, conn)
	}
	if !isWaylandSession() || os.Getenv("WAYLAND_DISPLAY") == "" || os.Getenv("LABWC_COMPUTER_USE_VIEWS_PATH") != "" {
		return errors.New("controlled labwc MCP needs an explicit Wayland session without snapshot overrides")
	}
	// Bind both capabilities to the named Wayland instance before accepting tools.
	doc, err := readLabwcViews()
	if err != nil {
		return fmt.Errorf("verify the labwc compositor before starting MCP: %w", err)
	}
	for _, channel := range channels {
		if err := checkLabwcChannelIdentity(channel, doc.PID); err != nil {
			return err
		}
	}
	svc := newService()
	svc.labwc = &labwcToolSession{capture: channels[0], click: channels[1]}
	if keyboardEnabled {
		svc.labwc.keyboard = channels[2]
	}
	return runMCPService(stdin, stdout, svc)
}

func controlledLabwcView(window *accessible) (int, labwcView, error) {
	if window == nil || !isWaylandSession() || os.Getenv("LABWC_COMPUTER_USE_VIEWS_PATH") != "" {
		return 0, labwcView{}, errors.New("no verified labwc window")
	}
	pid, title := window.PID(), window.Name()
	if pid <= 0 || title == "" {
		return 0, labwcView{}, errors.New("labwc capture requires the exact window title and owner PID")
	}
	doc, err := readLabwcViews()
	if err != nil {
		return 0, labwcView{}, fmt.Errorf("verify labwc snapshot: %w", err)
	}
	view := findLabwcView(doc, title, "", pid)
	if view == nil || view.Type != "xdg_shell" || !view.Visible || view.Minimized || view.Shaded {
		return 0, labwcView{}, errors.New("no unique visible native labwc window matches the selected window")
	}
	for i := range doc.Views {
		if &doc.Views[i] != view && doc.Views[i].ID == view.ID {
			return 0, labwcView{}, errors.New("duplicate view ID in labwc snapshot")
		}
	}
	return doc.PID, *view, nil
}

func labwcContentFrame(box labwcBox) frame {
	return frame{X: float64(box.X), Y: float64(box.Y), Width: float64(box.Width), Height: float64(box.Height)}
}

func (s *labwcToolSession) captureWindow(window *accessible, snapshot *appSnapshot) error {
	s.active = nil
	pid, view, err := controlledLabwcView(window)
	if err != nil {
		return err
	}
	if !snapshot.WindowBounds.usable() || *snapshot.WindowBounds != labwcContentFrame(view.Content) {
		return errors.New("window geometry changed during observation; read the window again")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	obs := &labwcToolObservation{id: hex.EncodeToString(nonce[:]), window: window.ref(),
		instance: pid, view: view.ID, content: view.Content, expires: time.Now().Add(labwcObservationLifetime)}
	img, err := requestLabwcRoot(s.capture, pid, view.ID, view.Content, &obs.token)
	if err != nil {
		// After an unexpected reply or a timeout, a subsequent transaction
		// cannot safely assume a clean packet boundary between requests.
		if !errors.Is(err, errLabwcPixelsUnavailable) {
			s.capture.Close()
		}
		return err
	}
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		return err
	}
	snapshot.ScreenshotPNGBase64 = base64.StdEncoding.EncodeToString(data.Bytes())
	if time.Now().Before(obs.expires) {
		snapshot.observationID = obs.id
		s.active = obs
	}
	return nil
}

func (s *labwcToolSession) takeObservation(snapshot *appSnapshot, id string) (*labwcToolObservation, error) {
	obs := s.active
	if obs == nil || id == "" || obs.id != id || snapshot == nil || snapshot.observationID != id ||
		snapshot.ScreenshotPNGBase64 == "" || snapshot.ScreenshotOmitted ||
		snapshot.window != obs.window || !time.Now().Before(obs.expires) {
		return nil, refusal(codeStale, "a current observation_id from the target screenshot is required; no input sent")
	}
	// Consume a recognized observation before validation or any potentially ambiguous send.
	s.active = nil
	return obs, nil
}

func (s *labwcToolSession) take(snapshot *appSnapshot, id string, x, y float64, ends ...[2]float64) (*labwcToolObservation, error) {
	obs, err := s.takeObservation(snapshot, id)
	if err != nil {
		return nil, err
	}
	inside := func(x, y float64) bool {
		return x >= 0 && y >= 0 && x < float64(obs.content.Width) && y < float64(obs.content.Height) &&
			x == math.Trunc(x) && y == math.Trunc(y)
	}
	if !inside(x, y) || len(ends) > 1 || (len(ends) == 1 && !inside(ends[0][0], ends[0][1])) {
		return nil, refusal(codeInvalidArgs, "integer pixel coordinates inside the image are required; no input sent")
	}
	if len(ends) == 1 {
		dx, dy := math.Abs(x-ends[0][0]), math.Abs(y-ends[0][1])
		if dx == 0 && dy == 0 || dx > labwcMaxDragDistance || dy > labwcMaxDragDistance {
			return nil, refusal(codeInvalidArgs, "drag endpoints must be distinct and at most 2048 pixels apart per axis; no input sent")
		}
	}
	return obs, nil
}

func (s *labwcToolSession) sendObservedInput(window *accessible, request linuxRequest) error {
	obs := request.observation
	if obs == nil || window == nil || window.ref() != obs.window || !time.Now().Before(obs.expires) {
		return refusal(codeStale, "window or observation changed; no input sent")
	}
	pid, view, err := controlledLabwcView(window)
	if err != nil || pid != obs.instance || view.ID != obs.view || view.Content != obs.content || !time.Now().Before(obs.expires) {
		return refusal(codeStale, "labwc window or observation changed; no input sent")
	}
	channel := s.click
	switch request.Tool {
	case "click":
		err = sendLabwcObservedClick(s.click, pid, obs.token, int(*request.X), int(*request.Y))
	case "drag":
		err = sendLabwcObservedDrag(s.click, pid, obs.token,
			[4]int{int(*request.FromX), int(*request.FromY), int(*request.ToX), int(*request.ToY)})
	case "press_key":
		channel = s.keyboard
		if channel == nil {
			return refusal(codeStateUnavailable, "no private labwc keyboard channel; no key sent")
		}
		err = sendLabwcObservedKey(channel, pid, obs.token, request.labwcKey)
	default:
		return refusal(codeNotSupported, "unsupported labwc input action; no input sent")
	}
	var failure *toolError
	if errors.Is(err, errLabwcObservedClickIdentity) || errors.Is(err, errLabwcKeyboardIdentity) ||
		(errors.As(err, &failure) && failure.delivery == deliveryUncertain) {
		// Do not let an unconfirmed transaction supply a subsequent reply.
		channel.Close()
	}
	return err
}
