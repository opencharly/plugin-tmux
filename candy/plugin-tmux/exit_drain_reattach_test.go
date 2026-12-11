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

// runFixture starts an empty run-shaped tmux session with hooks that announce a set option and
// the pane's death as tmux wait-for events. Every wait in these tests is such an event, bounded
// by a context so a regression fails instead of hanging.
func runFixture(t *testing.T, socket string) (tmux func(...string) string, wait func(string)) {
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
	return tmux, wait
}

// drainFixture runs program in the fixture's pane under the exit-drain wrapper, the way
// launchEntrypoint does.
func drainFixture(t *testing.T, socket, program string) (tmux func(...string) string, wait func(string)) {
	t.Helper()
	tmux, wait = runFixture(t, socket)
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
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
	controlDone := make(chan error, 1)
	go func() { controlDone <- channel.readControl() }()
	wait("pane-died")
	if status := tmux("display-message", "-p", "-t", tmuxPane, "#{pane_dead_status}"); status != "5" {
		t.Fatalf("pane_dead_status = %s, want the program's status 5", status)
	}
	cancel()
	<-controlDone
}

// The wrapper marks the hold after its sentinel is out, so a controller can attach between the
// two: it never sees the sentinel and the option is not set yet. It must still release the pane
// once the hold is marked.
func TestControllerAttachedBeforeTheHoldIsMarkedReleasesThePane(t *testing.T) {
	socket := "charly-drain-late-mark-test"
	tmux, wait := runFixture(t, socket)
	// The wrapper's tail, stopped between its (already unseen) sentinel and its mark.
	d := newExitDrain(socket)
	client := "tmux -L " + socket
	tmux("respawn-pane", "-k", "-t", tmuxPane, client+" wait-for mark; "+
		client+" set-option -p -t \"$TMUX_PANE\" "+heldDrainOption+" held; "+
		client+" wait-for "+d.token+"; exit 6")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	channel, stream := reattachedChannel(ctx, socket)
	defer channel.screen.Close() //nolint:errcheck
	if _, err := channel.start(stream); err != nil {
		t.Fatal(err)
	}
	controlDone := make(chan error, 1)
	go func() { controlDone <- channel.readControl() }()
	tmux("wait-for", "-S", "mark")
	wait("pane-died")
	if status := tmux("display-message", "-p", "-t", tmuxPane, "#{pane_dead_status}"); status != "6" {
		t.Fatalf("pane_dead_status = %s, want the program's status 6", status)
	}
	cancel()
	<-controlDone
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

// releaseOrder records, at each transcript frame, whether the release was already written.
type releaseOrder struct {
	written         bytes.Buffer
	stream          *testChannel
	framesAtRelease int
}

func (r *releaseOrder) Write(p []byte) (int, error) {
	r.stream.mu.Lock()
	r.framesAtRelease = len(r.stream.frames)
	r.stream.mu.Unlock()
	return r.written.Write(p)
}

func (r *releaseOrder) Close() error { return nil }

// The release ends the pane, and the controller may be torn down as soon as it dies, so the
// output that arrived with the sentinel is forwarded before the release is written.
func TestSentinelOutputIsForwardedBeforeTheRelease(t *testing.T) {
	channel, stream := reattachedChannel(context.Background(), "charly-drain-order-test")
	defer channel.screen.Close() //nolint:errcheck
	release := &releaseOrder{stream: stream}
	channel.controlIn = release
	channel.drain = newExitDrain(channel.socket)
	if _, err := channel.handleControlOutput("%output %0 LAST\\033]7777;" + channel.drain.token + "\\007"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(release.written.String(), "wait-for -S "+channel.drain.token) {
		t.Fatalf("no release written: %q", release.written.String())
	}
	if release.framesAtRelease != 1 {
		t.Fatalf("%d transcript frames sent before the release, want 1", release.framesAtRelease)
	}
}
