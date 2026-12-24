package say

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justinstimatze/gantline/journal"
	"github.com/justinstimatze/gantline/screen"
	"github.com/justinstimatze/gantline/tmux"
)

// patient is fast with time for a loaded host to draw a long text: a
// half-drawn one is refused in a pane that cuts the box off.
var patient = Options{Wait: 2 * time.Second, Poll: 20 * time.Millisecond}

var fast = Options{Wait: 500 * time.Millisecond, Poll: 20 * time.Millisecond}

// fakePane runs testdata/fake-claude.sh with env in a throwaway tmux server.
func fakePane(t *testing.T, env ...string) (tmux.Server, string) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	script, _ := filepath.Abs("testdata/fake-claude.sh")
	s := tmux.Server{Socket: fmt.Sprintf("gantline-say-%d-%d", os.Getpid(), time.Now().UnixNano())}
	cmd := strings.Join(append(env, "bash", script), " ")
	if _, err := s.Run("new-session", "-d", "-x", "200", "-y", "30", cmd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Run("kill-server") })
	pane := "%0"
	for range 50 {
		if c, _ := s.Capture(pane); strings.Contains(c, "❯") || strings.Contains(c, "↑") { // a scrolled box hides ❯
			return s, pane
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("fake claude never drew its box")
	return s, pane
}

func screenOf(s tmux.Server, pane string) string { c, _ := s.Capture(pane); return c }

func TestSubmit(t *testing.T) {
	s, pane := fakePane(t)
	n, err := Submit(s, pane, "hello; world;", fast)
	if err != nil || n != 1 {
		t.Fatalf("Submit = %d, %v; want 1, nil", n, err)
	}
	if c := screenOf(s, pane); !strings.Contains(c, "SUBMITTED: hello; world;") {
		t.Fatalf("not submitted:\n%s", c)
	}
}

// A short pane: once the text wraps, the bottom of the box is cut off.
func TestSubmitInShortPane(t *testing.T) {
	s, pane := fakePane(t, "FAKE_BOX_ROWS=3", "FAKE_CLIP=5")
	if _, err := s.Run("resize-window", "-t", pane, "-x", "200", "-y", "5"); err != nil {
		t.Fatal(err)
	}
	text := "Open docs/notes/2026-some-long-file-name.md and list each heading in it. Then count the words in it, start to end."
	if n, err := Submit(s, pane, text, patient); err != nil || n != 1 {
		t.Fatalf("Submit = %d, %v; want 1, nil\n%s", n, err, screenOf(s, pane))
	}
	if c := screenOf(s, pane); !strings.Contains(c, "SUBMITTED: Open docs") {
		t.Fatalf("not submitted:\n%s", c)
	}
}

// In a pane that hides the box's last rows, the rows that show are no proof
// that the rest arrived: 90 of the text's 122 characters did here. Nothing
// is submitted, whether or not keys were lost, and the box is left empty.
func TestCutOffTextIsNotSubmitted(t *testing.T) {
	text := "Open docs/notes/some-long-file-name.md and list each heading in it. Then count the words in the file, from start to end ok."
	for _, lost := range []string{"FAKE_MAX=90", "FAKE_MAX=999"} {
		for name, send := range map[string]func(tmux.Server, string) error{
			"Submit": func(s tmux.Server, p string) error { _, err := Submit(s, p, text, patient); return err },
			"Stage":  func(s tmux.Server, p string) error { return Stage(s, p, text, patient) },
		} {
			t.Run(name+" "+lost, func(t *testing.T) {
				t.Parallel()
				s, pane := fakePane(t, "FAKE_BOX_ROWS=3", "FAKE_CLIP=4", lost)
				if _, err := s.Run("resize-window", "-t", pane, "-x", "200", "-y", "4"); err != nil {
					t.Fatal(err)
				}
				if err := send(s, pane); !errors.Is(err, ErrCutOff) {
					t.Errorf("err = %v, want ErrCutOff", err)
				}
				if in, c := settled(s, pane, ""); in != "" || strings.Contains(c, "SUBMITTED") {
					t.Errorf("submitted, or text left in the box:\n%s", c)
				}
			})
		}
	}
}

// halfDrawn puts a tmux stand-in on PATH. The second screen read waits until
// the box shows want, the third outlasts a one-second wait, and the reads
// numbered in half see a frame without the box.
func halfDrawn(t *testing.T, want string, half ...int) {
	t.Helper()
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	dir := t.TempDir()
	script := `#!/usr/bin/env bash
case " $* " in *" capture-pane "*) ;; *) exec "` + tmuxBin + `" "$@" ;; esac
echo x >> "` + dir + `/reads"
n=$(($(wc -l < "` + dir + `/reads")))
if [ "$n" -eq 2 ]; then
	for i in {1..100}; do
		"` + tmuxBin + `" "$@" | grep -q "` + want + `" && break
		sleep 0.05
	done
fi
[ "$n" -eq 3 ] && sleep 1.5
case "` + strings.Trim(fmt.Sprint(half), "[]") + `" in *"$n"*) echo "  fake claude"; exit ;; esac
exec "` + tmuxBin + `" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

var oneSecond = Options{Wait: time.Second, Poll: 20 * time.Millisecond}

// The last look before the wait ends, and the first one of the clearing, can
// each land on a half-drawn frame. The text seen before that still counts as
// typed, and is cleared.
func TestHalfDrawnFrameLeavesNoText(t *testing.T) {
	text := "Open docs/notes/some-long-file-name.md and list each heading in it. Then count the words in the file, from start to end ok."
	for name, send := range map[string]func(tmux.Server, string) error{
		"Submit": func(s tmux.Server, p string) error { _, err := Submit(s, p, text, oneSecond); return err },
		"Stage":  func(s tmux.Server, p string) error { return Stage(s, p, text, oneSecond) },
	} {
		t.Run(name, func(t *testing.T) {
			s, pane := fakePane(t, "FAKE_BOX_ROWS=3", "FAKE_MAX=90")
			halfDrawn(t, "count the words", 3, 4)
			if err := send(s, pane); !errors.Is(err, ErrEcho) || errors.Is(err, ErrDropped) {
				t.Errorf("err = %v, want ErrEcho and not ErrDropped", err)
			}
			if in, c := settled(s, pane, ""); in != "" {
				t.Errorf("text left in the box:\n%s", c)
			}
		})
	}
}

// After an Enter that Claude Code swallowed, a half-drawn frame is no sign
// that a dialog replaced the box and the text went in.
func TestHalfDrawnFrameIsNotSubmitted(t *testing.T) {
	s, pane := fakePane(t, "FAKE_SWALLOW=1")
	halfDrawn(t, "retry me", 4)
	if n, err := Submit(s, pane, "retry me", oneSecond); err != nil || n != 2 {
		t.Errorf("Submit = %d, %v; want 2, nil", n, err)
	}
	if in, c := settled(s, pane, ""); in != "" {
		t.Errorf("text left in the box:\n%s", c)
	}
}

// settled waits up to two seconds for the box to read want, past frames
// still being drawn, and returns what it last read and the screen.
func settled(s tmux.Server, pane, want string) (in, c string) {
	for end := time.Now().Add(2 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		c = screenOf(s, pane)
		in, found := screen.Input(c)
		if found && in == want {
			return in, c
		}
		if time.Now().After(end) {
			if !found {
				in = "no box"
			}
			return in, c
		}
	}
}

// A frame caught half drawn shows no box. That is no sign the box is empty:
// clearing goes on until an empty box shows.
func TestClearGoesOnPastHalfDrawnFrame(t *testing.T) {
	s, pane := fakePane(t, "FAKE_BOX_ROWS=3", "FAKE_MAX=90", "FAKE_HALF=1")
	text := "Open docs/notes/some-long-file-name.md and list each heading in it. Then count the words in the file, from start to end ok."
	if _, err := Submit(s, pane, text, patient); !errors.Is(err, ErrEcho) {
		t.Fatalf("err = %v, want ErrEcho", err)
	}
	time.Sleep(500 * time.Millisecond) // past the last half-drawn frame
	if in, found := screen.Input(screenOf(s, pane)); in != "" || !found {
		t.Errorf("box reads %q, %v; want it empty", in, found)
	}
}

// Keys can reach the box between the last look at it, still empty, and the
// clearing. They must stay: the caller of ErrDropped waits for them there.
// The tmux stand-in makes every screen read after the second one wait until
// the late text shows, which puts it exactly in that gap.
func TestDroppedKeysThatArriveLateAreKept(t *testing.T) {
	s, pane := fakePane(t, "FAKE_LATE_SECS=3")
	tmuxBin, _ := exec.LookPath("tmux")
	dir := t.TempDir()
	script := `#!/usr/bin/env bash
case " $* " in *" capture-pane "*) ;; *) exec "` + tmuxBin + `" "$@" ;; esac
echo x >> "` + dir + `/reads"
n=$(wc -l < "` + dir + `/reads")
if [ "$n" -eq 2 ]; then # outlast the wait, so there is no third look
	"` + tmuxBin + `" "$@"
	sleep 0.3
	exit
