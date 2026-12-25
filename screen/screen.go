// Package screen reads Claude Code's terminal UI from captured pane text.
//
// Every pattern here was read off a real Claude Code 2.1.332 screen (the
// local corpus under ~/.local/state/gantline/corpus) or taken from an
// earlier pane-messaging script written against live panes.
package screen

import "strings"

// promptMarker starts the input-box line. Claude Code draws it as "❯"
// followed by U+00A0, not an ordinary space.
const promptMarker = "❯"

// shellMarker starts the input-box line in shell mode, which a "!" typed
// into an empty box turns on: Claude Code 2.1.336 draws "!" plus U+00A0 in
// place of "❯" and does not show the typed "!" as text. C-u then empties
// the text but leaves shell mode on (the box reads `! Try "…"`), and one
// Backspace in the empty box turns it off. Input reports shell mode by
// putting "!" back in front of the text, so a typed "! cmd" reads back as
// itself.
const shellMarker = "!"

// ShellEmpty is what Input returns for an empty box in shell mode.
const ShellEmpty = shellMarker

// promptPrefix cuts the input-box marker off a line, in either mode. NBSP
// after the marker has already become a space in Cut's lines, but not in
// Plain's input, so both are accepted.
func promptPrefix(line string) (rest string, shell, ok bool) {
	if rest, ok := strings.CutPrefix(line, promptMarker); ok {
		return rest, false, true
	}
	for _, sep := range []string{" ", " "} {
		if rest, ok := strings.CutPrefix(line, shellMarker+sep); ok {
			return rest, true, true
		}
	}
	if line == shellMarker {
		return "", true, true
	}
	return "", false, false
}

// Placeholders Claude Code shows in an empty input box.
var placeholders = []string{
	`Try "`, // e.g. Try "refactor <filepath>"
	"Press ↑ to edit queued messages",
	"Press up to edit queued messages",
}

// Input returns the text in the input box, joining lines the box wrapped,
// and whether an input box was found at all. An empty box, or one showing
// only a placeholder, returns "".
//
// The box is found by its landmarks (Cut): a ❯ line with a rule directly
// above and one below. A ❯ line in the conversation, such as the echo of
// the last prompt above a permission dialog, is not the box.
func Input(capture string) (text string, found bool) {
	l := Cut(capture)
	lines, _, _ := l.Region("box")
	if len(lines) == 0 {
		return "", false
	}
	// A scrolled box's first row has no marker (the ❯ row is off screen):
	// keep it whole.
	rest, shell, ok := promptPrefix(lines[0])
	if !ok {
		rest = lines[0]
	}
	parts := []string{trim(rest)}
	for _, l := range lines[1:] {
		parts = append(parts, trim(l))
	}
	text = strings.Join(parts, "")
	for _, p := range placeholders {
		if strings.HasPrefix(text, p) {
			if l.Clipped {
				return "", false
			}
			if shell {
				return ShellEmpty, true
			}
			return "", true
		}
	}
	if l.Clipped && text == "" {
		return "", false // rows below may hold text: not known to be empty
	}
	if shell {
		text = shellMarker + text
	}
	if l.HiddenAbove {
		text = Hidden + text
	}
	if l.HiddenBelow {
		text += Hidden
	}
	if l.Clipped {
		text += Cutoff
	}
	return text, true
}

// Hidden stands, in Input's text, for rows of a scrolled box that are off
// screen. It can't be typed or drawn, so text holding it is never mistaken
// for anything a person wrote; SameText matches the rows around it.
const Hidden = "\x00"

// Cutoff ends Input's text for a box the bottom of the pane cuts off
// (Layout.Clipped). Unlike Hidden it doesn't say rows are missing: the text
// may be whole with only the rule under it off screen.
const Cutoff = "\x01"

// Shown is Input's text without the Hidden and Cutoff marks, for display.
func Shown(input string) string {
	return strings.NewReplacer(Hidden, "", Cutoff, "").Replace(input)
}

// Busy reports whether Claude Code shows it is working: while a turn, a
// compaction or the prompt hooks run, the mode line at the bottom carries an
// "esc to interrupt" segment. It is not always the last segment: with a
// background shell the line reads "… · esc to interrupt · ↓ to manage".
// Only the last few non-blank lines are checked, so the phrase in
// conversation text above the input box doesn't count. Verified against
// real 2.1.332 busy and idle captures (the "busy" fingerprint).
func Busy(capture string) bool {
	// With an input box, read its footer: a list of background agents can
	// sit below the mode line, pushing it out of the last few lines.
	// The in-progress spinner above the box ("✢ Catapulting… (1m 56s)")
	// counts on its own: a narrow pane can cut the mode line before the
	// segment ("⏵⏵ bypass permissions on · 4 backgr…").
	// Every footer row is read, not only the mode line: a notice can sit
	// where the mode line was, and a busy pane read as idle gets typed into.
	if l := Cut(capture); !l.Box.Empty() {
		if l.Spinner >= 0 {
			return true
		}
		for _, line := range l.Lines[l.Footer.Start:l.Footer.End] {
			if hasSegment(strings.TrimSpace(line), "esc to interrupt") {
				return true
			}
		}
		return false
	}
	lines := strings.Split(strings.TrimRight(capture, "\n "), "\n")
	seen := 0
	for i := len(lines) - 1; i >= 0 && seen < 3; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		seen++
		if hasSegment(l, "esc to interrupt") {
			return true
		}
	}
	return false
}

