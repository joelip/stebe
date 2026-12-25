package hostpool

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// HostSpec describes how to launch a built Catalyst host. Build engines write it as `host.json`.
type HostSpec struct {
	Executable      string            `json:"executable"`
	InsertLibraries []string          `json:"insertLibraries"`
	Environment     map[string]string `json:"environment"`
	// DeviceFamilies is the app's TARGETED_DEVICE_FAMILY, or empty if it is not known.
	DeviceFamilies []int `json:"deviceFamilies"`
}

// message mirrors `HostWire.Envelope` in HostWireProtocol.swift. Swift requires every key to be present.
type message struct {
	Kind        string `json:"kind"`
	ID          string `json:"id"`
	OK          bool   `json:"ok"`
	Error       string `json:"error"`
	LastAttempt bool   `json:"lastAttempt"`
	// Fresh is set on requests that need a process without earlier replays.
	Fresh bool `json:"fresh"`
	// Retire is set on replies when the process cannot be reset for another task.
	Retire  bool            `json:"retire"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// hostProcess is one running host. Requests go to its descriptor 3 and replies come from its descriptor 4.
type hostProcess struct {
	cmd     *exec.Cmd
	in      *os.File
	out     *os.File
	reader  *bufio.Reader
	log     *tailBuffer
	writeMu sync.Mutex
	exited  chan struct{}
	used    bool // has performed a task
}

// allowDeepStacks raises the main thread's stack size for hosts launched from now on. Laying out the deeply
// nested view types of a debug build overflows the default 8 MB.
func allowDeepStacks() {
	const wanted = 64 << 20
	var limit syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_STACK, &limit) == nil && limit.Cur < wanted {
		limit.Cur = min(wanted, limit.Max)
		_ = syscall.Setrlimit(syscall.RLIMIT_STACK, &limit)
	}
}

// startHost launches a host with its own home and temporary directory, so that files and preferences
// written by the app stay out of the user's account and out of the other hosts. `HostSandbox.c` enforces it.
func startHost(spec HostSpec, role, dir string, extraEnv map[string]string) (*hostProcess, error) {
	home, tmp := filepath.Join(dir, "home"), filepath.Join(dir, "tmp")
	for _, d := range []string{
		tmp,
		filepath.Join(home, "Documents"),
		filepath.Join(home, "Library", "Preferences"),
		filepath.Join(home, "Library", "Caches"),
		filepath.Join(home, "Library", "Application Support"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("create host home: %w", err)
		}
	}

	childIn, in, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	out, childOut, err := os.Pipe()
	if err != nil {
		childIn.Close()
		in.Close()
		return nil, err
	}

	env := map[string]string{
		"STEBE_ROLE":            role,
		"CFFIXED_USER_HOME":     home,
		"TMPDIR":                tmp + "/",
		"DYLD_INSERT_LIBRARIES": strings.Join(spec.InsertLibraries, ":"),
		"NSUnbufferedIO":        "YES",
		"SWIFT_BACKTRACE":       "enable=no",
		// The order of sets and dictionaries often shows up in the UI.
		"SWIFT_DETERMINISTIC_HASHING": "1",
	}
	for k, v := range spec.Environment {
		env[k] = v
	}
	for k, v := range extraEnv {
		env[k] = v
	}

	p := &hostProcess{
		cmd:    exec.Command(spec.Executable),
		in:     in,
		out:    out,
		reader: bufio.NewReaderSize(out, 1<<16),
		log:    &tailBuffer{limit: 64 << 10},
		exited: make(chan struct{}),
	}
	p.cmd.Dir = home
	p.cmd.Env = mergeEnv(os.Environ(), env)
	p.cmd.Stdout, p.cmd.Stderr = p.log, p.log
	p.cmd.ExtraFiles = []*os.File{childIn, childOut}
	// An app can leave a helper process holding stdout open.
	p.cmd.WaitDelay = time.Second
	err = p.cmd.Start()
	childIn.Close()
	childOut.Close()
	if err != nil {
		in.Close()
		out.Close()
		return nil, fmt.Errorf("launch host: %w", err)
	}
	go func() {
		_ = p.cmd.Wait()
		close(p.exited)
	}()
	return p, nil
}

func (p *hostProcess) send(m message) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err = p.in.Write(append(raw, '\n'))
	return err
}

// receive waits for the next reply. A zero timeout waits until the host exits.
func (p *hostProcess) receive(timeout time.Duration) (message, error) {
	var m message
	deadline := time.Time{}
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	if err := p.out.SetReadDeadline(deadline); err != nil {
		return m, err
	}
	line, err := p.reader.ReadBytes('\n')
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(line, &m)
}

// kill can be called more than once.
func (p *hostProcess) kill() {
	_ = p.cmd.Process.Kill()
	<-p.exited
	p.in.Close()
	p.out.Close()
}

// close ends an idle host by closing its request pipe.
func (p *hostProcess) close() {
	p.in.Close()
	select {
	case <-p.exited:
	case <-time.After(2 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.exited
	}
	p.out.Close()
}

func mergeEnv(base []string, override map[string]string) []string {
	var merged []string
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		if _, replaced := override[key]; !replaced {
			merged = append(merged, kv)
		}
	}
	keys := make([]string, 0, len(override))
	for k := range override {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		merged = append(merged, k+"="+override[k])
	}
	return merged
}

// tailBuffer keeps the end of a host's console output for error messages.
type tailBuffer struct {
	mu    sync.Mutex
	limit int
	data  []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if extra := len(b.data) - b.limit; extra > 0 {
		b.data = append([]byte(nil), b.data[extra:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.data))
}