fi
if [ "$n" -gt 2 ]; then
	for i in {1..100}; do
		"` + tmuxBin + `" "$@" | grep -q "late text" && break
		sleep 0.05
	done
fi
exec "` + tmuxBin + `" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("PATH")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+path)
	// One read before typing, then one that finds the box empty.
	_, err := Submit(s, pane, "late text", Options{Wait: time.Nanosecond, Poll: 100 * time.Millisecond})
	t.Setenv("PATH", path)
	if !errors.Is(err, ErrDropped) {
		t.Fatalf("err = %v, want ErrDropped", err)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if in, _ := screen.Input(screenOf(s, pane)); in == "late text" {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("the late keys were wiped:\n%s", screenOf(s, pane))
		}
	}
}

func TestSubmitRetriesSwallowedEnter(t *testing.T) {
	s, pane := fakePane(t, "FAKE_SWALLOW=2")
	n, err := Submit(s, pane, "retry me", fast)
	if err != nil || n != 3 {
		t.Fatalf("Submit = %d, %v; want 3, nil", n, err)
	}
}

// A session stalled after the host wakes draws typed keys seconds later.
// Without Late, Submit reports them dropped and they sit in the box unsent.
func TestSubmitWaitsForLateKeys(t *testing.T) {
	s, pane := fakePane(t, "FAKE_LATE_SECS=3")
	o := fast
	o.Late = 10 * time.Second
	n, err := Submit(s, pane, "drawn late", o)
	if err != nil || n != 1 {
		t.Fatalf("Submit = %d, %v; want 1, nil", n, err)
	}
	if c := screenOf(s, pane); !strings.Contains(c, "SUBMITTED: drawn late") {
		t.Fatalf("not submitted:\n%s", c)
	}
}

