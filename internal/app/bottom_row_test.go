package app

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/indiejames/indigo/internal/config"
)

// TestStatusBarIsNotTheTerminalsLastRow checks that indigo leaves the
// terminal's last row empty, below the status bar, as Helix does with its
// message line. Some terminals (Ghostty's window-padding-color = extend, and
// Rex) paint the padding under the grid in the last row's colours, so with
// the status bar on the last row that padding turned status-bar blue.
func TestStatusBarIsNotTheTerminalsLastRow(t *testing.T) {
	a := cursorTestApp(t, 1, &config.Config{})
	updated, _ := a.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	a = updated.(App)

	rows := strings.Split(a.View().Content, "\n")
	if len(rows) != 24 {
		t.Fatalf("frame has %d rows, want 24 (the terminal's height)", len(rows))
	}
	if last := rows[len(rows)-1]; last != "" {
		t.Errorf("last row = %q, want it empty and unstyled", last)
	}
	if bar := ansi.Strip(rows[len(rows)-2]); !strings.Contains(bar, "NORMAL") {
		t.Errorf("row above the empty one = %q, want the status bar", bar)
	}

	// The buffer gets the rows above the empty one, so the frame it draws
	// still fits.
	if got := len(strings.Split(a.buffers[0].View().Content, "\n")); got != 23 {
		t.Errorf("buffer view has %d rows, want 23", got)
	}
}

// TestOneRowTerminalReservesNothing guards frameHeight's floor: a terminal
// with a single row has none to spare.
func TestOneRowTerminalReservesNothing(t *testing.T) {
	if h, blank := frameHeight(1); h != 1 || blank != 0 {
		t.Errorf("frameHeight(1) = (%d, %d), want (1, 0)", h, blank)
	}
}