// Pasted reports whether input is Claude Code's collapsed-paste placeholder,
// e.g. "[Pasted text #3]" or "[Pasted text #3 +12 lines]". Claude Code shows
// it when one read from the terminal brings in a long burst, which under host
// load can happen even with chunked typing.
func Pasted(input string) bool {
	return strings.HasPrefix(input, "[Pasted text #")
}

// Collapsed reports whether input holds a collapsed-paste placeholder
// anywhere: a burst that lands partway through typing keeps the text typed
// before it, as in "/loop Work on…[Pasted text #2]".
func Collapsed(input string) bool {
	return strings.Contains(input, "[Pasted text #")
}

// SameText reports whether input (read back from the box) matches typed,
// ignoring spaces: a space that falls on a line wrap is not drawn. When
// the box scrolled (input holds Hidden), the rows it shows must be the
// matching part of typed: its end when rows above are hidden, its start
// when rows below are, somewhere inside when both are. A box cut off by the
// bottom of the pane (Cutoff) may also show all of typed.
func SameText(input, typed string) bool {
	in, t := strings.ReplaceAll(input, " ", ""), strings.ReplaceAll(typed, " ", "")
	in, cut := strings.CutSuffix(in, Cutoff)
	above, below := strings.HasPrefix(in, Hidden), strings.HasSuffix(in, Hidden)
	in = strings.Trim(in, Hidden)
	switch {
	case !above && !below && !cut:
		return in == t
	case in == "":
		return false
	case cut && above:
		return strings.Contains(t, in)
	case cut:
		return strings.HasPrefix(t, in)
	case above && below:
		return strings.Contains(t, in) && in != t
	case above:
		return strings.HasSuffix(t, in) && in != t
	default:
		return strings.HasPrefix(t, in) && in != t
	}
}

// EndShown reports whether input matches typed (SameText) and shows typed's
// end. SameText alone also accepts a box whose last rows are off screen,
// which is enough to recognise text but not to know that all of it arrived.
// In a box cut off by the bottom of the pane, rows that are also found
// earlier in typed don't count as its end.
func EndShown(input, typed string) bool {
	if !SameText(input, typed) {
		return false
	}
	in, t := strings.ReplaceAll(input, " ", ""), strings.ReplaceAll(typed, " ", "")
	in, cut := strings.CutSuffix(in, Cutoff)
	in, above := strings.CutPrefix(in, Hidden)
	switch {
	case strings.HasSuffix(in, Hidden):
		return false
	case !cut:
		return true
	case !above:
		return in == t
	}
	return strings.HasSuffix(t, in) && strings.Index(t, in) == len(t)-len(in)
}

// TailMatches reports whether an overflowed box (Layout.Overflow) ends
// with the end of typed. Claude Code redraws the rows at the cursor on
// every key, but rows further up can keep stale lines from earlier
// redraws, so only the last two non-blank rows are compared, and they must
// hold at least 24 non-space characters. A key dropped further back is not
// seen here; the caller checks the result afterwards.
func TailMatches(capture, typed string) bool {
	l := Cut(capture)
	if !l.Overflow {
		return false
	}
	var rows []string
	for i := l.Box.End - 1; i >= l.Box.Start && len(rows) < 2; i-- {
		if t := strings.TrimSpace(l.Lines[i]); t != "" {
			rows = append([]string{t}, rows...)
		}
	}
	tail := strings.ReplaceAll(strings.Join(rows, ""), " ", "")
	return len(tail) >= 24 && strings.HasSuffix(strings.ReplaceAll(typed, " ", ""), tail)
}

// HeadsUp reports whether "0: Dismiss" appears anywhere on screen, the
// pattern an earlier pane-messaging script used for a "Heads up" notice. UNVERIFIED: no
// real capture of the notice exists, and the text also matches ordinary
// conversation output. Use it only for messages, never to drive a keypress.
func HeadsUp(capture string) bool {
	return strings.Contains(capture, "0: Dismiss")
}

func trim(s string) string {
	return strings.TrimRight(strings.TrimLeft(s, "  "), "  ")
}
