package queue

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/justinstimatze/gantline/internal/proc"
	"github.com/justinstimatze/gantline/journal"
	"github.com/justinstimatze/gantline/relaunch"
	"github.com/justinstimatze/gantline/screen"
)

// watchTask matches a background shell whose whole description says it waits
// for mcp-dispatch messages: "Wait for incoming dispatch messages", "Arm the
// dispatch message watch for demo in the background". Such a watch holds no
// work: mail that arrives with nobody watching is kept for the next session.
// Only these set forms count. "Wait for the build, then send a dispatch
// message" names the same words and is work.
var watchTask = regexp.MustCompile(`(?i)^shell · (?:` +
	`(?:watch|wait) for (?:(?:new|incoming) )?(?:mcp-)?dispatch messages?` +
	`|(?:re-?)?(?:arm|start) (?:the |a )?(?:mcp-)?dispatch message watch` +
	`)(?: for (?:this )?(?:(?:agent|session) )?[\w.-]+)?(?: in (?:the )?background)?$`)

// onlyWatches reports whether tasks is not empty and holds nothing else.
func onlyWatches(tasks []string) bool {
	return len(tasks) > 0 && !slices.ContainsFunc(tasks, func(t string) bool { return !watchTask.MatchString(t) })
}

// watchCmd matches the command line Claude Code 2.1.358 gives the shell of a
// background task that runs mcp-dispatch's dispatch-wait and nothing else:
// "… && eval 'MCP_DISPATCH_AGENT_ID=demo /path/dispatch-wait' < /dev/null
// && pwd -P >| /tmp/claude-1a2b-cwd". Nothing a shell reads as a second
// command fits between the quotes, so "dispatch-wait; make deploy" is work.
// It is matched from the line's first eval, Claude Code's own: a task can
// hold another ("(make deploy &); true && eval dispatch-wait").
var watchCmd = regexp.MustCompile(`^ && eval '?(?:\w+=[\w.@:/~-]* )*(?:python3? )?(?:[\w.@~/-]*/)?dispatch-wait(?: [\w.=-]+)*'? < /dev/null && pwd -P >\| \S+$`)

// watchShells returns nil when the background shells under the claude
// process number exactly tasks and each is running dispatch-wait and has
// nothing else to run. Any shell started with -c directly under claude
// counts, which can include an MCP server or a hook: that errs towards
// leaving the dialog to a person. So does a task that isn't a shell any
// more (exec), since the numbers then differ. It reads the process table
// through gopsutil, so it needs no /proc; whatever can't be read is an error.
func watchShells(claude, tasks int) error {
	tree, err := proc.Snapshot()
	if err != nil {
		return fmt.Errorf("can't read the process tree: %w", err)
	}
	shells := 0
	for _, pid := range tree[claude] {
		argv, err := proc.Argv(pid)
		if err != nil || len(argv) == 0 {
			return fmt.Errorf("can't read the command line of process %d", pid)
		}
		if len(argv) < 3 || !isShell(argv[0]) || !strings.HasPrefix(argv[1], "-") || !strings.HasSuffix(argv[1], "c") {
			continue
		}
		shells++
		line := argv[len(argv)-1]
		if i := strings.Index(line, " && eval "); i < 0 || !watchCmd.MatchString(line[i:]) {
			return fmt.Errorf("background shell %d has a command other than dispatch-wait", pid)
		}
		kids := tree[pid]
		if len(kids) != 1 {
			return fmt.Errorf("background shell %d has %d processes under it, not one dispatch-wait", pid, len(kids))
		}
		kid, err := proc.Argv(kids[0])
		if err != nil || !slices.ContainsFunc(kid[:min(2, len(kid))], func(a string) bool { return filepath.Base(a) == "dispatch-wait" }) {
			return fmt.Errorf("background shell %d is not running dispatch-wait", pid)
		}
	}
	if shells != tasks {
		return fmt.Errorf("the dialog lists %d tasks and claude has %d background shells", tasks, shells)
	}
	return nil
}

func isShell(arg0 string) bool {
	switch strings.TrimPrefix(filepath.Base(arg0), "-") {
	case "bash", "zsh", "sh", "dash", "fish", "ksh":
		return true
	}
	return false
}

// claudePID is the pid of the claude process in the runner's pane.
func (r *runner) claudePID() (int, error) {
	out, err := r.s.Run("display-message", "-p", "-t", r.pane, "#{pane_pid}")
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, err
	}
	if r.o.FindPID != nil {
		return r.o.FindPID(pid)
	}
	return relaunch.FindPID(pid)
}

// exitSettle is how long a dialog that fails answerExit's checks is checked
// again before it is left to a person. A statusline or hook command is a
// shell under claude for a moment too, and the dialog can be half drawn.
const exitSettle = 5 * time.Second

var errNotWatches = errors.New("the list can't be read whole, or holds something not described as a dispatch message watch")

// answerExit answers the dialog that the runner's own /exit opened over
// background work, and returns nil if it pressed Enter, else why not. It is
// the one dialog gantline answers, and only when every task listed is
// described as a dispatch message watch, the process tree agrees
// (watchShells), and the cursor is on "Exit". The screen is read again
// under the pane's write lock just before the key, and must list the same
// tasks.
func (r *runner) answerExit() error {
	release, err := journal.LockWrites(r.key, 10*time.Second)
	if err != nil {
		return err
	}
	defer release()
	read := func() ([]string, error) {
		c, err := r.s.Capture(r.pane)
		if err != nil {
			return nil, err
		}
		tasks, ok := screen.ExitTasks(screen.Cut(c))
		if !ok || !onlyWatches(tasks) {
			return nil, errNotWatches
		}
		return tasks, nil
	}
	tasks, err := read()
	if err != nil {
		return err
	}
	claude, err := r.claudePID()
	if err != nil {
		return err
	}
	if err := watchShells(claude, len(tasks)); err != nil {
		return err
	}
	again, err := read()
	if err != nil {
		return err
	}
	if !slices.Equal(tasks, again) {
		return errors.New("the task list changed while it was checked")
	}
	return r.s.Enter(r.pane)
}
