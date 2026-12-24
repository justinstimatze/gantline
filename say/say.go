// Package say submits a message into a Claude Code pane and confirms it went
// in. It is the checked replacement for typing with raw send-keys.
package say

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/justinstimatze/gantline/journal"
	"github.com/justinstimatze/gantline/screen"
	"github.com/justinstimatze/gantline/tmux"
)

var (
	// ErrNoInputBox means the pane shows no Claude Code input box.
	ErrNoInputBox = errors.New("say: no Claude Code input box on screen")
	// ErrDraft means the input box already holds text, probably a person's
	// unfinished message. Nothing is typed over it.
	ErrDraft = errors.New("say: input box already holds a draft; not typing over it")
	// ErrMultiline means the text has a newline, which would submit early.
	ErrMultiline = errors.New("say: text contains a newline")
	// ErrEcho means the input box did not show the typed text. The box is
	// cleared again before returning, except with ErrDropped.
	ErrEcho = errors.New("say: typed text did not appear in the input box")
	// ErrDropped is ErrEcho with the box still empty: no typed key reached
	// Claude Code. Seen just after a resumed session starts and during an
	// auto-compaction, where the keys were dropped for good. A stalled
	// session (the host just woke from sleep) can instead draw them seconds
	// later and leave them unsent; Options.Late waits for that.
	ErrDropped = fmt.Errorf("%w; none of it reached the box", ErrEcho)
	// ErrCutOff is ErrEcho when the rows on screen match the text but the
	// pane is too short to show its end, so lost keys would go unseen. The
	// box is cleared again before returning.
	ErrCutOff = fmt.Errorf("%w whole: the pane is too short to show the end of it; make the pane taller", ErrEcho)
	// ErrNotSubmitted means the text stayed in the box after every Enter.
	ErrNotSubmitted = errors.New("say: text still in the input box after every Enter")
	// ErrDialog means a recognised dialog (a permission prompt, the folder
	// trust check) is on screen. Typed keys would answer it, so nothing is
	// typed.
	ErrDialog = errors.New("say: a dialog is on screen; not typing into it")
	// ErrBusy means Options.IdleOnly was set and the pane is mid-turn.
	ErrBusy = errors.New("say: pane is busy")
	// ErrBusyTyped is ErrBusy after the text was typed: a turn started
	// before Enter, and the typed text was cleared again.
	ErrBusyTyped = fmt.Errorf("%w: a turn started while typing", ErrBusy)
)

// Options tunes Submit. Zero fields take the defaults.
type Options struct {
	Type     tmux.TypeOptions
	Attempts int           // Enter presses before giving up. Default 6.
	Wait     time.Duration // how long each Enter gets to empty the box. Default 2s.
	Poll     time.Duration // screen poll interval. Default 100ms.

	// Late is how much longer Submit waits for the text when the box still
	// looks empty after Wait, before returning ErrDropped. Default none: the
	// queue has its own handling of late keys.
	Late time.Duration

	// Lock is the pane's journal key. When set, Submit holds the pane's
	// write lock (journal.LockWrites) from its first screen check to its
	// last Enter, waiting up to LockWait (default 60s) for it.
	Lock     string
	LockWait time.Duration
	// Tail, when set, lets a box taller than the pane that Claude Code
	// drew whole (screen.Layout.Overflow) count as showing the text once
	// its last rows match (screen.TailMatches), and Submit sets *Tail. A
	// key dropped further back goes unseen, so the caller must confirm what
	// was submitted another way.
	Tail *bool
	// IdleOnly refuses with ErrBusy when the pane shows a turn running.
	// Without it, text typed into a busy pane is queued by Claude Code.
	IdleOnly bool
	// PasteOver sends text of at least this many bytes as one bracketed
	// paste instead of typing it. Default 800, below the 850-byte burst
	// where Claude Code starts collapsing typed input anyway. Negative
	// never pastes. A slash command is always typed: Claude Code takes a
	// pasted one as prompt text and never runs it.
	PasteOver int
}

func (o Options) withDefaults() Options {
	if o.Attempts <= 0 {
		o.Attempts = 6
	}
	if o.Wait <= 0 {
		o.Wait = 2 * time.Second
	}
	if o.Poll <= 0 {
		o.Poll = 100 * time.Millisecond
	}
	if o.LockWait <= 0 {
		o.LockWait = 60 * time.Second
	}
	if o.PasteOver == 0 {
		o.PasteOver = 800
	}
	return o
}