func TestSubmitGivesUp(t *testing.T) {
	s, pane := fakePane(t, "FAKE_SWALLOW=99")
	o := fast
	o.Attempts = 3
	if _, err := Submit(s, pane, "never goes", o); !errors.Is(err, ErrNotSubmitted) {
		t.Fatalf("err = %v, want ErrNotSubmitted", err)
	}
}

func TestSubmitNeverPressesForHeadsUp(t *testing.T) {
	// A real notice eats keys: the echo check fails, nothing is submitted,
	// and the error points at the notice. No "0" is pressed for it.
	s, pane := fakePane(t, "FAKE_HEADSUP=1")
	_, err := Submit(s, pane, "after notice", fast)
	if !errors.Is(err, ErrEcho) || !strings.Contains(err.Error(), "Heads up") {
		t.Fatalf("err = %v, want ErrEcho naming the notice", err)
	}
	if c := screenOf(s, pane); !strings.Contains(c, "0: Dismiss") || strings.Contains(c, "SUBMITTED") {
		t.Fatalf("notice was dismissed or text submitted:\n%s", c)
	}
}

func TestSubmitIgnoresDismissTextInConversation(t *testing.T) {
	// "0: Dismiss" in ordinary output must not cause a keypress.
	s, pane := fakePane(t, "FAKE_LOG='it printed 0: Dismiss earlier'")
	if _, err := Submit(s, pane, "hello", fast); err != nil {
		t.Fatal(err)
	}
	if c := screenOf(s, pane); !strings.Contains(c, "SUBMITTED: hello") {
		t.Fatalf("not submitted cleanly:\n%s", c)
	}
}

