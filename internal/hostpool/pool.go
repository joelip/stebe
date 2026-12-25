// Package hostpool explores and renders an app with several Catalyst host processes at once.
//
// One host is the coordinator. It runs the sequential search and asks for replays, some of them before it
// needs them, and for a render of each state as soon as it finds it. The other hosts are workers.
//
// The coordinator consumes replies in its own order, so worker timing does not change the search. Workers are
// reused, because launching a host costs far more than a replay. They reset the app's storage in between, and
// check that a replay starts from the expected state. A host that fails the check, or that cannot be reset, is
// replaced. App singletons whose state never shows in the UI are not detected. STEBE_FRESH_HOSTS=1 uses a new
// process for every task instead.
package hostpool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Options configures a pool run.
type Options struct {
	Host          HostSpec
	RendersDir    string
	AstReportPath string
	// Workers defaults to STEBE_WORKERS, or two thirds of the CPU cores up to 24.
	Workers       int
	ReplayTimeout time.Duration
	RenderTimeout time.Duration
	// StallTimeout ends the run when the coordinator has nothing to wait for and stays silent.
	StallTimeout time.Duration
}

// Result is the outcome of a pool run.
type Result struct {
	// RuntimeManifest is the coordinator's `DerivedRuntimeManifest`.
	RuntimeManifest json.RawMessage
	// RenderSummaries are `render_manifest.json` entries in discovery order.
	RenderSummaries []json.RawMessage
	// Failures lists states that could not be rendered.
	Failures []RenderFailure
	Replays  int
	Restarts int
}

// RenderFailure is one render that failed in two separate processes. Nothing was exported for it.
type RenderFailure struct {
	ScenarioID   string
	ScreenSiteID string
	StateID      string
	Variants     string
	Reason       string
}

func (f RenderFailure) String() string {
	return fmt.Sprintf("not rendered: %s#%s (%s): %s", f.ScreenSiteID, f.StateID, f.Variants, f.Reason)
}

type pool struct {
	opts Options
	dir  string

	mu           sync.Mutex
	wake         *sync.Cond
	needed       []message // replays that the search waits for or will ask for next
	replays      []message // speculative replays
	renders      []message
	inFlight     int
	closed       bool // no more tasks will be handed out
	exploreDone  bool // the coordinator sent its manifest
	lastActivity time.Time
	hostCount    int
	summaries    map[string][]json.RawMessage
	result       Result
	coordinator  *hostProcess
	live         map[*hostProcess]string // the kind of task each host performs now
	freshHosts   bool
	reused       int // replays in a process that had done one before
	contaminated int // the ones among them that failed there but not in a new process
	lastProblem  string
	answered     map[string]int           // successful tasks by kind
	slowest      map[string]time.Duration // the longest of them
}

// Run launches the hosts, waits for exploration and every render, and stops all hosts before returning.
func Run(ctx context.Context, opts Options) (*Result, error) {
	if opts.Workers <= 0 {
		opts.Workers, _ = strconv.Atoi(os.Getenv("STEBE_WORKERS"))
	}
	if opts.Workers <= 0 {
		opts.Workers = min(max(runtime.NumCPU()*2/3, 2), 24)
	}
	setDefault := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	setDefault(&opts.ReplayTimeout, 20*time.Second)
	setDefault(&opts.RenderTimeout, 40*time.Second)
	setDefault(&opts.StallTimeout, 60*time.Second)

	dir, err := os.MkdirTemp("", "stebe-hosts-*")
	if err != nil {
		return nil, fmt.Errorf("create host directory: %w", err)
	}
	defer os.RemoveAll(dir)

	p := &pool{opts: opts, dir: dir, summaries: map[string][]json.RawMessage{}, lastActivity: time.Now(), live: map[*hostProcess]string{}, answered: map[string]int{}, slowest: map[string]time.Duration{}}
	p.freshHosts = os.Getenv("STEBE_FRESH_HOSTS") == "1"
	p.wake = sync.NewCond(&p.mu)

	allowDeepStacks()
	p.coordinator, err = p.start("coordinator")
	if err != nil {
		return nil, err
	}

	var workers sync.WaitGroup
	for i := 0; i < opts.Workers; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			p.work()
		}()
	}

	finished := make(chan struct{})
	stopReason := make(chan error, 1)
	go p.watch(ctx, finished, stopReason)

	runErr := p.coordinate()
	p.mu.Lock()
	p.exploreDone = true
	p.needed, p.replays = nil, nil
	if runErr != nil {
		p.stopLocked()
	}
	for host, task := range p.live {
		if task == "replay" { // Speculation that nobody needs any more.
			_ = host.cmd.Process.Kill()
		}
	}
	p.wake.Broadcast()
	p.mu.Unlock()
	p.coordinator.kill()
	workers.Wait()
	close(finished)

	select {
	case reason := <-stopReason:
		return nil, reason
	default:
	}
	if runErr != nil {
		if p.lastProblem != "" {
			return nil, fmt.Errorf("%w\nlast worker problem: %s", runErr, p.lastProblem)
		}
		return nil, runErr
	}
	ids := make([]string, 0, len(p.summaries))
	for id := range p.summaries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p.result.RenderSummaries = append(p.result.RenderSummaries, p.summaries[id]...)
	}
	sort.Slice(p.result.Failures, func(i, j int) bool { return p.result.Failures[i].String() < p.result.Failures[j].String() })
	return &p.result, nil
}

