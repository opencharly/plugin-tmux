package tmux

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/vt"
	sdk "github.com/opencharly/sdk"
	"github.com/opencharly/spec/shellquote"
	"github.com/opencharly/spec/spec"
)

// drainFixture starts a run-shaped tmux session whose pane runs program under the exit-drain
// wrapper, the way launchEntrypoint does, with hooks that announce the hold and the pane's death
// as tmux wait-for events. Every wait in these tests is such an event, bounded by a context so a
// regression fails instead of hanging.
func drainFixture(t *testing.T, socket, program string) (tmux func(...string) string, wait func(string)) {
	t.Helper()
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux unavailable")
	}
	tmux = func(args ...string) string {
		t.Helper()
		out, err := exec.Command(tmuxBin, append([]string{"-L", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %s: %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	wait = func(channel string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, tmuxBin, "-L", socket, "wait-for", channel).CombinedOutput(); err != nil {
			t.Fatalf("waiting for tmux event %q: %s: %v", channel, out, err)
		}
	}
	t.Cleanup(func() { _ = exec.Command(tmuxBin, "-L", socket, "kill-server").Run() })
	tmux("-f", "/dev/null", "set-option", "-g", "remain-on-exit", "on", ";", "new-session", "-d", "-s", "run", "-x", "80", "-y", "24")
	tmux("set-hook", "-g", "pane-died", "wait-for -S pane-died")
	tmux("set-hook", "-g", "after-set-option", "wait-for -S option-set")
	d := newExitDrain(socket)
	tmux("respawn-pane", "-k", "-t", tmuxPane, d.wrap(tmuxBin, socket, "sh -c "+shellquote.ShellQuote(program)))
	return tmux, wait
}

func reattachedChannel(ctx context.Context, socket string) (*tmuxChannel, *testChannel) {
	stream := &testChannel{ctx: ctx, notify: make(chan struct{}, 1)}
	return &tmuxChannel{
		profile: spec.TerminalProfile{Cols: 80, Rows: 24, Transcript: "raw"},
		socket:  socket,
		sender:  &channelSender{stream: stream, request: "0198f140-6b7a-7b90-8a10-506070809000", next: 1, replay: sdk.NewReplayBuffer(64, 1<<20)},
		screen:  vt.NewSafeEmulator(80, 24),
	}, stream
}

// A program that exits while no controller is attached leaves its wrapper blocked at the drain,
// and its sentinel is never seen again. A controller that attaches later must release the held
// pane, or the run can never end: before the fix, a reattached `run` waited forever on a pane
// held in tmux wait-for (plugin-tmux#12).
func TestReattachReleasesAPaneHeldAtTheExitDrain(t *testing.T) {
	socket := "charly-drain-held-test"
	tmux, wait := drainFixture(t, socket, "echo DETACHED-OUT; exit 5")
	wait("option-set") // the wrapper recorded the hold: the program is gone, the pane is held
	if dead := tmux("display-message", "-p", "-t", tmuxPane, "#{pane_dead}"); dead != "0" {
		t.Fatalf("pane_dead=%s before any controller attached; the wrapper must hold the pane", dead)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	channel, stream := reattachedChannel(ctx, socket)
	defer channel.screen.Close() //nolint:errcheck
	if _, err := channel.start(stream); err != nil {
		t.Fatal(err)
	}
	wait("pane-died")
	if status := tmux("display-message", "-p", "-t", tmuxPane, "#{pane_dead_status}"); status != "5" {
		t.Fatalf("pane_dead_status = %s, want the program's status 5", status)
	}
	cancel()
	_ = channel.control.Wait()
}

// A program that exits while a reattached controller (an input, a key, a run) is attached sends
// its sentinel to that controller. The controller must own the drain: strip the sentinel from the
// transcript and release the pane. Before the fix only the launching controller owned it, so the
// sentinel leaked into the transcript as output and the pane stayed held (plugin-tmux#12).
func TestReattachedControllerOwnsTheExitDrain(t *testing.T) {
	socket := "charly-drain-owned-test"
	tmux, wait := drainFixture(t, socket, "tmux -L "+socket+" wait-for program-go; echo KEY-OUT; exit 4")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	channel, stream := reattachedChannel(ctx, socket)
	defer channel.screen.Close() //nolint:errcheck
	if _, err := channel.start(stream); err != nil {
		t.Fatal(err)
	}
	controlDone := make(chan error, 1)
	go func() { controlDone <- channel.readControl() }()
	tmux("wait-for", "-S", "program-go")
	wait("pane-died")
	if status := tmux("display-message", "-p", "-t", tmuxPane, "#{pane_dead_status}"); status != "4" {
		t.Fatalf("pane_dead_status = %s, want the program's status 4", status)
	}
	cancel()
	<-controlDone

	stream.mu.Lock()
	defer stream.mu.Unlock()
	var raw []byte
	for _, frame := range stream.frames {
		if frame.GetKind() == sdk.ChannelTerminal {
			raw = append(raw, frame.GetData()...)
		}
	}
	if !bytes.Contains(raw, []byte("KEY-OUT")) {
		t.Fatalf("the program's output is missing from the transcript: %q", raw)
	}
	if bytes.Contains(raw, []byte("7777;charly-exit-drain")) {
		t.Fatalf("the exit-drain sentinel leaked into the transcript: %q", raw)
	}
}