func TestSubmitRefusesDraft(t *testing.T) {
	s, pane := fakePane(t, "FAKE_DRAFT=half-typed")
	if _, err := Submit(s, pane, "mine", fast); !errors.Is(err, ErrDraft) {
		t.Fatalf("err = %v, want ErrDraft", err)
	}
	if c := screenOf(s, pane); !strings.Contains(c, "half-typed") || strings.Contains(c, "mine") {
		t.Fatalf("draft was touched:\n%s", c)
	}
}

func TestSubmitRetypesCollapsedPaste(t *testing.T) {
	s, pane := fakePane(t, "FAKE_COLLAPSE=2")
	text := "a message long enough to collapse"
	if _, err := Submit(s, pane, text, fast); err != nil {
		t.Fatal(err)
	}
	if c := screenOf(s, pane); !strings.Contains(c, "SUBMITTED: "+text) {
		t.Fatalf("not submitted intact:\n%s", c)
	}
}

// Claude Code can collapse a burst that lands partway through typing, so
// the box shows the text typed so far and then the placeholder.
func TestSubmitRetypesCollapseAfterTypedText(t *testing.T) {
	s, pane := fakePane(t, "FAKE_COLLAPSE=2", "FAKE_COLLAPSE_KEEP=1")
	text := "/loop a follow-up long enough to collapse"
	if _, err := Submit(s, pane, text, fast); err != nil {
		t.Fatal(err)
	}
	if c := screenOf(s, pane); !strings.Contains(c, "SUBMITTED: "+text) {
		t.Fatalf("not submitted intact:\n%s", c)
	}
}

func TestSubmitGivesUpOnPersistentCollapse(t *testing.T) {
	s, pane := fakePane(t, "FAKE_COLLAPSE=99")
	if _, err := Submit(s, pane, "a message long enough to collapse", fast); !errors.Is(err, ErrEcho) {
		t.Fatalf("err = %v, want ErrEcho", err)
	}
	if c := screenOf(s, pane); strings.Contains(c, "SUBMITTED") || strings.Contains(c, "[Pasted") {
		t.Fatalf("collapsed text was submitted or left in the box:\n%s", c)
	}
}

func TestSubmitRefusesNewline(t *testing.T) {
	if _, err := Submit(tmux.Server{}, "%0", "a\nb", fast); !errors.Is(err, ErrMultiline) {
		t.Fatalf("err = %v, want ErrMultiline", err)
	}
}

// A dialog on screen: typing would answer it, so nothing is typed.
func TestSubmitRefusesDialog(t *testing.T) {
	s, pane := fakePane(t, "FAKE_DIALOG=1")
	if _, err := Submit(s, pane, "1", fast); !errors.Is(err, ErrDialog) {
		t.Fatalf("Submit over a dialog: err = %v, want ErrDialog", err)
	}
	time.Sleep(100 * time.Millisecond)
	if c := screenOf(s, pane); strings.Contains(c, "DIALOG ANSWERED") {
		t.Fatalf("a key reached the dialog:\n%s", c)
	}
}

func TestSubmitIdleOnly(t *testing.T) {
	s, pane := fakePane(t, "FAKE_BUSY=1")
	o := fast
	o.IdleOnly = true
	if _, err := Submit(s, pane, "later", o); !errors.Is(err, ErrBusy) {
		t.Fatalf("IdleOnly into a busy pane: err = %v, want ErrBusy", err)
	}
	// Without IdleOnly, a busy pane takes the message (Claude Code queues it).
	if _, err := Submit(s, pane, "now", fast); err != nil {
		t.Fatalf("Submit into a busy pane: %v", err)
	}
}

