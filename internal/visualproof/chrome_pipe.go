package visualproof

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"
)

// Browser is one headless Chrome shared by every screenshot. It speaks the DevTools protocol over
// `--remote-debugging-pipe`, so there is no port and no WebSocket library.
type Browser struct {
	cmd        *exec.Cmd
	in         *os.File
	out        *os.File
	profileDir string
	exited     chan struct{}

	writeMu sync.Mutex
	mu      sync.Mutex
	nextID  int
	pending map[int]chan cdpMessage
	loads   map[string]chan string // session -> loader id of each finished page load
	closed  bool
}

type cdpMessage struct {
	ID        int             `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Params    any             `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

var errBrowserClosed = errors.New("Chrome exited")

// StartBrowser launches Chrome and returns without waiting for it to be ready.
func StartBrowser(chromePath string) (*Browser, error) {
	profileDir, err := os.MkdirTemp("", "stebe-chrome-*")
	if err != nil {
		return nil, err
	}
	childIn, in, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	out, childOut, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	b := &Browser{
		cmd: exec.Command(chromePath,
			"--headless=new",
			"--disable-gpu",
			"--allow-file-access-from-files",
			"--hide-scrollbars",
			"--no-first-run",
			"--no-default-browser-check",
			"--disable-extensions",
			"--remote-debugging-pipe",
			"--user-data-dir="+profileDir,
			"about:blank",
		),
		in: in, out: out, profileDir: profileDir,
		exited:  make(chan struct{}),
		pending: map[int]chan cdpMessage{},
		loads:   map[string]chan string{},
	}
	b.cmd.ExtraFiles = []*os.File{childIn, childOut}
	err = b.cmd.Start()
	childIn.Close()
	childOut.Close()
	if err != nil {
		in.Close()
		out.Close()
		os.RemoveAll(profileDir)
		return nil, fmt.Errorf("launch Chrome: %w", err)
	}
	go func() {
		_ = b.cmd.Wait()
		close(b.exited)
	}()
	go b.readLoop()
	return b, nil
}

// Close stops Chrome and removes its profile.
func (b *Browser) Close() {
	_ = b.cmd.Process.Kill()
	<-b.exited
	b.in.Close()
	b.out.Close()
	// Chrome's helper processes can still be writing for a moment.
	for i := 0; i < 10 && os.RemoveAll(b.profileDir) != nil; i++ {
		time.Sleep(20 * time.Millisecond)
	}
}

func (b *Browser) readLoop() {
	reader := bufio.NewReaderSize(b.out, 1<<20)
	for {
		raw, err := reader.ReadBytes(0)
		if err != nil {
			break
		}
		var m cdpMessage
		var event struct {
			Name     string `json:"name"`
			LoaderID string `json:"loaderId"`
		}
		m.Params = &event
		if json.Unmarshal(raw[:len(raw)-1], &m) != nil {
			continue
		}
		b.mu.Lock()
		if m.ID != 0 {
			if reply := b.pending[m.ID]; reply != nil {
				delete(b.pending, m.ID)
				reply <- m
			}
		} else if m.Method == "Page.lifecycleEvent" && event.Name == "load" {
			if load := b.loads[m.SessionID]; load != nil {
				select {
				case load <- event.LoaderID:
				default:
				}
			}
		}
		b.mu.Unlock()
	}
	b.mu.Lock()
	b.closed = true
	for id, reply := range b.pending {
		delete(b.pending, id)
		close(reply)
	}
	b.mu.Unlock()
}

func (b *Browser) call(ctx context.Context, sessionID, method string, params, result any) error {
	reply := make(chan cdpMessage, 1)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errBrowserClosed
	}
	b.nextID++
	id := b.nextID
	b.pending[id] = reply
	b.mu.Unlock()

	raw, err := json.Marshal(cdpMessage{ID: id, Method: method, SessionID: sessionID, Params: params})
	if err != nil {
		return err
	}
	b.writeMu.Lock()
	_, err = b.in.Write(append(raw, 0))
	b.writeMu.Unlock()
	if err != nil {
		return errBrowserClosed
	}
	select {
	case m, ok := <-reply:
		if !ok {
			return errBrowserClosed
		}
		if m.Error != nil {
			return fmt.Errorf("%s: %s", method, m.Error.Message)
		}
		if result != nil {
			return json.Unmarshal(m.Result, result)
		}
		return nil
	case <-ctx.Done():
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

// browserSupervisor shares one Chrome between workers and replaces it once if it exits.
type browserSupervisor struct {
	chromePath string
	mu         sync.Mutex
	current    *Browser
	owned      *Browser // launched here, so it must be closed here
	launches   int
}

func (s *browserSupervisor) get() (*Browser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current != nil && !s.current.hasExited() {
		return s.current, nil
	}
	if s.launches == 2 {
		return nil, errBrowserClosed
	}
	s.close()
	b, err := StartBrowser(s.chromePath)
	if err != nil {
		return nil, err
	}
	s.current, s.owned = b, b
	s.launches++
	return b, nil
}

func (s *browserSupervisor) close() {
	if s.owned != nil {
		s.owned.Close()
		s.owned = nil
	}
}

func (b *Browser) hasExited() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

type browserTab struct {
	browser   *Browser
	targetID  string
	sessionID string
	load      chan string
}

func (b *Browser) newTab(ctx context.Context) (*browserTab, error) {
	var target struct {
		TargetID string `json:"targetId"`
	}
	if err := b.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"}, &target); err != nil {
		return nil, err
	}
	var session struct {
		SessionID string `json:"sessionId"`
	}
	if err := b.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &session); err != nil {
		return nil, err
	}
	tab := &browserTab{browser: b, targetID: target.TargetID, sessionID: session.SessionID, load: make(chan string, 16)}
	b.mu.Lock()
	b.loads[tab.sessionID] = tab.load
	b.mu.Unlock()
	if err := b.call(ctx, tab.sessionID, "Page.enable", nil, nil); err != nil {
		return nil, err
	}
	return tab, b.call(ctx, tab.sessionID, "Page.setLifecycleEventsEnabled", map[string]any{"enabled": true}, nil)
}

func (t *browserTab) close() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = t.browser.call(ctx, "", "Target.closeTarget", map[string]any{"targetId": t.targetID}, nil)
}

// screenshot loads a page at the given size in points and returns a PNG at 1.5 pixels per point.
func (t *browserTab) screenshot(ctx context.Context, url string, width, height int) ([]byte, error) {
	b := t.browser
	if err := b.call(ctx, t.sessionID, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width": width, "height": height, "deviceScaleFactor": 1.5, "mobile": false,
	}, nil); err != nil {
		return nil, err
	}
	var navigation struct {
		ErrorText string `json:"errorText"`
		LoaderID  string `json:"loaderId"`
	}
	if err := b.call(ctx, t.sessionID, "Page.navigate", map[string]any{"url": url}, &navigation); err != nil {
		return nil, err
	}
	if navigation.ErrorText != "" {
		return nil, fmt.Errorf("load page: %s", navigation.ErrorText)
	}
	// Loads of earlier pages in this tab can still be queued, so match the loader.
	for loaded := ""; loaded != navigation.LoaderID; {
		select {
		case loaded = <-t.load:
		case <-b.exited:
			return nil, errBrowserClosed
		case <-ctx.Done():
			return nil, fmt.Errorf("load page: %w", ctx.Err())
		}
	}
	var shot struct {
		Data string `json:"data"`
	}
	if err := b.call(ctx, t.sessionID, "Page.captureScreenshot", map[string]any{"format": "png", "optimizeForSpeed": true}, &shot); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(shot.Data)
}
