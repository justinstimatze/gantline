package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/justinstimatze/gantline/internal/audit"
	"github.com/justinstimatze/gantline/internal/proc"
	"github.com/justinstimatze/gantline/journal"
	"github.com/justinstimatze/gantline/queue"
	"github.com/justinstimatze/gantline/relaunch"
	"github.com/justinstimatze/gantline/screen"
	"github.com/justinstimatze/gantline/tmux"
)

const (
	// rssCooldown is how long after a memory-triggered restart the next one is refused.
	rssCooldown = 6 * time.Hour
	// subagentQuiet is how recently a subagent transcript must have been
	// written for its agent to count as still running.
	subagentQuiet = 2 * time.Minute
	rssStateFile  = "rss-restart.json"
)

// rssThen is the follow-up typed after a memory-triggered restart: the
// re-arm text, plus the dispatch id change the session must tell its peers.
const rssThen = rearm + " Your dispatch id changes on restart: broadcast your new id to the agents you work with."

// parseSize reads a byte count such as "700M", "1.5G", "512MiB" or "4096".
// Units are binary (1K = 1024 bytes), matching the kB in /proc.
func parseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	t = strings.TrimSuffix(strings.TrimSuffix(t, "B"), "I")
	mult := int64(1)
	if t != "" {
		switch t[len(t)-1] {
		case 'K':
			mult = 1 << 10
		case 'M':
			mult = 1 << 20
		case 'G':
			mult = 1 << 30
		}
		if mult != 1 {
			t = t[:len(t)-1]
		}
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("bad size %q (want e.g. 700M or 1G)", s)
	}
	return int64(v * float64(mult)), nil
}

// vmRSS reads VmRSS, in bytes, from the text of a /proc/<pid>/status file.
func vmRSS(r io.Reader) (int64, error) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "VmRSS:")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) != 2 || f[1] != "kB" {
			return 0, fmt.Errorf("unexpected VmRSS line %q", sc.Text())
		}
		kb, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			return 0, err
		}
		return kb << 10, nil
	}
	return 0, errors.New("no VmRSS line (not Linux, or the process is gone)")
}

// subagentsActive reports whether any subagent transcript under the
// session's directory was written within subagentQuiet before now. Claude
// Code writes them at <projects>/<cwd>/<session-id>/subagents/agent-*.jsonl,
// beside the session transcript <session-id>.jsonl.
func subagentsActive(transcript string, now time.Time) (bool, string) {
	if transcript == "" {
		return false, ""
	}
	dir := filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents")
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil && now.Sub(fi.ModTime()) < subagentQuiet {
			return true, filepath.Base(f)
		}
	}
	return false, ""
}

// rssInput is everything the restart decision rests on.
type rssInput struct {
	RSS, Threshold int64
	Items          []queue.Item // the pane's queue
	LastRestart    time.Time    // zero if none
	Transcript     string
	BoxEmpty       bool
	BusyShell      string // description of a live background Bash task, "" if none
	Now            time.Time
}

// rssDecide returns whether to queue a restart. When it returns false for
// any reason except being under the threshold, reason is the line for q.log;
// under the threshold it is "" so the hook stays silent.
func rssDecide(in rssInput) (bool, string) {
	if in.RSS <= in.Threshold {
		return false, ""
	}
	over := fmt.Sprintf("rss %dM over %dM", in.RSS>>20, in.Threshold>>20)
	for _, it := range in.Items {
		if !queue.Final(it.State) {
			return false, fmt.Sprintf("rss-restart skipped (%s): %s is already queued", over, it.ID)
		}
	}
	if !in.LastRestart.IsZero() && in.Now.Sub(in.LastRestart) < rssCooldown {
		return false, fmt.Sprintf("rss-restart skipped (%s): last one %s ago, under %s", over, in.Now.Sub(in.LastRestart).Round(time.Minute), rssCooldown)
	}
	if in.BusyShell != "" {
		return false, fmt.Sprintf("rss-restart skipped (%s): a background Bash task is running: %s", over, in.BusyShell)
	}
	if active, f := subagentsActive(in.Transcript, in.Now); active {
		return false, fmt.Sprintf("rss-restart skipped (%s): subagent %s is still active", over, f)
	}
	if !in.BoxEmpty {
		return false, fmt.Sprintf("rss-restart skipped (%s): the input box is not empty", over)
	}
	return true, fmt.Sprintf("rss-restart queued (%s)", over)
}

func rssStatePath(key string) string { return filepath.Join(journal.PaneDir(key), rssStateFile) }

func readLastRestart(key string) time.Time {
	data, err := os.ReadFile(rssStatePath(key))
	if err != nil {
		return time.Time{}
	}
	var st struct {
		T int64 `json:"t"`
	}
	if json.Unmarshal(data, &st) != nil || st.T == 0 {
		return time.Time{}
	}
	return time.Unix(0, st.T)
}

func writeLastRestart(key string, t time.Time) error {
	if err := os.MkdirAll(journal.PaneDir(key), 0o700); err != nil {
		return err
	}
	data, _ := json.Marshal(struct {
		T int64 `json:"t"`
	}{t.UnixNano()})
	return os.WriteFile(rssStatePath(key), data, 0o600)
}

// hookTranscript reads transcript_path from a Stop hook payload on stdin,
// giving up after a short wait so a terminal or an idle pipe can't hang it.
func hookTranscript() string {
	ch := make(chan string, 1)
	go func() {
		raw, _ := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		var in struct {
			Transcript string `json:"transcript_path"`
		}
		json.Unmarshal(raw, &in)
		ch <- in.Transcript
	}()
	select {
	case t := <-ch:
		return t
	case <-time.After(500 * time.Millisecond):
		return ""
	}
}