// A turn that starts while the text is in the box (a background task's
// notification) must not get an Enter: Claude Code would queue the text,
// and a pasted slash command would arrive later as plain prompt text.
func TestSubmitStopsWhenTurnStartsMidTyping(t *testing.T) {
	for name, text := range map[string]string{"typed": "/compact keep x", "long": "/compact " + strings.Repeat("k", 900)} {
		s, pane := fakePane(t, "FAKE_BUSY_ON_INPUT=1")
		o := fast
		o.IdleOnly = true
		if _, err := Submit(s, pane, text, o); !errors.Is(err, ErrBusy) {
			t.Fatalf("%s: err = %v, want ErrBusy", name, err)
		}
		c := screenOf(s, pane)
		if strings.Contains(c, "SUBMITTED") || strings.Contains(c, "kkk") || strings.Contains(c, "Pasted text") {
			t.Fatalf("%s: text submitted or left in the box:\n%s", name, c)
		}
	}
}

func TestSubmitPastesLongText(t *testing.T) {
	s, pane := fakePane(t)
	text := "long; " + strings.Repeat("p", 900) + " END"
	n, err := Submit(s, pane, text, fast)
	if err != nil || n != 1 {
		t.Fatalf("Submit = %d, %v", n, err)
	}
	if c := screenOf(s, pane); !strings.Contains(strings.ReplaceAll(c, "\n", ""), "PASTED+SUBMITTED: "+text) {
		t.Fatalf("pasted text not submitted whole:\n%s", c)
	}
}

// A long slash command is typed, never pasted: Claude Code sends a pasted
// /compact to the model as prompt text instead of running it.
func TestSubmitTypesLongSlashCommand(t *testing.T) {
	s, pane := fakePane(t)
	text := "/compact Keep: " + strings.Repeat("k", 900) + " END"
	if _, err := Submit(s, pane, text, fast); err != nil {
		t.Fatal(err)
	}
	c := strings.ReplaceAll(screenOf(s, pane), "\n", "")
	if strings.Contains(c, "PASTED") || !strings.Contains(c, "SUBMITTED: "+text) {
		t.Fatalf("long slash command was pasted or not submitted whole:\n%s", c)
	}
}

// Two writers into one pane: the second waits for the first's lock and
// fails when the wait runs out.
func TestSubmitHoldsPaneLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, pane := fakePane(t)
	release, err := journal.LockWrites("k", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	o := fast
	o.Lock, o.LockWait = "k", 200*time.Millisecond
	if _, err := Submit(s, pane, "blocked", o); !errors.Is(err, journal.ErrLocked) {
		t.Fatalf("Submit with the lock held elsewhere: err = %v, want ErrLocked", err)
	}
	if c := screenOf(s, pane); strings.Contains(c, "blocked") {
		t.Fatalf("typed without the lock:\n%s", c)
	}
	release()
	if _, err := Submit(s, pane, "free", o); err != nil {
		t.Fatalf("Submit after release: %v", err)
	}
}

// An Enter that changes the box instead of submitting it (the slash menu
// completing "/mo") must not be followed by another Enter, which would run
// whatever the menu picked.
func TestSubmitStopsWhenEnterChangesBox(t *testing.T) {
	s, pane := fakePane(t, "FAKE_MENU=1")
	n, err := Submit(s, pane, "/mo", fast)
	if !errors.Is(err, ErrNotSubmitted) || n != 1 {
		t.Fatalf("Submit = %d, %v; want 1 press and ErrNotSubmitted", n, err)
	}
	if c := screenOf(s, pane); strings.Contains(c, "SUBMITTED") {
		t.Fatalf("a second Enter ran the menu's pick:\n%s", c)
	}
}

// An Enter that opens a confirmation dialog submitted the text: the box is
// gone, which is not a failure, and nothing answers the dialog.
func TestSubmitIntoConfirmation(t *testing.T) {
	s, pane := fakePane(t, "FAKE_CONFIRM=1")
	n, err := Submit(s, pane, "/model sonnet", fast)
	if err != nil || n != 1 {
		t.Fatalf("Submit = %d, %v", n, err)
	}
	if c := screenOf(s, pane); !strings.Contains(c, "Switch model?") {
		t.Fatalf("dialog answered or never opened:\n%s", c)
	}
}

