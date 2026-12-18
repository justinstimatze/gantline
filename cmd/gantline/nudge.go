package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/justinstimatze/gantline/journal"
	"github.com/justinstimatze/gantline/queue"
	"github.com/justinstimatze/gantline/screen"
	"github.com/justinstimatze/gantline/tmux"
)

// Every turn rereads the whole context, so a session's cost per turn grows with
// its length. nudgeReset is a Stop hook: once a session's context passes a
// threshold, it blocks the stop once and asks the model whether this is a work
// boundary. At a boundary the model queues /clear (a save-before-reset hook may hold it for a
// hand-off); mid-task it may queue /compact or carry on. Only the model knows
// whether it is mid-task, so the hook asks and never resets anything itself.

const nudgeStateFile = "nudge-reset.json"

type nudgeInput struct {
	Session  string
	Context  int64 // tokens in the last assistant turn's input
	Over     int64
	Every    int64
	Last     nudgeState
	Queued   bool // a gantline command is still pending for this pane
	Draft    bool // the input box holds text
	Reentry  bool // stop_hook_active: this stop follows a hook's block
	Subagent bool
	Saving   bool // the last prompt carries the --quiet-after marker: a save is running
}

type nudgeState struct {
	Session string `json:"session"`
	Context int64  `json:"context"`
}

// nudgeDecide returns the reason text to block with, or "" to let the stop
// through.
func nudgeDecide(in nudgeInput) string {
	if in.Context <= in.Over || in.Reentry || in.Queued || in.Draft || in.Subagent || in.Saving {
		return ""
	}
	if in.Last.Session == in.Session && in.Context < in.Last.Context+in.Every {
		return ""
	}
	k := func(n int64) string { return fmt.Sprintf("%dk", n/1000) }
	return fmt.Sprintf("gantline: this session's context is %s tokens and every turn rereads all of it. "+
		"If nothing waits on a background task or subagent and the context is mostly finished work, reset now: "+
		"first record anything a later session needs in the project's docs, asks or memory, then end the turn by running "+
		"`gantline q '/compact'` if the next work continues this thread, or `gantline q '/clear'` if it is unrelated; "+
		"if a save-before-reset hook holds the reset, do the save it asks for. "+
		"If you are in the middle of something that needs this conversation's detail, carry on. "+
		"Either way keep this reply to one or two lines; you will be asked again at %s.",
		k(in.Context), k(in.Context+in.Every))
}

// lastContext returns the input size of the last assistant turn in a
// transcript and the text of the last prompt (not a tool result), reading
// only the file's tail.
func lastContext(path string) (int64, string) {
	f, err := os.Open(path)
	if err != nil {
		return 0, ""
	}
	defer f.Close()
	const tail = 512 << 10
	if fi, err := f.Stat(); err == nil && fi.Size() > tail {
		f.Seek(fi.Size()-tail, io.SeekStart)
	}
	var last int64
	var prompt string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if bytes.HasPrefix(line, []byte(`{`)) && bytes.Contains(line, []byte(`"type":"user"`)) && !bytes.Contains(line, []byte(`"tool_result"`)) {
			var u struct {
				Message struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &u) == nil {
				var str string
				var blocks []struct {
					Text string `json:"text"`
				}
				if json.Unmarshal(u.Message.Content, &str) == nil {
					prompt = str
				} else if json.Unmarshal(u.Message.Content, &blocks) == nil {
					prompt = ""
					for _, b := range blocks {
						prompt += b.Text
					}
				}
			}
			continue
		}
		if !bytes.Contains(line, []byte(`"cache_read_input_tokens"`)) {
			continue
		}
		var d struct {
			Type      string `json:"type"`
			Sidechain bool   `json:"isSidechain"`
			Message   struct {
				Usage struct {
					In    int64 `json:"input_tokens"`
					Read  int64 `json:"cache_read_input_tokens"`
					Write int64 `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &d) != nil || d.Type != "assistant" || d.Sidechain {
			continue
		}
		u := d.Message.Usage
		last = u.In + u.Read + u.Write
	}
	return last, prompt
}

// nudgeReset handles `gantline nudge-reset --over SIZE [--every SIZE] [--quiet-after MARK] [--dry-run]`.
// --quiet-after names a marker that a save-before-reset hook puts in its save
// prompt; while the last prompt carries it, the save is running and a second
// reset would cut it short, so the hook stays quiet.
// It is a Stop hook: it always exits 0 and prints either nothing or a block
// decision.
func nudgeReset(s tmux.Server, args []string) {
	over, every, dry, mark := int64(200_000), int64(100_000), false, ""
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--over" && i+1 < len(args):
			i++
			over = tokens(args[i], over)
		case a == "--every" && i+1 < len(args):
			i++
			every = tokens(args[i], every)
		case a == "--quiet-after" && i+1 < len(args):
			i++
			mark = args[i]
		case a == "--dry-run":
			dry = true
		}
	}
	raw, _ := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	var p struct {
		Session    string `json:"session_id"`
		Transcript string `json:"transcript_path"`
		Active     bool   `json:"stop_hook_active"`
	}
	json.Unmarshal(raw, &p)
	key := journal.KeyFromEnv()
	if key == "" || p.Transcript == "" {
		return
	}
	ctx, prompt := lastContext(p.Transcript)
	in := nudgeInput{Session: p.Session, Context: ctx, Over: over, Every: every,
		Reentry: p.Active, Last: readNudge(key), Saving: mark != "" && strings.Contains(prompt, mark)}
	if items, _ := queue.Items(key); len(items) > 0 {
		for _, it := range items {
			if !queue.Final(it.State) {
				in.Queued = true
			}
		}
	}
	if id, _, err := resolve(s, ""); err == nil {
		if c, err := s.Capture(id); err == nil {
			d, ok := screen.Input(c)
			in.Draft = ok && d != ""
		}
	}
	in.Subagent, _ = subagentsActive(p.Transcript, time.Now())
	reason := nudgeDecide(in)
	if dry {
		fmt.Printf("gantline nudge-reset (dry run): context %d, over %d: %q\n", in.Context, over, reason)
		return
	}
	if reason == "" {
		return
	}
	writeNudge(key, nudgeState{Session: p.Session, Context: in.Context})
	out, _ := json.Marshal(map[string]string{"decision": "block", "reason": reason})
	fmt.Println(string(out))
}

// tokens reads "200k", "1.5M" or "200000" as a token count.
func tokens(s string, def int64) int64 {
	var v float64
	var unit string
	if n, _ := fmt.Sscanf(s, "%g%s", &v, &unit); n == 0 || v <= 0 {
		return def
	}
	switch unit {
	case "k", "K":
		v *= 1e3
	case "m", "M":
		v *= 1e6
	}
	return int64(v)
}

func nudgePath(key string) string { return filepath.Join(journal.PaneDir(key), nudgeStateFile) }

func readNudge(key string) nudgeState {
	var st nudgeState
	if data, err := os.ReadFile(nudgePath(key)); err == nil {
		json.Unmarshal(data, &st)
	}
	return st
}

func writeNudge(key string, st nudgeState) {
	os.MkdirAll(journal.PaneDir(key), 0o700)
	data, _ := json.Marshal(st)
	os.WriteFile(nudgePath(key), data, 0o600)
}
