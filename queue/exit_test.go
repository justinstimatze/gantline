package queue

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/justinstimatze/gantline/internal/proc"
	"github.com/justinstimatze/gantline/journal"
)

// background starts cmd the way Claude Code starts a background task: a
// shell directly under the claude process, whose part this test process
// plays. In cmd, dispatch-wait is a stand-in that sleeps, run by python3 as
// the real one is. It returns once the shell has started its command.
func background(t *testing.T, cmd string) (stop func()) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	dir := t.TempDir()
	wait := filepath.Join(dir, "bin", "dispatch-wait")
	os.MkdirAll(filepath.Dir(wait), 0o700)
	if err := os.WriteFile(wait, []byte("#!/usr/bin/env python3\nimport time\ntime.sleep(60)\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	line := "source /dev/null 2>/dev/null || true && eval '" + strings.ReplaceAll(cmd, "dispatch-wait", wait) +
		"' < /dev/null && pwd -P >| " + filepath.Join(dir, "cwd")
	c := exec.Command("bash", "-c", line)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	stop = sync.OnceFunc(func() { syscall.Kill(-c.Process.Pid, syscall.SIGKILL); c.Wait() })
	t.Cleanup(stop)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		tree, _ := proc.Snapshot()
		if kids := tree[c.Process.Pid]; len(kids) > 0 {
			// Past the "env python3" and the fork, when it has its own argv.
			if a, _ := proc.Argv(kids[0]); len(a) > 0 && a[0] != "bash" && !strings.HasSuffix(a[0], "env") {
				return stop
			}
		}
		if a, _ := proc.Argv(c.Process.Pid); len(a) > 0 && a[0] == "sleep" {
			return stop // exec replaced the shell
		}
	}
	t.Fatalf("%q never started", cmd)
	return nil
}

func TestWatchShells(t *testing.T) {
	const watch = "MCP_DISPATCH_AGENT_ID=demo dispatch-wait"
	for _, c := range []struct {
		name  string
		cmds  []string
		tasks int
		ok    bool
	}{
		{"one watch", []string{watch}, 1, true},
		{"two watches", []string{watch, "dispatch-wait --interval 1"}, 2, true},
		{"another job", []string{"sleep 60"}, 1, false},
		{"a watch and a job", []string{watch, "sleep 60"}, 2, false},
		{"work after the watch", []string{"dispatch-wait; sleep 60"}, 1, false},
		{"work beside the watch", []string{"sleep 60 & dispatch-wait"}, 1, false},
		{"a watch of something else", []string{"tail -f " + os.DevNull + " dispatch-wait"}, 1, false},
		{"work detached before an eval of the watch", []string{"(sleep 60 &); true && eval dispatch-wait"}, 1, false},
		{"a pipeline", []string{"dispatch-wait | sh"}, 1, false},
		{"a command substitution", []string{"dispatch-wait $(sleep 60)"}, 1, false},
		{"a second line", []string{"dispatch-wait\nsleep 60"}, 1, false},
		{"exec leaves no shell", []string{"exec sleep 60"}, 1, false},
		{"a task with no process", []string{watch}, 2, false},
		{"a shell not in the list", []string{watch, watch}, 1, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, cmd := range c.cmds {
				background(t, cmd)
			}
			if err := watchShells(os.Getpid(), c.tasks); (err == nil) != c.ok {
				t.Errorf("watchShells = %v, want ok %v", err, c.ok)
			}
		})
	}
}

// asClaude makes the runner take this test process for the pane's claude.
func asClaude(o RunOptions) RunOptions {
	o.FindPID = func(int) (int, error) { return os.Getpid(), nil }
	return o
}

func TestOnlyWatches(t *testing.T) {
	watch := "shell · Arm dispatch message watch for demo"
	for _, w := range []string{watch, "shell · Wait for dispatch messages",
		"shell · Re-arm the mcp-dispatch message watch", "shell · Watch for incoming dispatch messages",
		"shell · Start dispatch message watch for this agent", "shell · Arm dispatch message watch for agent demo in the background"} {
		if !onlyWatches([]string{w}) {
			t.Errorf("%q not taken for a watch", w)
		}
	}
	for _, tasks := range [][]string{nil, {watch, "shell · Sleep 900 seconds"}, {"shell · Dispatch the deploy job"},
		{"shell · Watch the build"}, {"shell · Wait for the build, then send a dispatch message"},
		{"shell · Watch CI and post dispatch messages"}, {"shell · Wait for dispatch messages and deploy each one"},
		{"shell · Wait for dispatch messages then depl…"}, {watch + " … +1 item"}, {"agent · Wait for dispatch messages"}} {
		if onlyWatches(tasks) {
			t.Errorf("%q taken for watches only", tasks)
		}
	}
}

