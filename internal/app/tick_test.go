package app

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/indiejames/indigo/internal/client"
	"github.com/indiejames/indigo/internal/config"
)

// runAll runs a command, unwrapping tea.Batch, and returns every message it
// produces.
func runAll(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		var out []tea.Msg
		for _, c := range batch {
			out = append(out, runAll(c)...)
		}
		return out
	}
	if msg == nil {
		return nil
	}
	return []tea.Msg{msg}
}

func countTicks(msgs []tea.Msg) int {
	n := 0
	for _, m := range msgs {
		if client.IsTick(m) {
			n++
		}
	}
	return n
}

// TestPollHeartbeatDoesNotMultiply is the regression test for a window that
// grew sluggish over days. Every client.Model.Init (each file opened, reloaded
// or restored) used to start a 120ms tick chain that re-armed itself forever,
// and since ticks are not routed by buffer, every chain landed on the active
// tab. After N opens the active tab polled the server, refetched its overlays
// and re-rendered N times per 120ms.
//
// Now the App owns the one heartbeat: a Model neither starts one nor re-arms
// one, and the App re-arms exactly one per tick it receives.
func TestPollHeartbeatDoesNotMultiply(t *testing.T) {
	a := App{
		buffers: []client.Model{
			newReloadTestModel(1, "/tmp/a.go"),
			newReloadTestModel(2, "/tmp/b.go"),
			newReloadTestModel(3, "/tmp/c.go"),
		},
		active: 1,
		width:  80,
		height: 24,
		cfg:    &config.Config{},
	}

	for i, m := range a.buffers {
		if n := countTicks(runAll(m.Init())); n != 0 {
			t.Errorf("buffers[%d].Init() started %d tick chain(s), want 0: each open would add one for good", i, n)
		}
	}

	updated, cmd := a.Update(runAll(client.Tick())[0])
	a = updated.(App)
	if n := countTicks(runAll(cmd)); n != 1 {
		t.Fatalf("one tick into the App re-armed %d tick(s), want exactly 1", n)
	}

	// A Model fed a tick directly must not re-arm one either, or the App's
	// re-arm would double up with it.
	_, cmd = a.buffers[a.active].Update(runAll(client.Tick())[0])
	if n := countTicks(runAll(cmd)); n != 0 {
		t.Errorf("Model re-armed %d tick(s) on its own, want 0", n)
	}
}

// TestPollHeartbeatSurvivesNoBuffers: with no tab to deliver to, the App
// still re-arms, so polling resumes once a file is opened.
func TestPollHeartbeatSurvivesNoBuffers(t *testing.T) {
	a := App{cfg: &config.Config{}}
	_, cmd := a.Update(runAll(client.Tick())[0])
	if n := countTicks(runAll(cmd)); n != 1 {
		t.Fatalf("re-armed %d tick(s) with no buffers, want 1", n)
	}
}
