package tmux

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/opencharly/spec/shellquote"
)

// exitDrain closes the gap between a pane's last write and its death.
//
// tmux frees every output block still queued for a control client once the
// pane's pty is closed (control.c control_write_pending: `wp->fd == -1` drops
// the pane's pending blocks). A process that writes a burst and exits at once
// therefore loses whatever tmux had read but not yet written to the control
// client — no barrier issued AFTER the pane died can recover it, because the
// bytes are already gone.
//
// The entrypoint therefore runs under a wrapper that keeps the pty open: when
// the program exits, the wrapper writes an in-band sentinel (an OSC sequence
// unique to this channel) and blocks on a tmux wait-for channel. Output on one
// pty is delivered in order, so the sentinel's arrival proves every byte the
// program wrote has reached the plugin. The plugin strips the sentinel from the
// stream and signals the wait-for channel; only then does the wrapper exit with
// the program's status, and the pane dies with nothing left queued.
//
// The drain belongs to the run, not to the controller that launched it: a
// detached launch ends as soon as the run is running, so the sentinel usually
// reaches a later controller (an input, a key, a run or an attach). Every
// controller of the run therefore owns the drain (the token derives from the
// socket alone). A sentinel written while no controller is attached is never
// seen again, so the wrapper also records the hold in the pane's
// heldDrainOption before it blocks, and a controller that attaches later
// releases a held pane: by then everything the program wrote is in the pane's
// history, which the attaching controller reconciles.
type exitDrain struct {
	token    string
	sentinel []byte
	carry    []byte
	released bool
}

// heldDrainOption is the pane option the wrapper sets once its sentinel is out
// and it blocks at the drain.
const heldDrainOption = "@charly-drain"

func newExitDrain(socket string) *exitDrain {
	token := "charly-exit-drain-" + socket
	return &exitDrain{token: token, sentinel: []byte("\x1b]7777;" + token + "\x07")}
}

// wrap returns the respawn-pane command that runs entry (already shell-quoted)
// and holds the pty open until the plugin has received every byte it wrote.
// The wrapper traps INT and QUIT so an interrupt reaches the program (a trapped
// signal resets to its default in the child) without ending the hold early.
func (d *exitDrain) wrap(tmuxBin, socket, entry string) string {
	script := `trap : INT QUIT; "$@"; s=$?; printf '\033]7777;%s\007' ` + shellquote.ShellQuote(d.token) +
		`; ` + shellquote.ShellQuote(tmuxBin) + ` -L ` + shellquote.ShellQuote(socket) + ` set-option -p -t "$TMUX_PANE" ` + heldDrainOption + ` held` +
		`; ` + shellquote.ShellQuote(tmuxBin) + ` -L ` + shellquote.ShellQuote(socket) + ` wait-for ` + shellquote.ShellQuote(d.token) +
		`; exit "$s"`
	return "exec sh -c " + shellquote.ShellQuote(script) + " charly-entrypoint " + entry
}

// filter removes the sentinel from one decoded output chunk. A suffix that
// could be the start of the sentinel is withheld until the next chunk decides
// it, so a sentinel split across two %output lines is still recognised and
// never leaks to the transcript.
func (d *exitDrain) filter(data []byte) ([]byte, bool) {
	buf := append(d.carry, data...)
	d.carry = nil
	seen := false
	if i := bytes.Index(buf, d.sentinel); i >= 0 {
		seen = true
		buf = append(buf[:i:i], buf[i+len(d.sentinel):]...)
	}
	for keep := min(len(d.sentinel)-1, len(buf)); keep > 0; keep-- {
		if bytes.HasPrefix(d.sentinel, buf[len(buf)-keep:]) {
			d.carry = append([]byte(nil), buf[len(buf)-keep:]...)
			buf = buf[:len(buf)-keep]
			break
		}
	}
	return buf, seen
}

// flush returns bytes withheld as a possible sentinel prefix that the stream
// ended without completing.
func (d *exitDrain) flush() []byte {
	out := d.carry
	d.carry = nil
	return out
}

func (c *tmuxChannel) releaseExitDrain() error {
	if c.drain.released {
		return nil
	}
	c.drain.released = true
	fmt.Fprintf(os.Stderr, "plugin-tmux: socket %s received the exit drain sentinel; releasing the pane\n", c.socket)
	if _, err := io.WriteString(c.controlIn, "wait-for -S "+c.drain.token+"\n"); err != nil {
		return fmt.Errorf("plugin-tmux: release exit drain hold: %w", err)
	}
	return nil
}

// releaseHeldDrain releases a pane whose program already exited and whose
// wrapper is blocked at the drain. Its sentinel went out while no controller
// was attached, so no controller will ever see it.
func (c *tmuxChannel) releaseHeldDrain() error {
	out, err := exec.Command("tmux", "-L", c.socket, "display-message", "-p", "-t", tmuxPane, "#{"+heldDrainOption+"}").Output()
	if err != nil {
		return fmt.Errorf("plugin-tmux: read the exit drain hold of socket %s: %w", c.socket, err)
	}
	if strings.TrimSpace(string(out)) != "held" {
		return nil
	}
	fmt.Fprintf(os.Stderr, "plugin-tmux: socket %s pane is held at the exit drain; releasing it\n", c.socket)
	c.drain.released = true
	return runTmux(c.socket, "wait-for", "-S", c.drain.token)
}
