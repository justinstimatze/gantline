package screen

import (
	"strings"
	"testing"
)

const rule40 = "────────────────────────────────────────"

// Boxes the bottom of a short pane cuts off, shaped like 2.1.358 captures.
func TestClippedBox(t *testing.T) {
	const typed = "Open /srv/demo/docs/notes/chapter-some-long-file-name.md and list all of the headings in the file."
	whole := "  Claude Code\n\n" + rule40 + "\n❯\u00a0Open /srv/demo/docs/notes/chapter-some\n  -long-file-name.md and list all of\n  the headings in the file.\n"
	scrolled := "  Claude Code\n\n─── ↑ 1 more ───────────────────────────\n  -long-file-name.md and list all of\n"
	for name, c := range map[string]string{"whole": whole, "scrolled": scrolled} {
		l := Cut(c)
		if !l.Clipped || l.Box.Empty() || !l.Dialog.Empty() {
			t.Fatalf("%s: layout %+v", name, l)
		}
		in, found := Input(c)
		if !found || !SameText(in, typed) {
			t.Errorf("%s: Input = %q, %v; want it to match the typed text", name, in, found)
		}
		if SameText(in, "Something else entirely, typed by a person") {
			t.Errorf("%s: matched text nobody typed", name)
		}
	}
	// An empty first row says nothing about the rows below it.
	for _, row := range []string{"❯\u00a0", "❯\u00a0Try \"fix the bug\""} {
		if in, found := Input("  x\n" + rule40 + "\n" + row + "\n"); found {
			t.Errorf("clipped row %q read as a box holding %q", row, in)
		}
	}
}

func TestNotClippedBox(t *testing.T) {
	for name, c := range map[string]string{
		"dialog":              rule40 + "\n Trust this folder?\n\n ❯ No, exit\n   Yes, I trust this folder\n",
		"options at column 0": rule40 + "\n❯ 1. Yes\n  2. No\n",
		"room under it":       rule40 + "\n❯\u00a0hello\n\n",
		"output under it":     rule40 + "\n❯\u00a0hello\n● done\n",
	} {
		if l := Cut(c); l.Clipped {
			t.Errorf("%s read as a clipped box: %+v", name, l)
		}
	}
}

func TestExitTasks(t *testing.T) {
	head := strings.Repeat("▔", 40) + "\n  Background work is running\n  The following will stop when you\n  exit:\n\n"
	opts := "\n  ❯ 1. Exit and stop tasks\n    2. Move to background and exit\n    3. Stay\n\n  enter to confirm · esc to cancel\n"
	watch := "  shell · Arm dispatch message watch\n       for demo\n"
	tasks, ok := ExitTasks(Cut(head + watch + "  shell · Sleep 900 seconds in\n       background\n" + opts))
	if !ok || len(tasks) != 2 || tasks[0] != "shell · Arm dispatch message watch for demo" || tasks[1] != "shell · Sleep 900 seconds in background" {
		t.Errorf("tasks = %q, %v", tasks, ok)
	}
	for name, c := range map[string]string{
		"folded list":     head + watch + "  … +1 item\n" + opts,
		"fold indented":   head + watch + "       … +1 item\n" + opts,
		"option in text":  head + watch + "       ❯ 1. Exit x\n  … +1 item\n" + opts,
		"options cut off": head + watch,
		"no tasks":        head + opts,
		"cursor moved":    head + watch + "\n    1. Exit and stop tasks\n  ❯ 2. Move to background and exit\n    3. Stay\n",
		"other dialog":    strings.Repeat("▔", 40) + "\n  Switch model?\n  ❯ 1. Yes, switch\n    2. No\n",
	} {
		if tasks, ok := ExitTasks(Cut(c)); ok {
			t.Errorf("%s: ok with tasks %q", name, tasks)
		}
	}
}

func TestEndShown(t *testing.T) {
	const typed = "keep the plan, keep the plan, and stop"
	for in, want := range map[string]bool{
		typed:                                 true,
		typed + Cutoff:                        true,
		"keep the plan, keep the" + Cutoff:    false,
		"keep the plan" + Hidden:              false,
		Hidden + "plan, and stop":             true,
		Hidden + "plan, and stop" + Cutoff:    true,
		Hidden + "the plan, and" + Cutoff:     false,
		Hidden + "something else" + Cutoff:    false,
		Hidden + "keep the plan," + Hidden:    false,
		"typed by a person, not by gantline ": false,
	} {
		if got := EndShown(in, typed); got != want {
			t.Errorf("EndShown(%q) = %v, want %v", in, got, want)
		}
	}
	// The row that shows is the text's end, and also its first row.
	if EndShown(Hidden+"again and again"+Cutoff, "again and again, again and again") {
		t.Error("a repeated row was taken for the end")
	}
}