// Submit types text into pane's input box and presses Enter until the box
// empties, returning how many Enter presses that took.
//
// It refuses if a recognised dialog is on screen or the box already holds a
// draft, and after typing it checks the box shows the text. A busy pane
// accepts the message as queued, which counts as submitted unless
// opt.IdleOnly is set. Text of opt.PasteOver bytes or more, other than a
// slash command, goes in as one bracketed paste; the box then shows "[Pasted text #N]", which counts as
// the echo.
//
// It never presses a key to dismiss a "Heads up" notice: no real capture of
// one exists yet, and the only pattern known ("0: Dismiss") also matches
// ordinary conversation text. A real notice that eats keys makes the echo
// check fail, the box is cleared, and the error says a notice may be up.
func Submit(s tmux.Server, pane, text string, opt Options) (int, error) {
	opt = opt.withDefaults()
	if strings.ContainsAny(text, "\r\n") {
		return 0, ErrMultiline
	}
	if opt.Lock != "" {
		release, err := journal.LockWrites(opt.Lock, opt.LockWait)
		if err != nil {
			return 0, err
		}
		defer release()
	}
	if err := ready(s, pane, opt); err != nil {
		return 0, err
	}

	if opt.PasteOver > 0 && len(text) >= opt.PasteOver && !strings.HasPrefix(text, "/") {
		if err := s.Paste(pane, text); err != nil {
			return 0, err
		}
		if got, ok := waitEcho(s, pane, opt, func(in string) bool {
			return screen.EndShown(in, text) || screen.Pasted(in)
		}); !ok {
			clearBox(s, pane)
			return 0, fmt.Errorf("%w: box shows %q after a paste", echoErr(got, text), clip(got))
		}
		if err := stillIdle(s, pane, opt); err != nil {
			return 0, err
		}
		return pressEnter(s, pane, text, opt)
	}

	// Under host load several chunks can reach Claude Code in one read and
	// collapse into a "[Pasted text #N]" placeholder. Then clear and retype
	// slower: half the chunk, four times the gap, up to three more times.
	typeOpt := opt.Type
	for try := 0; ; try++ {
		if err := s.Type(pane, text, typeOpt); err != nil {
			return 0, err
		}
		got, ok := waitEcho(s, pane, echoOpt(opt, text), func(in string) bool {
			return screen.EndShown(in, text) || screen.Collapsed(in)
		})
		if ok && !screen.Collapsed(got) {
			break
		}
		if !ok && tailShown(s, pane, text, opt) {
			*opt.Tail = true
			break
		}
		if got != "" {
			clearBox(s, pane)
		} // else keys may land just now, and ErrDropped's caller watches for them
		if !ok || try == 3 {
			if c, err := s.Capture(pane); err == nil && screen.HeadsUp(c) {
				return 0, fmt.Errorf("%w: box shows %q (a \"Heads up\" notice may be eating keys; dismiss it by hand)", ErrEcho, clip(got))
			}
			return 0, fmt.Errorf("%w: box shows %q", echoErr(got, text), clip(got))
		}
		typeOpt = slower(typeOpt)
	}
	if err := stillIdle(s, pane, opt); err != nil {
		return 0, err
	}
	return pressEnter(s, pane, text, opt)
}

// ready refuses to type when a dialog is on screen, the pane is busy (with
// opt.IdleOnly), there is no input box, or the box already holds text.
func ready(s tmux.Server, pane string, opt Options) error {
	capture, err := s.Capture(pane)
	if err != nil {
		return err
	}
	if id := screen.Dialog(screen.Cut(capture)); id != "" {
		return fmt.Errorf("%w (%s)", ErrDialog, id)
	}
	if opt.IdleOnly && screen.Busy(capture) {
		return ErrBusy
	}
	draft, found := screen.Input(capture)
	if !found {
		return ErrNoInputBox
	}
	if draft != "" {
		return ErrDraft
	}
	return nil
}

