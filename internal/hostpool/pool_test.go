package hostpool

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary stands in for the Catalyst host when FAKE_HOST is set.
func TestMain(m *testing.M) {
	if mode := os.Getenv("FAKE_HOST"); mode != "" {
		runFakeHost(mode)
		return
	}
	os.Exit(m.Run())
}

func runFakeHost(mode string) {
	in, out := bufio.NewReader(os.NewFile(3, "in")), json.NewEncoder(os.NewFile(4, "out"))
	receive := func() (m message, ok bool) {
		line, err := in.ReadBytes('\n')
		return m, err == nil && json.Unmarshal(line, &m) == nil
	}
	if os.Getenv("STEBE_ROLE") == "worker" {
		for used := false; ; used = true {
			m, ok := receive()
			if !ok {
				return
			}
			reply := message{ID: m.ID, OK: true, Payload: json.RawMessage(fmt.Sprintf(`[{"id":%q,"reused":%v}]`, m.ID, used))}
			switch {
			case mode == "crash" && m.ID == "bad":
				fmt.Fprintln(os.Stderr, "Fatal error: index out of range")
				os.Exit(3)
			case mode == "hang" && m.ID == "bad":
				time.Sleep(time.Minute)
			case mode == "contaminated" && used:
				reply.OK, reply.Error = false, "wrong screen"
			case mode == "retire":
				reply.Retire = true
			}
			_ = out.Encode(reply)
		}
	}
	switch mode {
	case "silent":
		time.Sleep(time.Minute)
	case "coordinator-crash":
		fmt.Fprintln(os.Stderr, "Fatal error: no root view")
		os.Exit(1)
	}
	for _, id := range []string{"a", "bad", "c"} {
		_ = out.Encode(message{Kind: "replay", ID: id})
	}
	_ = out.Encode(message{Kind: "need", ID: "c"})
	for i := range 4 {
		payload := `{"screenSiteId":"home","stateId":"empty","variants":[{"device":{"profileId":"phone"},"appearance":"dark","dynamicType":"default"}]}`
		id := fmt.Sprintf("render-%d", i)
		if i == 3 && (mode == "crash" || mode == "hang") {
			id = "bad"
		}
		_ = out.Encode(message{Kind: "render", ID: id, Payload: json.RawMessage(payload)})
	}
	replies := map[string]bool{}
	for len(replies) < 3 {
		m, ok := receive()
		if !ok {
			return
		}
		replies[m.ID] = m.OK
	}
	raw, _ := json.Marshal(replies)
	_ = out.Encode(message{Kind: "manifest", Payload: raw})
	_, _ = receive()
}

func runMode(t *testing.T, ctx context.Context, mode string) (*Result, error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Run(ctx, Options{
		Host: HostSpec{Executable: exe, Environment: map[string]string{"FAKE_HOST": mode}}, RendersDir: t.TempDir(), Workers: 2,
		ReplayTimeout: 700 * time.Millisecond, RenderTimeout: 700 * time.Millisecond, StallTimeout: 700 * time.Millisecond,
	})
}

func TestRunCollectsEverythingInOrder(t *testing.T) {
	for _, mode := range []string{"ok", "retire", "contaminated"} {
		t.Run(mode, func(t *testing.T) {
			res, err := runMode(t, t.Context(), mode)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(res.RuntimeManifest); got != `{"a":true,"bad":true,"c":true}` {
				t.Errorf("manifest = %s", got)
			}
			if len(res.Failures) != 0 || len(res.RenderSummaries) != 4 {
				t.Fatalf("got %d renders and failures %v", len(res.RenderSummaries), res.Failures)
			}
			for i, s := range res.RenderSummaries {
				if !strings.Contains(string(s), fmt.Sprintf("render-%d", i)) {
					t.Errorf("render %d is %s", i, s)
				}
				if mode != "ok" && strings.Contains(string(s), `"reused":true`) {
					t.Errorf("render %d came from a used process", i)
				}
			}
		})
	}
}

func TestCrashesAndHangsAreReportedAndDoNotStopTheRun(t *testing.T) {
	for mode, reason := range map[string]string{"crash": "Fatal error: index out of range", "hang": "no reply within"} {
		t.Run(mode, func(t *testing.T) {
			res, err := runMode(t, t.Context(), mode)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(res.RuntimeManifest); got != `{"a":true,"bad":false,"c":true}` {
				t.Errorf("manifest = %s", got)
			}
			if len(res.RenderSummaries) != 3 || len(res.Failures) != 1 {
				t.Fatalf("got %d renders and failures %v", len(res.RenderSummaries), res.Failures)
			}
			f := res.Failures[0]
			if f.ScreenSiteID != "home" || f.StateID != "empty" || f.Variants != "phone dark default" || !strings.Contains(f.Reason, reason) {
				t.Errorf("failure = %+v", f)
			}
		})
	}
}

func TestRunStopsWhenTheCoordinatorFails(t *testing.T) {
	if _, err := runMode(t, t.Context(), "coordinator-crash"); err == nil || !strings.Contains(err.Error(), "no root view") {
		t.Errorf("crash: %v", err)
	}
	if _, err := runMode(t, t.Context(), "silent"); err == nil || !strings.Contains(err.Error(), "did not reach its first screen") {
		t.Errorf("silence: %v", err)
	}
}

func TestCancellingStopsAllHosts(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := runMode(t, ctx, "silent"); err == nil {
		t.Fatal("expected an error")
	}
	if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "stebe-hosts-*")); len(left) != 0 {
		t.Errorf("left behind %v", left)
	}
	if out, _ := exec.Command("pgrep", "-P", fmt.Sprint(os.Getpid())).Output(); strings.Count(string(out), "\n") > 1 { // pgrep itself
		t.Errorf("hosts still run: %s", out)
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	b := &tailBuffer{limit: 8}
	for range 10 {
		fmt.Fprint(b, "0123456789")
	}
	if got := b.String(); !strings.HasSuffix(got, "456789") || len(got) > 16 {
		t.Errorf("tail = %q", got)
	}
}
