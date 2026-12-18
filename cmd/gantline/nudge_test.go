package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNudgeDecide(t *testing.T) {
	base := nudgeInput{Session: "s1", Context: 250_000, Over: 200_000, Every: 100_000}
	if r := nudgeDecide(base); !strings.Contains(r, "250k") || !strings.Contains(r, "350k") || !strings.Contains(r, "gantline q '/clear'") || !strings.Contains(r, "gantline q '/compact'") {
		t.Fatalf("over the threshold should ask, got %q", r)
	}
	cases := map[string]func(*nudgeInput){
		"under":           func(in *nudgeInput) { in.Context = 150_000 },
		"reentry":         func(in *nudgeInput) { in.Reentry = true },
		"queued":          func(in *nudgeInput) { in.Queued = true },
		"draft":           func(in *nudgeInput) { in.Draft = true },
		"subagent":        func(in *nudgeInput) { in.Subagent = true },
		"saving":          func(in *nudgeInput) { in.Saving = true },
		"asked this step": func(in *nudgeInput) { in.Last = nudgeState{Session: "s1", Context: 210_000} },
	}
	for name, mut := range cases {
		in := base
		mut(&in)
		if r := nudgeDecide(in); r != "" {
			t.Errorf("%s: want no nudge, got %q", name, r)
		}
	}
	in := base
	in.Last = nudgeState{Session: "s1", Context: 140_000}
	if nudgeDecide(in) == "" {
		t.Error("a step past the last ask should ask again")
	}
	in.Last = nudgeState{Session: "old", Context: 900_000}
	if nudgeDecide(in) == "" {
		t.Error("a new session should not inherit the old one's last ask")
	}
}

func TestLastContextSkipsSidechainsAndTakesTheLatest(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	lines := `{"type":"assistant","message":{"usage":{"input_tokens":1,"cache_read_input_tokens":100,"cache_creation_input_tokens":10}}}
{"type":"user","message":{"content":[{"type":"text","text":"[save-mark] save now"}]}}
{"type":"user","message":{"content":[{"type":"tool_result","content":"out"}]}}
{"type":"assistant","message":{"usage":{"input_tokens":2,"cache_read_input_tokens":300000,"cache_creation_input_tokens":5}}}
{"type":"assistant","isSidechain":true,"message":{"usage":{"input_tokens":1,"cache_read_input_tokens":7,"cache_creation_input_tokens":0}}}
`
	os.WriteFile(p, []byte(lines), 0o600)
	if got, prompt := lastContext(p); got != 300_007 || prompt != "[save-mark] save now" {
		t.Fatalf("got %d %q", got, prompt)
	}
}

func TestTokens(t *testing.T) {
	for in, want := range map[string]int64{"200k": 200_000, "1.5M": 1_500_000, "90000": 90_000, "junk": 7} {
		if got := tokens(in, 7); got != want {
			t.Errorf("%s: got %d want %d", in, got, want)
		}
	}
}