// Stage types text into pane's input box once and never presses Enter: a
// person reads the line and submits it, or edits or clears it. It refuses
// what Submit refuses before typing. It never types twice: if the box
// doesn't show the text afterwards, it clears what it typed (when the box
// shows its own text, or the start of it) and returns ErrEcho, or
// ErrDropped when the box stayed empty.
func Stage(s tmux.Server, pane, text string, opt Options) error {
	opt = opt.withDefaults()
	if strings.ContainsAny(text, "\r\n") {
		return ErrMultiline
	}
	if opt.Lock != "" {
		release, err := journal.LockWrites(opt.Lock, opt.LockWait)
		if err != nil {
			return err
		}
		defer release()
	}
	if err := ready(s, pane, opt); err != nil {
		return err
	}
	if err := s.Type(pane, text, opt.Type); err != nil {
		return err
	}
	got, ok := waitInput(s, pane, echoOpt(opt, text), func(in string) bool { return screen.EndShown(in, text) })
	if ok {
		return nil
	}
	if screen.Collapsed(got) {
		clearBox(s, pane) // the placeholder holds only what was just typed
	} else if got != "" {
		ClearOwn(s, pane, text)
	}
	return fmt.Errorf("%w: box shows %q", echoErr(got, text), clip(got))
}

// stillIdle re-checks, with the text in the box and before Enter, that no
// turn started while it was typed: a background task's notification can
// start one at any moment, and Enter during a turn queues the text, where a
// pasted slash command arrives later as plain prompt text. On a turn it
// clears the box (the text in it is ours, just checked) and returns ErrBusy.
func stillIdle(s tmux.Server, pane string, opt Options) error {
	if !opt.IdleOnly {
		return nil
	}
	c, err := s.Capture(pane)
	if err != nil {
		return err
	}
	if screen.Busy(c) {
		clearBox(s, pane)
		return ErrBusyTyped
	}
	return nil
}

// echoOpt gives typed text 2ms per byte more to show in the box than
// opt.Wait: a 1,000-byte /compact renders key by key, which a loaded host
// or the race detector stretches past a fixed wait. waitInput returns as
// soon as the text shows, so the extra time costs nothing when it does.
func echoOpt(opt Options, text string) Options {
	opt.Wait += time.Duration(len(text)) * 2 * time.Millisecond
	return opt
}

// echoErr is ErrDropped when the box stayed empty, ErrCutOff when what shows
// of it matches text, else ErrEcho.
func echoErr(got, text string) error {
	if got == "" {
		return ErrDropped
	}
	if screen.SameText(got, text) {
		return ErrCutOff
	}
	return ErrEcho
}

// pressEnter presses Enter until the box empties, up to opt.Attempts times.
//
// It presses again only while the box still shows what was put in (the
// typed text, or the paste placeholder): that is a swallowed Enter. If the
// box shows anything else, an Enter did something other than submit (on a
// partial slash command it picks from the autocomplete menu), and another
// press could pick again, so it stops.
func pressEnter(s tmux.Server, pane, text string, opt Options) (int, error) {
	unchanged := func(in string) bool {
		return screen.SameText(in, text) || screen.Pasted(in) || tailShown(s, pane, text, opt)
	}
	for attempt := 1; attempt <= opt.Attempts; attempt++ {
		if err := s.Enter(pane); err != nil {
			return attempt, err
		}
		got, ok := waitInput(s, pane, opt, func(in string) bool { return in == "" })
		if ok {
			return attempt, nil
		}
		// The box was replaced (a confirmation dialog, such as /model's
		// "Switch model?"): the text left the box, so it was submitted.
		if _, in, found, err := look(s, pane); err == nil {
			if !found || in == "" {
				return attempt, nil
			}
			got = in
		}
		if !unchanged(got) {
			return attempt, fmt.Errorf("%w: after Enter the box shows %q; not pressing again", ErrNotSubmitted, clip(got))
		}
	}
	return opt.Attempts, ErrNotSubmitted
}

// waitInput polls the input box until done(text) holds or opt.Wait passes,
// returning the last text seen. A frame without a box doesn't change that:
// it may be half drawn, and "" would say the box is empty.
func waitInput(s tmux.Server, pane string, opt Options, done func(string) bool) (string, bool) {
	var last string
	for deadline := time.Now().Add(opt.Wait); ; {
		if c, err := s.Capture(pane); err == nil {
			if in, found := screen.Input(c); found {
				last = in
				if done(in) {
					return in, true
				}
			}
		}
		if time.Now().After(deadline) {
			return last, false
		}
		time.Sleep(opt.Poll)
	}
}