// rssRestart handles `gantline restart --if-rss-over SIZE [--dry-run]`. It
// is built to run from a Stop hook, so it always returns: whatever goes
// wrong becomes a q.log line and the caller exits 0.
func rssRestart(s tmux.Server, pane, sizeArg string, dryRun bool) {
	logf, _ := os.OpenFile(filepath.Join(audit.StateDir(), "q.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	id := pane
	logLine := func(format string, a ...any) {
		msg := fmt.Sprintf(format, a...)
		if dryRun {
			fmt.Println("gantline restart (dry run):", msg)
			return
		}
		if logf != nil {
			fmt.Fprintf(logf, "%s q %s: %s\n", time.Now().Format(time.RFC3339), id, msg)
		}
	}
	defer func() {
		if r := recover(); r != nil {
			logLine("rss-restart: panic: %v", r)
		}
	}()
	threshold, err := parseSize(sizeArg)
	if err != nil {
		logLine("rss-restart: %v", err)
		return
	}
	id, key, err := resolve(s, pane)
	if err != nil {
		logLine("rss-restart: %v", err)
		return
	}
	out, err := s.Run("display-message", "-p", "-t", id, "#{pane_pid}")
	if err != nil {
		logLine("rss-restart: %v", err)
		return
	}
	panePID, _ := strconv.Atoi(strings.TrimSpace(out))
	pid, err := relaunch.FindPID(panePID)
	if err != nil {
		logLine("rss-restart: %v", err)
		return
	}
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		logLine("rss-restart: %v", err)
		return
	}
	rss, err := vmRSS(f)
	f.Close()
	if err != nil {
		logLine("rss-restart: pid %d: %v", pid, err)
		return
	}
	transcript := hookTranscript()
	if st, _, _ := journal.Load(key); transcript == "" {
		transcript = st.Transcript
	}
	items, _ := queue.Items(key)
	boxEmpty := false
	if c, err := s.Capture(id); err == nil {
		d, ok := screen.Input(c)
		boxEmpty = ok && d == ""
	}
	in := rssInput{RSS: rss, Threshold: threshold, Items: items, LastRestart: readLastRestart(key),
		Transcript: transcript, BoxEmpty: boxEmpty, Now: time.Now()}
	if tree, err := proc.Snapshot(); err == nil {
		in.BusyShell = busyShell(tree, pid, selfAncestors(tree), func(p int) string {
			a, _ := proc.Argv(p)
			return strings.Join(a, " ")
		})
	}
	act, reason := rssDecide(in)
	if dryRun && reason == "" {
		fmt.Printf("gantline restart (dry run): claude pid %d rss %dM, under the %dM threshold: would do nothing\n", pid, rss>>20, threshold>>20)
		return
	}
	if reason != "" && !act {
		logLine("%s", reason)
		return
	}
	if !act {
		return
	}
	model, err := currentModel(key)
	if err != nil {
		logLine("rss-restart: %v", err)
		return
	}
	if dryRun {
		fmt.Printf("gantline restart (dry run): claude pid %d rss %dM over the %dM threshold, no guard applies: would queue a relaunch on %s with follow-up %q\n", pid, rss>>20, threshold>>20, model, rssThen)
		return
	}
	if logf == nil {
		return
	}
	it, _, err := queueRelaunch(s, id, key, model, rssThen, 30*time.Minute, logf)
	if err != nil {
		logLine("rss-restart: %v", err)
		return
	}
	if err := writeLastRestart(key, time.Now()); err != nil {
		logLine("rss-restart: %v", err)
	}
	logLine("%s as %s", reason, it.ID)
}

// shellSnapshot marks the Bash tool's shells: Claude Code starts each as
// `/bin/bash -c source <...>/.claude/shell-snapshots/snapshot-...`.
const shellSnapshot = "/shell-snapshots/snapshot-"

// busyShell describes the first live background Bash task among claude's
// children, or returns "". A task is a child running a shell-snapshot bash;
// MCP servers are not. A shell whose only descendants are dispatch-wait is
// ignored (the restart follow-up re-arms it), and so is any shell in self,
// the hook's own ancestry. A shell with no descendants counts: it may be a
// loop between its sleeps. args gives a process's command line.
func busyShell(tree proc.Tree, claude int, self map[int]bool, args func(int) string) string {
	for _, c := range tree[claude] {
		if self[c] {
			continue
		}
		cmd := args(c)
		if !strings.Contains(cmd, shellSnapshot) {
			continue
		}
		var desc []int
		var walk func(int)
		walk = func(p int) {
			for _, k := range tree[p] {
				desc = append(desc, k)
				walk(k)
			}
		}
		walk(c)
		waiting := len(desc) > 0
		for _, d := range desc {
			if !strings.Contains(args(d), "dispatch-wait") {
				waiting = false
			}
		}
		if waiting {
			continue
		}
		what := cmd
		for _, d := range desc {
			if !strings.Contains(args(d), "dispatch-wait") {
				what = args(d)
				break
			}
		}
		if r := []rune(what); len(r) > 100 {
			what = "..." + string(r[len(r)-100:])
		}
		return fmt.Sprintf("pid %d %s", c, what)
	}
	return ""
}

// selfAncestors is this process and every ancestor of it.
func selfAncestors(tree proc.Tree) map[int]bool {
	parent := map[int]int{}
	for p, kids := range tree {
		for _, k := range kids {
			parent[k] = p
		}
	}
	self := map[int]bool{}
	for p := os.Getpid(); p > 1 && !self[p]; p = parent[p] {
		self[p] = true
	}
	return self
}
