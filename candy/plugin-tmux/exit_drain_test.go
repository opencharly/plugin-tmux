package tmux

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/opencharly/spec/shellquote"
)

func TestExitDrainFilterStripsSentinelSplitAtEveryOffset(t *testing.T) {
	d := newExitDrain("charly-filter")
	stream := "before\n" + string(d.sentinel)
	for split := 0; split <= len(stream); split++ {
		d := newExitDrain("charly-filter")
		first, seenFirst := d.filter([]byte(stream[:split]))
		second, seenSecond := d.filter([]byte(stream[split:]))
		got := string(first) + string(second) + string(d.flush())
		if got != "before\n" {
			t.Fatalf("split %d: transcript %q, want the sentinel stripped", split, got)
		}
		if seenFirst == seenSecond {
			t.Fatalf("split %d: sentinel seen first=%v second=%v, want exactly once", split, seenFirst, seenSecond)
		}
	}
}

func TestExitDrainFilterFlushesAnUnfinishedPrefix(t *testing.T) {
	d := newExitDrain("charly-filter")
	partial := string(d.sentinel[:5])
	out, seen := d.filter([]byte("tail" + partial))
	if seen || string(out) != "tail" {
		t.Fatalf("filter = %q seen=%v, want the possible prefix withheld", out, seen)
	}
	if got := string(d.flush()); got != partial {
		t.Fatalf("flush = %q, want the withheld prefix %q", got, partial)
	}
}

// TestExitDrainHoldsThePaneUntilReleased proves the wrapper keeps the pty open
// after the program exits and, once released, ends with the program's status.
// Every wait is a tmux wait-for event, never a timed poll.
func TestExitDrainHoldsThePaneUntilReleased(t *testing.T) {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux unavailable")
	}
	socket := "charly-exit-drain-test"
	tmux := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(tmuxBin, append([]string{"-L", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %s: %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { _ = exec.Command(tmuxBin, "-L", socket, "kill-server").Run() })
	tmux("-f", "/dev/null", "set-option", "-g", "remain-on-exit", "on", ";", "new-session", "-d", "-s", "run")
	tmux("set-hook", "-g", "pane-died", "wait-for -S pane-died")
	d := newExitDrain(socket)
	program := "tmux -L " + socket + " wait-for -S program-exiting; exit 7"
	tmux("respawn-pane", "-k", "-t", tmuxPane, d.wrap(tmuxBin, socket, "sh -c "+shellquote.ShellQuote(program)))
	tmux("wait-for", "program-exiting")
	if dead := tmux("display-message", "-p", "-t", tmuxPane, "#{pane_dead}"); dead != "0" {
		t.Fatalf("pane died with the program (pane_dead=%s); the wrapper must hold it open", dead)
	}
	tmux("wait-for", "-S", d.token)
	tmux("wait-for", "pane-died")
	if status := tmux("display-message", "-p", "-t", tmuxPane, "#{pane_dead_status}"); status != "7" {
		t.Fatalf("pane_dead_status = %s, want the program's status 7", status)
	}
}