// look reads the input box, looking again for up to half a second while the
// screen shows none: a capture can land on a half-drawn frame.
func look(s tmux.Server, pane string) (capture, in string, found bool, err error) {
	for try := 0; ; try++ {
		if capture, err = s.Capture(pane); err != nil {
			return "", "", false, err
		}
		if in, found = screen.Input(capture); found || try == 10 {
			return capture, in, found, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitEcho is waitInput, then opt.Late more if the box still looks empty.
func waitEcho(s tmux.Server, pane string, opt Options, done func(string) bool) (string, bool) {
	got, ok := waitInput(s, pane, opt, done)
	if ok || got != "" || opt.Late <= 0 {
		return got, ok
	}
	opt.Wait = opt.Late
	return waitInput(s, pane, opt, done)
}

// ClearOwn empties the input box if it holds exactly text: keys the caller
// typed itself and couldn't submit (a turn started, or Enter was dropped).
// It never touches anything else, which may be a person's draft. It reports
// whether the box is empty afterwards.
func ClearOwn(s tmux.Server, pane, text string) bool {
	c, in, ok, err := look(s, pane)
	if err != nil || !ok || in == "" || !ownText(c, in, text) {
		return false
	}
	clearBox(s, pane)
	_, in, ok, err = look(s, pane)
	return err == nil && ok && in == ""
}

// ownText reports whether the box's text in is what the caller typed, or
// the start of it: a delivery cut off part way leaves the first part, and a
// "!" command whose text was cleared leaves shell mode on (ShellEmpty). A
// partial match needs 8 non-space characters, so a person's short draft is
// never taken for the start of a command.
func ownText(capture, in, text string) bool {
	if screen.SameText(in, text) || screen.TailMatches(capture, text) {
		return true
	}
	if in == screen.ShellEmpty {
		return strings.HasPrefix(text, "!")
	}
	i, t := strings.ReplaceAll(in, " ", ""), strings.ReplaceAll(text, " ", "")
	return len(i) >= 8 && strings.HasPrefix(t, i)
}

// SubmitOwn presses Enter on text the caller typed that reached the box
// late and was never submitted: only if the pane is idle and the box holds
// exactly text, with its end on screen, so it never submits a person's
// draft. ok is false, with nothing pressed, when the box holds anything else.
func SubmitOwn(s tmux.Server, pane, text string, opt Options) (n int, ok bool, err error) {
	opt = opt.withDefaults()
	c, err := s.Capture(pane)
	if err != nil {
		return 0, false, err
	}
	in, found := screen.Input(c)
	if !found || screen.Busy(c) || in == "" || !screen.EndShown(in, text) {
		return 0, false, nil
	}
	n, err = pressEnter(s, pane, text, opt)
	return n, err == nil, err
}

// clearBox empties the input box. C-u clears one wrapped line per press.
func clearBox(s tmux.Server, pane string) {
	for range 60 {
		c, err := s.Capture(pane)
		if err != nil {
			return
		}
		in, found := screen.Input(c)
		if !found {
			// A frame caught half drawn, or a dialog: not known to be
			// empty, and no key is safe to press.
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if in == "" {
			return
		}
		// C-u empties the text but not shell mode; Backspace in the empty
		// box turns shell mode off.
		key := "C-u"
		if in == screen.ShellEmpty {
			key = "BSpace"
		}
		s.Run("send-keys", "-t", pane, key)
		time.Sleep(50 * time.Millisecond)
	}
}

// tailShown reports whether opt allows tail acceptance and the pane shows
// an overflowed box ending in text.
func tailShown(s tmux.Server, pane, text string, opt Options) bool {
	if opt.Tail == nil {
		return false
	}
	c, err := s.Capture(pane)
	return err == nil && screen.TailMatches(c, text)
}

// slower halves the chunk size (floor 32 bytes) and quadruples the gap
// (floor 20ms) after a collapsed paste.
func slower(o tmux.TypeOptions) tmux.TypeOptions {
	chunk, gap := o.ChunkBytes, o.Gap
	if chunk <= 0 {
		chunk = 256
	}
	if gap <= 0 {
		gap = 5 * time.Millisecond
	}
	o.ChunkBytes = max(chunk/2, 32)
	o.Gap = max(gap*4, 20*time.Millisecond)
	return o
}

func clip(s string) string {
	s = strings.NewReplacer(screen.Hidden, "…", screen.Cutoff, "…").Replace(s)
	if len(s) > 80 {
		return s[:40] + "…" + s[len(s)-40:]
	}
	return s
}
