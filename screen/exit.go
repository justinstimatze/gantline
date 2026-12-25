package screen

import "strings"

// exitTitle heads the dialog /exit opens when background work is running.
const exitTitle = "Background work is running"

// ExitTasks reads the dialog /exit opens over background work and returns
// each task it says will stop, as "shell · Sleep 900 seconds". ok is false
// unless the whole list could be read and Enter would exit: the cursor is
// on "1. Exit and stop tasks". A short pane folds tasks into "… +1 item"
// (2.1.358, 56x16), and a list with a row like that is never ok.
func ExitTasks(l Layout) (tasks []string, ok bool) {
	lines, _, _ := l.Region("dialog")
	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) != exitTitle {
		i++
	}
	// "The following will stop when you exit:" wraps in a narrow pane.
	for i < len(lines) && !strings.HasSuffix(lines[i], "exit:") {
		i++
	}
	if i >= len(lines) {
		return nil, false
	}
	indent := func(s string) int { return len(s) - len(strings.TrimLeft(s, " ")) }
	base := -1
	for i++; i < len(lines); i++ {
		line := lines[i]
		text := strings.TrimSpace(line)
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, "…") {
			return nil, false // folded, at whatever indent
		}
		// The options start at the tasks' own indent. A deeper row that
		// looks like one is a wrapped description, with tasks after it.
		if opts := Options(lines[i : i+1]); len(opts) == 1 && (base < 0 || indent(line) <= base) {
			return tasks, len(tasks) > 0 && opts[0].N == 1 && opts[0].Selected && strings.HasPrefix(opts[0].Label, "Exit")
		}
		if base < 0 {
			base = indent(line)
		}
		switch kind, _, sep := strings.Cut(text, " · "); {
		case indent(line) > base && len(tasks) > 0:
			tasks[len(tasks)-1] += " " + text // a wrapped description
		case indent(line) == base && sep && !strings.Contains(kind, " "):
			tasks = append(tasks, text)
		default:
			return nil, false
		}
	}
	return nil, false
}
