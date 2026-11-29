package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justinstimatze/gantline/queue"
)

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{
		"700M": 700 << 20, "700m": 700 << 20, "1G": 1 << 30, "512MiB": 512 << 20,
		"2048K": 2 << 20, "4096": 4096, "1.5G": 3 << 29, " 700M ": 700 << 20,
	} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "M", "abc", "-5M", "0", "7X"} {
		if _, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q): want an error", in)
		}
	}
}

func TestVmRSSFixture(t *testing.T) {
	status := "Name:\tclaude\nVmPeak:\t 2000000 kB\nVmRSS:\t  982016 kB\nRssAnon:\t 900000 kB\n"
	got, err := vmRSS(strings.NewReader(status))
	if err != nil || got != 982016<<10 {
		t.Fatalf("vmRSS = %d, %v", got, err)
	}
	if _, err := vmRSS(strings.NewReader("Name:\tclaude\n")); err == nil {
		t.Fatal("no VmRSS line: want an error")
	}
	if _, err := vmRSS(strings.NewReader("VmRSS:\t12 MB\n")); err == nil {
		t.Fatal("unexpected unit: want an error")
	}
	if got, err := os.Open("/proc/self/status"); err == nil { // the real file parses too
		defer got.Close()
		if n, err := vmRSS(got); err != nil || n <= 0 {
			t.Fatalf("own VmRSS = %d, %v", n, err)
		}
	}
}

func TestSubagentsActive(t *testing.T) {
	dir := t.TempDir()
	tr := filepath.Join(dir, "sess.jsonl")
	sub := filepath.Join(dir, "sess", "subagents")
	os.MkdirAll(sub, 0o755)
	now := time.Now()
	if a, _ := subagentsActive(tr, now); a {
		t.Fatal("no subagent files: want inactive")
	}
	old := filepath.Join(sub, "agent-old.jsonl")
	os.WriteFile(old, nil, 0o600)
	os.Chtimes(old, now.Add(-10*time.Minute), now.Add(-10*time.Minute))
	if a, _ := subagentsActive(tr, now); a {
		t.Fatal("a transcript 10 min old is not active")
	}
	fresh := filepath.Join(sub, "agent-new.jsonl")
	os.WriteFile(fresh, nil, 0o600)
	os.Chtimes(fresh, now.Add(-30*time.Second), now.Add(-30*time.Second))
	if a, f := subagentsActive(tr, now); !a || f != "agent-new.jsonl" {
		t.Fatalf("a transcript 30 s old: active=%v file=%q", a, f)
	}
	if a, _ := subagentsActive("", now); a {
		t.Fatal("no transcript path: want inactive")
	}
}

func TestRSSDecideGuards(t *testing.T) {
	now := time.Now()
	base := rssInput{RSS: 900 << 20, Threshold: 700 << 20, BoxEmpty: true, Now: now}
	if act, why := rssDecide(base); !act || why == "" {
		t.Fatalf("over threshold, no guard: got act=%v %q", act, why)
	}
	under := base
	under.RSS = 600 << 20
	under.BoxEmpty = false // guards must not log when under the threshold
	if act, why := rssDecide(under); act || why != "" {
		t.Fatalf("under threshold must be silent: act=%v %q", act, why)
	}

	queued := base
	queued.Items = []queue.Item{{ID: "q1", State: queue.Done}, {ID: "q2", State: queue.Pending}}
	cooled := base
	cooled.LastRestart = now.Add(-5 * time.Hour)
	cooledOK := base
	cooledOK.LastRestart = now.Add(-7 * time.Hour)
	draft := base
	draft.BoxEmpty = false

	dir := t.TempDir()
	busy := base
	busy.Transcript = filepath.Join(dir, "s.jsonl")
	os.MkdirAll(filepath.Join(dir, "s", "subagents"), 0o755)
	os.WriteFile(filepath.Join(dir, "s", "subagents", "agent-x.jsonl"), nil, 0o600)

	for name, c := range map[string]struct {
		in   rssInput
		act  bool
		want string
	}{
		"item queued":         {queued, false, "q2 is already queued"},
		"restart under 6 h":   {cooled, false, "ago, under 6h"},
		"restart over 6 h":    {cooledOK, true, "queued"},
		"subagent active":     {busy, false, "subagent agent-x.jsonl"},
		"input box not empty": {draft, false, "input box is not empty"},
	} {
		act, why := rssDecide(c.in)
		if act != c.act || !strings.Contains(why, c.want) {
			t.Errorf("%s: act=%v reason=%q; want act=%v containing %q", name, act, why, c.act, c.want)
		}
	}
}

func TestRSSRestartState(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if !readLastRestart("k").IsZero() {
		t.Fatal("no state: want zero time")
	}
	at := time.Unix(1700000000, 5)
	if err := writeLastRestart("k", at); err != nil {
		t.Fatal(err)
	}
	if got := readLastRestart("k"); !got.Equal(at) {
		t.Fatalf("round trip: %v != %v", got, at)
	}
}