// The dialog draws a second after /exit. With only message watches running
// the runner exits. Verify.Start is left unset, as in real use: the wait for
// the dialog must fall back to its default, not to zero.
func TestRunExitStopsWatches(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	os.MkdirAll(journal.PaneDir("k"), 0o700)
	s, pane := fakePane(t, "FAKE_EXIT_TASKS='shell · Arm dispatch message watch for demo|shell · Wait for dispatch messages'", "FAKE_EVENTS="+eventsPath("k"))
	background(t, "MCP_DISPATCH_AGENT_ID=demo dispatch-wait")
	background(t, "dispatch-wait")
	Add("k", "/exit", "", 10*time.Second, true, time.Now())
	o := asClaude(fastRun)
	o.Verify.Start = 0
	Run(s, pane, "k", o)
	items, _ := Items("k")
	if items[0].State != Done || !strings.Contains(screenOf(s), "EXITED") {
		t.Fatalf("item = %+v\n%s", items[0], screenOf(s))
	}
}

// A statusline or hook command is a shell under claude too, for a moment.
// One running at the first check must not leave the dialog to a person.
func TestRunExitWaitsOutPassingShell(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	os.MkdirAll(journal.PaneDir("k"), 0o700)
	s, pane := fakePane(t, "FAKE_EXIT_TASKS='shell · Wait for dispatch messages'", "FAKE_EVENTS="+eventsPath("k"))
	background(t, "dispatch-wait")
	stop := background(t, "sleep 60")
	go func() {
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end) && !strings.Contains(screenOf(s), "1. Exit and stop tasks"); {
			time.Sleep(20 * time.Millisecond)
		}
		time.Sleep(time.Second)
		stop()
	}()
	Add("k", "/exit", "", 20*time.Second, true, time.Now())
	Run(s, pane, "k", asClaude(fastRun))
	items, _ := Items("k")
	if items[0].State != Done || !strings.Contains(screenOf(s), "EXITED") {
		t.Fatalf("item = %+v\n%s", items[0], screenOf(s))
	}
}

// A job described as a watch: the process tree shows it isn't one, so the
// dialog is left to a person. The same when no claude process is found.
func TestRunExitLeavesMislabelledWork(t *testing.T) {
	background(t, "sleep 60")
	for want, o := range map[string]RunOptions{"other than dispatch-wait": asClaude(fastRun), "no claude process": fastRun} {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		os.MkdirAll(journal.PaneDir("k"), 0o700)
		s, pane := fakePane(t, "FAKE_EXIT_TASKS='shell · Wait for dispatch messages'", "FAKE_EVENTS="+eventsPath("k"))
		Add("k", "/exit", "", 4*time.Second, true, time.Now())
		var mu sync.Mutex
		var logs []string
		o.Log = func(f string, a ...any) { mu.Lock(); logs = append(logs, fmt.Sprintf(f, a...)); mu.Unlock() }
		Run(s, pane, "k", o)
		items, _ := Items("k")
		if items[0].State != Unconfirmed || !strings.Contains(items[0].Detail, "left unanswered: Background work is running") {
			t.Errorf("%s: item = %+v", want, items[0])
		}
		if c := screenOf(s); !strings.Contains(c, "1. Exit and stop tasks") {
			t.Errorf("%s: the dialog was answered:\n%s", want, c)
		}
		mu.Lock()
		if all := strings.Join(logs, "\n"); !strings.Contains(all, want) {
			t.Errorf("log doesn't say %q:\n%s", want, all)
		}
		mu.Unlock()
	}
}

// Any other task, or a list folded to "… +1 item", leaves the dialog to a
// person.
func TestRunExitLeavesOtherWork(t *testing.T) {
	for _, other := range []string{"shell · Sleep 900 seconds", "… +1 item"} {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		os.MkdirAll(journal.PaneDir("k"), 0o700)
		s, pane := fakePane(t, "FAKE_EXIT_TASKS='shell · Arm dispatch message watch for demo|"+other+"'", "FAKE_EVENTS="+eventsPath("k"))
		Add("k", "/exit", "", 5*time.Second, true, time.Now())
		Run(s, pane, "k", asClaude(fastRun))
		items, _ := Items("k")
		if items[0].State != Unconfirmed || !strings.Contains(items[0].Detail, "left unanswered: Background work is running") {
			t.Errorf("%s: item = %+v", other, items[0])
		}
		if c := screenOf(s); !strings.Contains(c, "1. Exit and stop tasks") {
			t.Errorf("%s: the dialog was answered:\n%s", other, c)
		}
	}
}

// Queued while a new session was still starting: no turn has run, so there
// is no Stop to wait for.
func TestRunFreshSessionHasNoTurnToWaitFor(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, pane := fakePane(t, "FAKE_EVENTS="+eventsPath("k"))
	now := time.Now()
	Add("k", "hello", "", 5*time.Second, false, now)
	journal.Append("k", journal.Event{T: now.Add(300 * time.Millisecond).UnixNano(), Ev: "SessionStart", Source: "startup"})
	Run(s, pane, "k", fastRun)
	items, _ := Items("k")
	if items[0].State != Done {
		t.Fatalf("item = %+v\n%s", items[0], screenOf(s))
	}
}