func (p *pool) start(role string) (*hostProcess, error) {
	p.mu.Lock()
	p.hostCount++
	dir := filepath.Join(p.dir, strconv.Itoa(p.hostCount))
	p.mu.Unlock()
	host, err := startHost(p.opts.Host, role, dir, map[string]string{
		"STEBE_EXPORT_OUTPUT_DIR": p.opts.RendersDir,
		"STEBE_AST_REPORT_PATH":   p.opts.AstReportPath,
	})
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.live[host] = ""
	if p.closed {
		_ = host.cmd.Process.Kill()
	}
	return host, nil
}

// stopLocked abandons all work. Killing the hosts unblocks workers that wait for a reply.
func (p *pool) stopLocked() {
	p.closed, p.needed, p.replays, p.renders = true, nil, nil, nil
	for host := range p.live {
		_ = host.cmd.Process.Kill()
	}
	p.wake.Broadcast()
}

func (p *pool) discard(host *hostProcess) {
	host.kill()
	p.mu.Lock()
	delete(p.live, host)
	p.mu.Unlock()
}

// watch stops the run when the context ends or the coordinator hangs.
func (p *pool) watch(ctx context.Context, finished <-chan struct{}, stopReason chan<- error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		var reason error
		select {
		case <-finished:
			return
		case <-ctx.Done():
			reason = fmt.Errorf("explore and render: %w", ctx.Err())
		case <-ticker.C:
			p.mu.Lock()
			waitingForUs := p.inFlight > 0 || len(p.needed) > 0 || len(p.replays) > 0 || p.exploreDone
			stalled := !waitingForUs && time.Since(p.lastActivity) > p.opts.StallTimeout
			p.mu.Unlock()
			if stalled {
				reason = fmt.Errorf("the app did not reach its first screen or stopped responding for %s\n%s", p.opts.StallTimeout, p.coordinator.log)
			}
		}
		if reason != nil {
			stopReason <- reason
			p.mu.Lock()
			p.stopLocked()
			p.mu.Unlock()
			return
		}
	}
}

// coordinate queues the coordinator's requests until it sends the manifest.
func (p *pool) coordinate() error {
	for {
		m, err := p.coordinator.receive(0)
		if err != nil {
			select {
			case <-p.coordinator.exited:
			case <-time.After(2 * time.Second):
			}
			return fmt.Errorf("the app host exited during exploration (%s)\n%s", p.coordinator.cmd.ProcessState, p.coordinator.log)
		}
		p.mu.Lock()
		p.lastActivity = time.Now()
		switch m.Kind {
		case "replay":
			p.replays = append(p.replays, m)
		case "need":
			if i := slices.IndexFunc(p.replays, func(r message) bool { return r.ID == m.ID }); i >= 0 {
				p.needed = append(p.needed, p.replays[i])
				p.replays = slices.Delete(p.replays, i, i+1)
			}
		case "render":
			p.renders = append(p.renders, m)
		case "manifest":
			p.result.RuntimeManifest = m.Payload
			p.mu.Unlock()
			return nil
		}
		p.wake.Signal()
		p.mu.Unlock()
	}
}

// next blocks for a task. Replays go first because exploration waits for them.
func (p *pool) next() (message, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if p.closed {
			return message{}, false
		}
		if len(p.needed) > 0 {
			m := p.needed[0]
			p.needed = p.needed[1:]
			p.inFlight++
			return m, true
		}
		if len(p.replays) > 0 {
			m := p.replays[0]
			p.replays = p.replays[1:]
			p.inFlight++
			return m, true
		}
		if len(p.renders) > 0 {
			m := p.renders[0]
			p.renders = p.renders[1:]
			p.inFlight++
			return m, true
		}
		if p.exploreDone {
			return message{}, false
		}
		p.wake.Wait()
	}
}

func (p *pool) work() {
	// Launch before the first task arrives.
	host, _ := p.start("worker")
	defer func() {
		if host != nil {
			host.close()
		}
	}()
	for {
		task, ok := p.next()
		if !ok {
			return
		}
		var reply message
		reply, host = p.perform(task, host)
		p.finish(task, reply)
		if host != nil && (reply.Retire || p.wantsFreshHosts()) {
			go p.discard(host)
			host = nil
			if p.hasMoreWork() {
				host, _ = p.start("worker")
			}
		}
	}
}

