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
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *captureFD < 3 || *clickFD < 3 {
		return errors.New("usage: mcp --labwc-capture-fd FD --labwc-click-fd FD")
	}
	var captureStat, clickStat syscall.Stat_t
	if syscall.Fstat(*captureFD, &captureStat) != nil || syscall.Fstat(*clickFD, &clickStat) != nil ||
		(captureStat.Dev == clickStat.Dev && captureStat.Ino == clickStat.Ino) {
		return errors.New("controlled labwc MCP requires two distinct inherited sockets")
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
	if !isWaylandSession() || os.Getenv("WAYLAND_DISPLAY") == "" || os.Getenv("LABWC_COMPUTER_USE_VIEWS_PATH") != "" {
		return errors.New("controlled labwc MCP needs an explicit Wayland session without snapshot overrides")
	}
	// Bind both capabilities to the named Wayland instance before accepting tools.
	doc, err := readLabwcViews()
	if err != nil {
		return fmt.Errorf("verify the labwc compositor before starting MCP: %w", err)
	}
	for _, channel := range []*net.UnixConn{capture, click} {
		if err := checkLabwcChannelIdentity(channel, doc.PID); err != nil {
			return err
		}
	}
	svc := newService()
	svc.labwc = &labwcToolSession{capture: capture, click: click}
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

func (s *labwcToolSession) take(snapshot *appSnapshot, id string, x, y float64) (*labwcToolObservation, error) {
	obs := s.active
	if obs == nil || id == "" || obs.id != id || snapshot == nil || snapshot.observationID != id ||
		snapshot.window != obs.window || !time.Now().Before(obs.expires) {
		return nil, refusal(codeStale, "a current observation_id from the target screenshot is required; no click sent")
	}
	// Consume a recognized observation before validation or any potentially ambiguous send.
	s.active = nil
	if !(x >= 0 && y >= 0 && x < float64(obs.content.Width) && y < float64(obs.content.Height)) ||
		x != math.Trunc(x) || y != math.Trunc(y) {
		return nil, refusal(codeInvalidArgs, "click requires integer pixel coordinates inside the image; no click sent")
	}
	return obs, nil
}

func (s *labwcToolSession) sendClick(window *accessible, obs *labwcToolObservation, x, y int) error {
	if window == nil || window.ref() != obs.window || !time.Now().Before(obs.expires) {
		return refusal(codeStale, "window or observation changed; no click sent")
	}
	pid, view, err := controlledLabwcView(window)
	if err != nil || pid != obs.instance || view.ID != obs.view || view.Content != obs.content || !time.Now().Before(obs.expires) {
		return refusal(codeStale, "labwc window or observation changed; no click sent")
	}
	err = sendLabwcObservedClick(s.click, pid, obs.token, x, y)
	var failure *toolError
	if errors.Is(err, errLabwcObservedClickIdentity) ||
		(errors.As(err, &failure) && failure.delivery == deliveryUncertain) {
		// Do not let an unconfirmed transaction supply a subsequent reply.
		s.click.Close()
	}
	return err
}