// SubmitOwn presses Enter only on the caller's own text: a person's draft,
// even one starting the same way, stays in the box unsent.
func TestSubmitOwnNeverSubmitsSomeoneElsesDraft(t *testing.T) {
	s, pane := fakePane(t, "FAKE_DRAFT=/context-later")
	if _, ok, err := SubmitOwn(s, pane, "/context", Options{}); ok || err != nil || strings.Contains(screenOf(s, pane), "SUBMITTED") {
		t.Fatalf("ok=%v err=%v\n%s", ok, err, screenOf(s, pane))
	}
	s, pane = fakePane(t, "FAKE_DRAFT=/context")
	if _, ok, err := SubmitOwn(s, pane, "/context", Options{}); !ok || err != nil {
		t.Fatalf("its own text: ok=%v err=%v\n%s", ok, err, screenOf(s, pane))
	}
}

// In a short pane a long command scrolls the box and its ❯ row out of
// sight. Submit must still see its own text there and press Enter, and
// ClearOwn must still clear it, one wrapped row per C-u; a person's long
// draft stays untouched.
func TestScrolledBox(t *testing.T) {
	text := "/compact Keep: " + strings.Repeat("the loop id, the branch and the next steps; ", 6) + "END"
	s, pane := fakePane(t, "FAKE_BOX_ROWS=3")
	if _, err := Submit(s, pane, text, fast); err != nil {
		t.Fatalf("Submit into a scrolling box: %v\n%s", err, screenOf(s, pane))
	}
	if c := strings.ReplaceAll(screenOf(s, pane), "\n", ""); !strings.Contains(c, "SUBMITTED: "+text) {
		t.Fatalf("not submitted whole:\n%s", screenOf(s, pane))
	}

	own := strings.Repeat("ownkeys", 30)
	s, pane = fakePane(t, "FAKE_BOX_ROWS=3", "FAKE_DRAFT="+own)
	if !strings.Contains(screenOf(s, pane), "↑") {
		t.Fatalf("fake box didn't scroll:\n%s", screenOf(s, pane))
	}
	if !ClearOwn(s, pane, own) {
		t.Fatalf("ClearOwn left its own scrolled text:\n%s", screenOf(s, pane))
	}

	draft := strings.Repeat("persondraft", 20)
	s, pane = fakePane(t, "FAKE_BOX_ROWS=3", "FAKE_DRAFT="+draft)
	if _, err := Submit(s, pane, text, fast); !errors.Is(err, ErrDraft) {
		t.Fatalf("Submit over a person's scrolled draft = %v; want ErrDraft", err)
	}
	if ClearOwn(s, pane, own) {
		t.Fatal("ClearOwn cleared a person's draft")
	}
	if c := screenOf(s, pane); !strings.Contains(c, "↑") || !strings.Contains(c, "persondraft") {
		t.Fatalf("a person's draft was changed:\n%s", c)
	}
}

func TestOwnText(t *testing.T) {
	cmd := "! bash /a/very/long/scratchpad/path/install-fix.sh"
	cases := []struct {
		name, in, text string
		want           bool
	}{
		{"whole command", "!bash /a/very/long/scratchpad/path/install-fix.sh", cmd, true},
		{"shell mode left after C-u", screen.ShellEmpty, cmd, true},
		{"shell mode, not our command", screen.ShellEmpty, "/compact", false},
		{"cut-off delivery", "!bash /a/very/lo", cmd, true},
		{"short draft that happens to match", "!bash", cmd, false},
		{"a person's draft", "fix the login page", cmd, false},
	}
	for _, c := range cases {
		if got := ownText("", c.in, c.text); got != c.want {
			t.Errorf("%s: ownText(%q) = %v, want %v", c.name, c.in, got, c.want)
		}
	}
}