// noteReuse stops reusing hosts when it does not pay off, because the app keeps its state in singletons.
func (p *pool) noteReuse(wasReused bool, failedAttempts int) {
	if !wasReused {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reused++
	p.contaminated += failedAttempts
	if p.reused >= 12 && p.contaminated*4 > p.reused {
		p.freshHosts = true
	}
}

func (p *pool) noteDuration(kind string, took time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answered[kind]++
	p.slowest[kind] = max(p.slowest[kind], took)
}

// timeout shortens the limit once it is known how fast the app is. Exploration waits for hung replays.
func (p *pool) timeout(kind string) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	limit := p.opts.ReplayTimeout
	if kind == "render" {
		limit = p.opts.RenderTimeout
	}
	if p.answered[kind] < 10 {
		return limit
	}
	return min(limit, max(4*p.slowest[kind], 8*time.Second))
}

func (p *pool) hasMoreWork() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closed && (!p.exploreDone || len(p.renders) > 0)
}

func (p *pool) wantsFreshHosts() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.freshHosts
}

// begin records what a host does. It reports false when the result is no longer needed.
func (p *pool) begin(host *hostProcess, kind string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || kind == "replay" && p.exploreDone {
		return false
	}
	p.live[host] = kind
	return true
}

func (p *pool) end(host *hostProcess) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.live[host]; ok {
		p.live[host] = ""
	}
}

// perform runs a task, and runs it once more in a new process if the host crashed, hung, or reached the
// wrong state. App singletons survive between replays, so a new process is the only clean retry.
func (p *pool) perform(task message, host *hostProcess) (message, *hostProcess) {
	problem := "cancelled"
	wasReused := host != nil && host.used
	if host != nil && host.used && task.Fresh {
		p.discard(host)
		host = nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		if host == nil {
			var err error
			if host, err = p.start("worker"); err != nil {
				return message{Error: err.Error()}, nil
			}
		}
		if !p.begin(host, task.Kind) {
			return message{Error: problem}, host
		}
		host.used = true
		task.LastAttempt = attempt == 1
		timeout, started := p.timeout(task.Kind), time.Now()
		err := host.send(task)
		var reply message
		if err == nil {
			reply, err = host.receive(timeout)
		}
		p.end(host)
		if err == nil && reply.OK {
			p.noteReuse(wasReused, attempt)
			p.noteDuration(task.Kind, time.Since(started))
			return reply, host
		}
		switch {
		case err == nil:
			problem = reply.Error
		case errors.Is(err, os.ErrDeadlineExceeded):
			problem = fmt.Sprintf("no reply within %s", timeout)
		default:
			host.kill()
			problem = fmt.Sprintf("the host crashed (%s)", host.cmd.ProcessState)
			if log := host.log.String(); log != "" {
				problem += ": " + crashReason(log)
			}
		}
		p.discard(host)
		host = nil
		p.mu.Lock()
		stopped := p.closed
		p.result.Restarts++
		if !stopped {
			p.lastProblem = problem
		}
		p.mu.Unlock()
		if stopped {
			break
		}
	}
	return message{Error: problem}, nil
}

func (p *pool) finish(task, reply message) {
	if task.Kind == "replay" {
		reply.ID, reply.Kind = task.ID, "replay"
		// Fails only when the coordinator has already finished or crashed.
		_ = p.coordinator.send(reply)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inFlight--
	p.lastActivity = time.Now()
	if task.Kind == "replay" {
		p.result.Replays++
		return
	}
	if p.closed {
		return
	}
	if reply.OK {
		var summaries []json.RawMessage
		if err := json.Unmarshal(reply.Payload, &summaries); err != nil {
			reply.OK, reply.Error = false, err.Error()
		} else {
			p.summaries[task.ID] = summaries
		}
	}
	if !reply.OK {
		p.result.Failures = append(p.result.Failures, renderFailure(task, reply.Error))
	}
}

func renderFailure(task message, reason string) RenderFailure {
	var request struct {
		ScenarioID   string `json:"scenarioId"`
		ScreenSiteID string `json:"screenSiteId"`
		StateID      string `json:"stateId"`
		Variants     []struct {
			Device struct {
				ProfileID string `json:"profileId"`
			} `json:"device"`
			Appearance  string `json:"appearance"`
			DynamicType string `json:"dynamicType"`
		} `json:"variants"`
	}
	_ = json.Unmarshal(task.Payload, &request)
	var variants []string
	for _, v := range request.Variants {
		variants = append(variants, strings.Join([]string{v.Device.ProfileID, v.Appearance, v.DynamicType}, " "))
	}
	return RenderFailure{request.ScenarioID, request.ScreenSiteID, request.StateID, strings.Join(variants, ", "), reason}
}

// crashReason picks the line of a crash log that explains it.
func crashReason(log string) string {
	lines := strings.Split(log, "\n")
	for _, l := range lines {
		if strings.Contains(l, "reason: ") || strings.Contains(l, "Fatal error") || strings.Contains(l, "stebe-host:") {
			return strings.TrimSpace(l)
		}
	}
	return lines[len(lines)-1]
}
