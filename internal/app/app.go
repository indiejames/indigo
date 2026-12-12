package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"golang.org/x/term"

	"github.com/indiejames/indigo/internal/client"
	"github.com/indiejames/indigo/internal/config"
	"github.com/indiejames/indigo/internal/debuglog"
	"github.com/indiejames/indigo/internal/hangdetect"
	"github.com/indiejames/indigo/internal/staleprompt"
)

func appLog(format string, args ...any) {
	debuglog.Write("app", format, args...)
}

// appQuitMsg is returned by the cleanup cmd to trigger program exit.
type appQuitMsg struct{}

// openFileMsg asks the App to open a file by absolute path.
type openFileMsg struct{ absPath string }

// switchBufferMsg asks the App to switch to an already-open buffer by index,
// optionally scrolling to a 0-based line number (-1 = don't scroll).
// col >= 0 and matchLen > 0 trigger AtMatch; col >= 0 and matchLen == 0 trigger AtPos.
type switchBufferMsg struct {
	idx      int
	line     int
	col      int
	matchLen int
}

// jumpEntry records a single position in the edit jump list.
type jumpEntry struct {
	filePath         string
	line             int
	col              int
	undoDepth        int  // undo stack depth when this entry was created
	active           bool // false when the entry's line has been deleted
	deactivatedDepth int  // undoDepth of the delete that deactivated this entry
}

// App is the top-level Bubble Tea model. It owns a list of editor buffers,
// routes messages to the active one, manages the file picker, and handles
// multi-buffer commands (:qa, :qa!, :wqa, ]b, [b).
// configTickMsg is sent every 2 s by the config file watcher.
type configTickMsg struct {
	newMod time.Time      // zero = file unchanged or error
	cfg    *config.Config // non-nil only when the file changed and parsed OK
}

// bufferReloadedMsg replaces a buffer model in-place after an external-change
// reload. oldBufID is the BufID of the buffer doReloadBuffer(idx) was called
// against, captured before its ReloadBuffer round trip (up to 5s); it's checked
// against a.buffers[idx]'s current BufID on arrival, mirroring
// sraSingleResultMsg's am.idx staleness check, since idx alone isn't enough —
// closing an earlier tab while this reload is in flight shifts every later
// index down, so idx could by then point at a different, unrelated buffer.
//
// Since ReloadBuffer reloads in place, oldBufID is also the *new* model's
// BufID; the name is kept for continuity with the check's purpose.
type bufferReloadedMsg struct {
	idx      int
	oldBufID uint32
	model    client.Model
}

// reloadConflictMsg reports a reload the server declined because an edit
// reached the buffer while it was reading the file. The buffer now holds
// changes the file on disk does not, which is the same situation as a file
// changing under unsaved edits, so it gets the same prompt. It names the
// buffer by BufID alone: a tab closed during the round trip shifts indexes.
type reloadConflictMsg struct {
	bufID uint32
}

type App struct {
	rpc     *client.RPC
	cfg     *config.Config
	workDir string
	width   int
	height  int // rows indigo draws in: the terminal's height less blankRows
	// blankRows is the number of empty rows drawn below the status bar (see
	// frameHeight).
	blankRows int

	buffers []client.Model
	active  int
	status  string // app-level transient message (e.g. ":qa" error)

	// tabUse maps a buffer's BufID to the value tabSeq had when that buffer
	// was last the active tab, which decides the buffer a group switch lands
	// on (mostRecentIn). Keyed by BufID rather than by
	// index because opening and closing buffers renumbers indices, and a
	// recency order that silently re-points at a different buffer is worse
	// than none. Stamped once per Update from a single place, so no call site
	// that assigns a.active has to remember to maintain it.
	//
	// The map is deliberately shared across App copies (Update returns a new
	// App value on every message); entries for closed buffers are dropped in
	// forgetTabUse, and one stale entry would cost a few bytes, not
	// correctness — a BufID is never reused by the server within a session.
	tabUse map[uint32]uint64
	tabSeq uint64

	// tabFirst is the BufID of the leftmost tab the bar showed, so the bar
	// scrolls from there when its tabs don't all fit (tabWindow); 0 before
	// it has ever overflowed. Kept by BufID so opening or closing a buffer
	// doesn't move the window.
	tabFirst uint32

	// groups are the tab groups, in the order the bar lists them; see
	// tabgroups.go. groupName is the current group's, which a buffer that
	// opens joins. Both are kept in step with a.buffers by syncGroups.
	groups      []tabGroup
	groupName   string
	groupPicker *groupPicker // non-nil when the tab group picker is open

	// The saved session (session.go). placement maps a file's path to the
	// group it belongs in, from the saved session and from this window, and
	// is shared across App copies as tabUse is. restoreSession is set for a
	// window started without a file argument, which reopens the saved files
	// and owns the session file. sessionReady holds writes back until the
	// session has been read and restored; sessionMark is the fingerprint of
	// what was last written.
	placement      map[string]string
	restoreSession bool
	sessionReady   bool
	sessionMark    string
	restoreMissing int // saved files a restore found gone, over its batches
	// restoreFailed holds saved files a restore could not reopen for some
	// other reason (an RPC error or timeout), in saved order. They are still
	// saved, in the group placement gives them, so a slow start doesn't erase
	// them from the session; opening one drops it from here.
	restoreFailed []string

	// serverGone is set when the RPC connection to the server closes
	// unexpectedly (server crashed or was killed) rather than via a normal
	// quit. main.go checks ServerDisconnected() on the final model after
	// p.Run() returns so it can report this to the user on stderr — the alt
	// screen is already torn down by then, so there's no in-TUI message to show.
	serverGone bool

	// reconnecting is set from a dropped connection until every buffer is open
	// on the new one; input is refused meanwhile. reconnectSeq is the
	// reconnect being finished, and reattachPending/reattachFailed count its
	// buffers. See reconnect.go.
	reconnecting    bool
	reconnectSeq    uint64
	reattachPending int
	reattachFailed  int

	picker          *filePicker          // non-nil when file picker is open
	scan            *pickerScan          // the picker's workspace scan in flight; see stopOrphanScan
	pickerFilesSeq  int                  // bumped on every new picker file scan; see pickerFilesMsg
	pickerDirSeq    int                  // bumped on every picker directory listing; see pickerDirMsg
	pickerRecentSeq int                  // bumped on every recent-files filter; see recentFilesMsg
	grep            *grepPicker          // non-nil when workspace search picker is open
	grepSeq         int                  // bumped on every new grep request; see grepResultsMsg
	diagBrowser     *diagBrowser         // non-nil when the workspace diagnostic browser is open
	diagSeq         int                  // bumped on every new diagnostic-browser request; see diagBrowserResultsMsg
	bufPicker       *bufPicker           // non-nil when buffer picker popup is open
	procPicker      *procPicker          // non-nil when the attach process picker is open
	searchReplace   *searchReplaceDialog // non-nil when the global search & replace dialog is open

	symbolPicker    *symbolPickerState    // non-nil when workspace symbol picker is open
	docSymbolPicker *docSymbolPickerState // non-nil when document symbol picker is open
	// docSymFilters remembers the document symbol picker's checkboxes between
	// opens, for the session; nil means the defaults.
	docSymFilters *docSymbolFilters
	// debug is this window's copy of the server's debug session and
	// breakpoints; see debug.go. Created lazily by the handlers, so an App
	// built by hand (tests) works too.
	debug     *appDebug
	refPicker *refPickerState // non-nil when reference picker is open

	// fileChangedIdx is the index of a dirty buffer awaiting user decision after
	// an external modification. -1 means no prompt is active.
	// fileChangedSel is 0 for "reload" and 1 for "keep local".
	fileChangedIdx int
	fileChangedSel int
	// fileChangedQueue holds buffers waiting for the prompt while it is open
	// for another one, by BufID so a tab closing meanwhile cannot re-point an
	// entry at the wrong buffer. See askFileChanged.
	fileChangedQueue []uint32

	// staleServer is non-nil while the "server is running an older build"
	// prompt is showing (internal/staleprompt). Set at construction from what
	// the server said at connect time, so it is the first thing the window
	// shows.
	staleServer *staleprompt.Prompt

	configPath    string    // path to config.toml; empty means watch is disabled
	configModTime time.Time // mtime of last observed config file

	// Edit jump list (ctrl+o / Tab).
	jumpList []jumpEntry
	jumpIdx  int // index of last jumped-to entry; -1 = at head (not navigating)

	// Plugin-driven UI overlays.
	pluginPopup *appPluginPopup // non-nil when a plugin popup is visible
	pluginInput *appPluginInput // non-nil when a plugin input prompt is visible

	newFileInput *appPluginInput // non-nil when the "New File" prompt is visible

	// newFileMkdirConfirm holds the absolute path pending "create missing
	// directory?" confirmation, shown when a New File path's parent
	// directory doesn't exist yet. Non-nil = confirmation is visible.
	newFileMkdirConfirm *string
}

// appPluginPopup holds state for a plugin-driven interactive list overlay.
type appPluginPopup struct {
	title  string
	items  []client.ClientPopupItem
	idx    int
	width  int
	height int
}

// appPluginInput holds state for a plugin-driven text-input overlay.
type appPluginInput struct {
	title       string
	placeholder string
	text        string
	width       int
	height      int
	// onConfirm, when set, makes this a prompt of the App's own: Enter runs
	// it with the text and Esc just closes, rather than both answering a
	// plugin over RPC.
	onConfirm func(text string) tea.Cmd
}

// configPathAndMtime returns the config file path and its current mtime.
// Returns "" if the path cannot be determined.
func configPathAndMtime() (string, time.Time) {
	p, err := config.Path()
	if err != nil {
		return "", time.Time{}
	}
	info, err := os.Stat(p)
	if err != nil {
		return p, time.Time{}
	}
	return p, info.ModTime()
}

// watchConfig fires a configTickMsg after 2 s. The msg carries a new config
// when the file has changed, or zero values when it has not.
func watchConfig(path string, lastMod time.Time) tea.Cmd {
	return tea.Tick(2*time.Second, func(time.Time) tea.Msg {
		if path == "" {
			return configTickMsg{}
		}
		info, err := os.Stat(path)
		if err != nil {
			return configTickMsg{} // file removed or unreadable; keep watching
		}
		mod := info.ModTime()
		if !mod.After(lastMod) {
			return configTickMsg{} // unchanged
		}
		cfg, err := config.Load()
		if err != nil {
			return configTickMsg{newMod: mod} // parse error; update mtime to avoid hammering
		}
		return configTickMsg{newMod: mod, cfg: cfg}
	})
}

// New creates an App with a single initial buffer already open.
// startLine is 0-based; pass 0 for no jump.
func New(rpc *client.RPC, bufID uint32, content string, version uint64,
	absPath string, cfg *config.Config, fromRecovery bool,
	workDir string, startLine int, generation uint64) *App {

	m := client.New(rpc, bufID, content, version, absPath, workDir, cfg, fromRecovery, generation)
	if startLine > 0 {
		m = m.AtLine(startLine)
	}
	recordRecentFile(workDir, recentRootOr(workDir), absPath)
	cfgPath, cfgMod := configPathAndMtime()
	a := &App{
		rpc:            rpc,
		cfg:            cfg,
		workDir:        workDir,
		buffers:        []client.Model{m},
		fileChangedIdx: -1,
		staleServer:    newStalePrompt(rpc),
		jumpIdx:        -1,
		configPath:     cfgPath,
		configModTime:  cfgMod,
	}
	// Pre-seed terminal size so the first View() renders the editor layout
	// immediately rather than a "loading…" placeholder.
	if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 {
		a.width = w
		a.height, a.blankRows = frameHeight(h)
		a.resizeAllBuffers()
	}
	return a
}

// newDirectoryPicker creates the file picker for the "no buffers open yet"
// case, defaulting to the recent-files view when workDir has a non-empty
// recent-files list recorded from a previous session.
func (a App) newDirectoryPicker() *filePicker {
	fp := newFilePicker(a.workDir, "", a.width, a.height, a.cfg.FuzzySearch)
	fp.beginDirLoad()
	// Shown unfiltered, then narrowed when the server answers (see
	// App.filterRecentFiles). Waiting for that round trip before deciding
	// whether to open in recent-files mode would mean the picker either
	// stalls or opens in the wrong mode and switches under the user; showing
	// the list immediately and dropping any dead entries a moment later is the
	// lesser of those, and the list is capped at 30 entries.
	if recents := recentRels(recentRootOr(a.workDir)); len(recents) > 0 {
		fp.recentFiles = recents
		fp.recentMode = true
	}
	return fp
}

// NewWithPicker creates an App with the file picker open immediately
// (used when indigo is started with a directory argument). It restores the
// workspace's saved tab groups, which close the picker if they reopen anything.
func NewWithPicker(rpc *client.RPC, cfg *config.Config, workDir string) *App {
	cfgPath, cfgMod := configPathAndMtime()
	return &App{
		rpc:            rpc,
		cfg:            cfg,
		workDir:        workDir,
		restoreSession: true,
		fileChangedIdx: -1,
		staleServer:    newStalePrompt(rpc),
		jumpIdx:        -1,
		configPath:     cfgPath,
		configModTime:  cfgMod,
	}
}

func (a App) Init() tea.Cmd {
	// The ignore set is the client's to own (see the setIgnoredDirs schema
	// comment), so it is sent once at startup as well as on every reload —
	// otherwise the server would use its own config's value until the file
	// happened to change, which in a container is the image's and not the
	// user's.
	cmds := []tea.Cmd{client.Tick(), watchConfig(a.configPath, a.configModTime), a.pushIgnoredDirs(), a.initDebug(), a.loadSession()}
	if len(a.buffers) > 0 {
		cmds = append(cmds, a.buffers[0].Init())
	}
	return tea.Batch(cmds...)
}

// withMousePos rebuilds a mouse message with a new payload, preserving its
// concrete type. v2 encodes the action in the type (click/release/wheel/
// motion) rather than an Action field, so a coordinate shift can't just
// mutate a struct field the way it could under v1 — the event has to be
// reconstructed as the same variant it arrived as, or the receiving buffer
// would see a click become a motion.
func withMousePos(msg tea.Msg, mouse tea.Mouse) tea.Msg {
	switch msg.(type) {
	case tea.MouseClickMsg:
		return tea.MouseClickMsg(mouse)
	case tea.MouseReleaseMsg:
		return tea.MouseReleaseMsg(mouse)
	case tea.MouseWheelMsg:
		return tea.MouseWheelMsg(mouse)
	case tea.MouseMotionMsg:
		return tea.MouseMotionMsg(mouse)
	}
	return msg
}

// Update is a thin wrapper around update so that tab recency is stamped in
// exactly one place. a.active is assigned from a dozen handlers (tab clicks,
// buffer picker, jump list, search & replace, a plugin opening a file, ...),
// and any of them forgetting to record "this buffer was just used" would show
// up only as the wrong tab quietly disappearing off a crowded tab bar.
func (a App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// Heartbeat for the hang detector, stamped with the message about to be
	// processed. Bubble Tea's loop is single-threaded and self-sustaining — a
	// tickMsg every 120ms reschedules itself — so beats stop only because an
	// Update did not return, and the message named here is the one that did
	// not return. That is the whole diagnosis whenever the cause is
	// synchronous work on this thread, which is the easiest kind to introduce
	// here and the hardest to spot afterwards: everything below runs before
	// the next frame is drawn.
	//
	// Inert until hangdetect.Start, which only cmd/indigo calls, so tests and
	// embedders pay one atomic load.
	beat(UILoopTag, msgName(msg), hangdetect.LoopThreshold)

	next, cmd := a.update(msg)
	updated, ok := next.(App)
	if !ok {
		return next, cmd
	}
	updated.stopOrphanScan()
	return updated.syncGroups().stampActiveTab().scrollTabs().saveSessionIfChanged().ensureActiveSized().ensureActiveDebugView().ensureStatusShown(), cmd
}

// ensureActiveSized gives the active buffer the window size if it has never had
// one.
//
// A Model that has not seen a WindowSizeMsg renders only "loading…" while still
// taking keys — so an invisible command menu can open a dialog nobody saw being
// asked for. Every path that puts a freshly built Model into a.buffers is meant
// to size it, and a background reload once did not; checking here, once per
// message, keeps the next path that forgets from reproducing that. It costs a
// field read when the buffer is already sized, which is always after the first
// frame.
//
// The resize's command is dropped, as the reload handler drops it: it reports
// the viewport, which the server keeps per client rather than per buffer, and a
// tab switch has never re-reported it — sizing is the fix here, not a new
// viewport report.
// ensureStatusShown moves the App's status message into the active buffer's
// status line when there is no tab bar to show it in. The App draws its
// status at the right-hand end of the tab bar, and the tab bar appears only
// with two or more buffers — so with one file open, every App-level message
// (an attach's result or warning, a failed attach, a debug session ending)
// was set and never seen. Handed over once and cleared, so the same message
// arriving again is shown again.
func (a App) ensureStatusShown() App {
	if a.status == "" || a.active < 0 || a.active >= len(a.buffers) || a.showTabBar() {
		return a
	}
	a.buffers[a.active] = a.buffers[a.active].WithStatus(a.status)
	a.status = ""
	return a
}

func (a App) ensureActiveSized() App {
	if a.width == 0 || a.active < 0 || a.active >= len(a.buffers) || a.buffers[a.active].Sized() {
		return a
	}
	updated, _ := a.buffers[a.active].Update(tea.WindowSizeMsg{Width: a.width, Height: a.bufHeight()})
	a.buffers[a.active] = updated.(client.Model)
	return a
}

// stampActiveTab records the active buffer as the most recently used one.
//
// Called per message rather than only on a change of a.active: it costs a map
// write, and "when did this buffer last have focus" is then simply the last
// message it received, with no separate change-detection to get wrong.
func (a App) stampActiveTab() App {
	if a.active < 0 || a.active >= len(a.buffers) {
		return a
	}
	if a.tabUse == nil {
		a.tabUse = make(map[uint32]uint64, len(a.buffers))
	}
	a.tabSeq++
	a.tabUse[a.buffers[a.active].BufID()] = a.tabSeq
	return a
}

// forgetTabUse drops the recency entry for a buffer that has been closed.
func (a App) forgetTabUse(bufID uint32) {
	delete(a.tabUse, bufID)
}

func (a App) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// Bubble Tea v2's tea.KeyMsg is an interface satisfied by both
	// KeyPressMsg and KeyReleaseMsg, and every `msg.(tea.KeyMsg)` dispatch
	// below (and throughout client.Model) matches either one. Releases are
	// only emitted once the Kitty keyboard protocol is negotiated, which we
	// don't currently request — but if that ever changes, every keystroke
	// would silently fire its binding twice. Drop them at the root instead.
	if _, isRelease := msg.(tea.KeyReleaseMsg); isRelease {
		return a, nil
	}

	// client.RoutableMsg (updatesMsg, applyOpFailedMsg, savedMsg, savedAsMsg,
	// discardRecoveryMsg, saveFailedMsg, discardRecoveryFailedMsg, bufferResyncMsg,
	// highlightMsg — see their doc comments) must reach the specific buffer
	// they're about, even when it isn't the active tab: the generic fallback
	// below only ever dispatches to a.buffers[a.active], so a result for a
	// buffer the user has since switched away from would otherwise be
	// silently dropped by that buffer's own bufID guard instead of actually
	// being applied to it — or, for highlightMsg, applied to the wrong
	// buffer, since a per-Model sequence number can't detect the mismatch
	// the way a bufID does.
	// The poll heartbeat: exactly one chain, re-armed here and nowhere else,
	// and taken before anything below can return early and stop it. Only the
	// active tab polls, as before.
	if client.IsTick(msg) {
		next := client.Tick()
		if a.active < 0 || a.active >= len(a.buffers) {
			return a, next
		}
		updated, cmd := a.buffers[a.active].Update(msg)
		a.buffers[a.active] = updated.(client.Model)
		return a, tea.Batch(next, cmd)
	}

	if rm, ok := msg.(client.RoutableMsg); ok {
		bufID := rm.RouteBufID()
		for i := range a.buffers {
			if a.buffers[i].BufID() == bufID {
				updated, cmd := a.buffers[i].Update(msg)
				a.buffers[i] = updated.(client.Model)
				return a, cmd
			}
		}
		return a, nil // originating buffer no longer open; drop
	}

	switch msg := msg.(type) {

	case configTickMsg:
		if msg.newMod.IsZero() {
			// File unchanged or unreadable — re-arm with the same mtime.
			return a, watchConfig(a.configPath, a.configModTime)
		}
		a.configModTime = msg.newMod
		var pushCmd tea.Cmd
		if msg.cfg != nil {
			a.cfg = msg.cfg
			for i, m := range a.buffers {
				a.buffers[i] = m.WithConfig(msg.cfg)
			}
			// The ignore set lives on the server now, so a changed
			// picker_ignore_dirs has to be sent there — without this it would
			// take a server restart, where before it took two seconds.
			pushCmd = a.pushIgnoredDirs()
		}
		return a, tea.Batch(watchConfig(a.configPath, a.configModTime), pushCmd)

	case tea.WindowSizeMsg:
		// Everything below sizes itself from msg.Height, so shrinking it here
		// keeps the reserved row out of every picker, dialog and buffer.
		msg.Height, a.blankRows = frameHeight(msg.Height)
		a.width = msg.Width
		a.height = msg.Height
		// Auto-open picker when started with a directory (no buffers yet).
		var pickerScanCmd tea.Cmd
		if len(a.buffers) == 0 && a.picker == nil {
			a.picker = a.newDirectoryPicker()
			pickerScanCmd = tea.Batch(a.loadPickerDir(), a.startPickerFileScan(a.workDir), a.filterRecentFiles())
		}
		if a.picker != nil {
			a.picker.width = msg.Width
			a.picker.height = msg.Height
		}
		if a.grep != nil {
			a.grep.width = msg.Width
			a.grep.height = msg.Height
		}
		if a.diagBrowser != nil {
			a.diagBrowser.width = msg.Width
			a.diagBrowser.height = msg.Height
		}
		if a.procPicker != nil {
			a.procPicker.width, a.procPicker.height = msg.Width, msg.Height
		}
		if a.bufPicker != nil {
			a.bufPicker.width = msg.Width
			a.bufPicker.height = msg.Height
		}
		if a.searchReplace != nil {
			a.searchReplace.width = msg.Width
			a.searchReplace.height = msg.Height
			a.searchReplace.resizeInputs()
			// refreshResultsView (not just poking viewport.Width) so
			// existing result lines are rebuilt at the new resultsW():
			// the viewport only re-wraps/pads its stored content lazily on
			// scroll, so leaving stale lines in place after a resize could
			// hard-clip a match that was previously kept visible, or leave
			// a growing box's newly available width unused.
			a.searchReplace.refreshResultsView()
		}
		if a.pluginPopup != nil {
			a.pluginPopup.width = msg.Width
			a.pluginPopup.height = msg.Height
		}
		if a.groupPicker != nil {
			a.groupPicker.width = msg.Width
			a.groupPicker.height = msg.Height
		}
		if a.pluginInput != nil {
			a.pluginInput.width = msg.Width
			a.pluginInput.height = msg.Height
		}
		if a.newFileInput != nil {
			a.newFileInput.width = msg.Width
			a.newFileInput.height = msg.Height
		}
		if a.symbolPicker != nil {
			a.symbolPicker.width = msg.Width
			a.symbolPicker.height = msg.Height
		}
		if a.docSymbolPicker != nil {
			a.docSymbolPicker.width = msg.Width
			a.docSymbolPicker.height = msg.Height
		}
		if a.refPicker != nil {
			a.refPicker.width = msg.Width
			a.refPicker.height = msg.Height
		}
		// Resize all buffers with the correct height (minus tab bar if shown).
		bufMsg := tea.WindowSizeMsg{Width: msg.Width, Height: a.bufHeight()}
		cmds := []tea.Cmd{pickerScanCmd}
		for i, m := range a.buffers {
			updated, cmd := m.Update(bufMsg)
			a.buffers[i] = updated.(client.Model)
			cmds = append(cmds, cmd)
		}
		return a, tea.Batch(cmds...)

	// ---- picker open ----
	case client.OpenPickerMsg:
		a.picker = newFilePicker(a.workDir, a.activeFileDir(), a.width, a.height, a.cfg.FuzzySearch)
		a.picker.beginDirLoad()
		return a, tea.Batch(a.loadPickerDir(), a.startPickerFileScan(a.workDir), a.filterRecentFiles())

	// ---- new file prompt open ----
	case client.OpenNewFileMsg:
		a.newFileInput = &appPluginInput{
			title:       "New File",
			placeholder: "relative/path/to/file.ext",
			width:       a.width,
			height:      a.height,
		}
		return a, nil

	// ---- picker result ----
	case pickedMsg:
		a.picker = nil
		return a, a.doOpenFile(msg.absPath)

	case pickerCancelledMsg:
		a.picker = nil
		if len(a.buffers) == 0 {
			return a, a.doDisconnectAndQuit()
		}
		return a, nil

	// ---- grep open ----
	case client.GrepMsg:
		if msg.Pattern == "" {
			return a, nil
		}
		a.grepSeq++
		seq := a.grepSeq
		a.grep = &grepPicker{
			workDir:   a.workDir,
			pattern:   msg.Pattern,
			include:   msg.Include,
			exclude:   msg.Exclude,
			width:     a.width,
			height:    a.height,
			searching: true,
			seq:       seq,
		}
		pattern := msg.Pattern
		include := msg.Include
		exclude := msg.Exclude
		rpc := a.rpc
		return a, func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), grepTimeout)
			defer cancel()
			results, searchErr, err := rpc.GrepWorkspace(ctx, pattern, include, exclude, false, false, false)
			if err != nil {
				return grepResultsMsg{seq: seq, err: err}
			}
			if searchErr != "" {
				// A pattern the user is still typing, not a broken connection.
				return grepResultsMsg{seq: seq, err: errors.New(searchErr)}
			}
			return grepResultsMsg{seq: seq, results: results}
		}

	case newFileParentMsg:
		switch {
		case msg.err != nil:
			// A permission denial or an I/O fault — not something to offer to
			// fix by creating a directory.
			a.status = fmt.Sprintf("E: cannot access parent directory: %v", msg.err)
		case !msg.exists:
			// Ask before creating it, rather than opening a buffer that will
			// fail on its first save.
			p := msg.path
			a.newFileMkdirConfirm = &p
		case !msg.isDir:
			a.status = fmt.Sprintf("E: parent path is not a directory: %s", filepath.Dir(msg.path))
		default:
			return a, a.doOpenFile(msg.path)
		}
		return a, nil

	case newFileDirCreatedMsg:
		if msg.err != nil {
			a.status = fmt.Sprintf("E: could not create directory: %v", msg.err)
			return a, nil
		}
		return a, a.doOpenFile(msg.path)

	case recentFilesMsg:
		if a.picker != nil && msg.seq == a.picker.recentSeq {
			a.picker.recentFiles = msg.files
			if len(msg.files) == 0 && a.picker.recentMode {
				// Everything recorded has since gone or become ignored; the
				// browser is more useful than an empty list.
				a.picker.recentMode = false
			}
		}
		return a, nil

	case pickerDirMsg:
		if a.picker != nil && msg.seq == a.picker.dirSeq {
			a.picker.setDirEntries(msg.entries)
		}
		return a, nil

	case pickerFilesMsg:
		if a.picker != nil && msg.seq == a.picker.seq {
			a.picker.all = msg.files
			a.picker.loadingAll = false
			a.picker.partial = msg.partial
			if a.picker.query != "" {
				a.picker.setQuery(a.picker.query) // refresh a search already in progress
			}
		}
		return a, nil

	case grepResultsMsg:
		if a.grep != nil && msg.seq == a.grep.seq {
			a.grep.searching = false
			if msg.err != nil {
				a.grep.errMsg = msg.err.Error()
			} else {
				a.grep.results = msg.results
			}
		}
		return a, nil

	case grepPickedMsg:
		a.grep = nil
		return a, a.doOpenFileAtMatch(msg.absPath, msg.line, msg.col, msg.matchLen)

	case grepCancelledMsg:
		a.grep = nil
		return a, nil

	// ---- workspace diagnostic browser open ----
	case client.OpenDiagnosticBrowserMsg:
		a.diagSeq++
		seq := a.diagSeq
		a.diagBrowser = &diagBrowser{
			workDir: a.workDir,
			width:   a.width,
			height:  a.height,
			loading: true,
			seq:     seq,
		}
		return a, a.fetchDiagBrowserResults(seq)

	case diagBrowserResultsMsg:
		if a.diagBrowser != nil && msg.seq == a.diagBrowser.seq {
			a.diagBrowser.loading = false
			if msg.err != nil {
				a.diagBrowser.errMsg = msg.err.Error()
			} else {
				a.diagBrowser.items = msg.result.Items
				a.diagBrowser.truncated = msg.result.Truncated
			}
		}
		return a, nil

	case diagBrowserPickedMsg:
		a.diagBrowser = nil
		return a, a.doOpenFileAtMatch(msg.absPath, msg.line, msg.col, 0)

	case diagBrowserCancelledMsg:
		a.diagBrowser = nil
		return a, nil

	// ---- search & replace dialog ----
	case client.OpenSearchReplaceMsg:
		a.searchReplace = newSearchReplaceDialog(a.rpc, a.workDir, a.width, a.height)
		return a, nil

	case sraResultsMsg:
		if a.searchReplace != nil {
			a.searchReplace.searching = false
			a.searchReplace.searched = true
			if msg.err != nil {
				a.searchReplace.errMsg = msg.err.Error()
			} else {
				a.searchReplace.errMsg = ""
				a.searchReplace.results = msg.results
				a.searchReplace.cursor = 0
				if len(msg.results) > 0 {
					// Land straight on the results list so arrow keys / j,k
					// work immediately — no need to Tab through every control.
					a.searchReplace.setFocus(sraFocusResults)
				}
				a.searchReplace.refreshResultsView()
			}
		}
		return a, nil

	case spinner.TickMsg:
		if a.searchReplace != nil && a.searchReplace.searching {
			var cmd tea.Cmd
			a.searchReplace.spinner, cmd = a.searchReplace.spinner.Update(msg)
			return a, cmd
		}
		return a, nil

	case sraSingleResultMsg:
		if msg.err != nil {
			if a.searchReplace != nil {
				a.searchReplace.errMsg = msg.err.Error()
			}
			return a, nil
		}
		a.searchReplace = nil
		if msg.applied != nil {
			am := msg.applied
			stale := am.idx < 0 || am.idx >= len(a.buffers) || a.buffers[am.idx].FilePath() != am.model.FilePath()
			if stale {
				// The tab closed (or tabs shifted) while the edit was in
				// flight. The op was already applied locally to am.model and
				// am.cmd still sends it to the server, so just let that
				// happen without touching a.buffers/a.active.
				return a, am.cmd
			}
			a.buffers[am.idx] = am.model
			a.active = am.idx
			a.buffers[a.active] = a.buffers[a.active].AtMatch(am.line, am.col, max(am.matchLen, 1), a.bufHeight())
			return a, tea.Batch(am.cmd, a.buffers[a.active].ReportActiveContextCmd())
		}
		if msg.opened != nil {
			return a.Update(*msg.opened)
		}
		return a, nil

	case sraApplyAllDoneMsg:
		if a.searchReplace == nil {
			return a, nil
		}
		if msg.err != nil {
			a.searchReplace.errMsg = msg.err.Error()
			return a, nil
		}
		if msg.skipped > 0 {
			a.searchReplace.applyMsg = fmt.Sprintf("Replaced %d matches (%d skipped — file changed since search).", msg.applied, msg.skipped)
		} else {
			a.searchReplace.applyMsg = fmt.Sprintf("Replaced %d matches.", msg.applied)
		}
		a.searchReplace.results = nil
		a.searchReplace.cursor = 0
		a.searchReplace.refreshResultsView()
		return a, nil

	// ---- buffer picker ----
	case client.OpenBufPickerMsg:
		if len(a.buffers) > 0 {
			a.bufPicker = newBufPicker(a.buffers, a.active, a.width, a.height)
			if a.showGroupStrip() {
				for i := range a.bufPicker.items {
					if gi := a.groupOf(a.buffers[a.bufPicker.items[i].idx].BufID()); gi >= 0 {
						a.bufPicker.items[i].group = a.groups[gi].label()
					}
				}
			}
		}
		return a, nil

	case bufPickedMsg:
		a.bufPicker = nil
		if msg.idx >= 0 && msg.idx < len(a.buffers) {
			a.active = msg.idx
		}
		return a, nil

	case bufPickerCancelledMsg:
		a.bufPicker = nil
		return a, nil

	case openFileMsg:
		return a, a.doOpenFile(msg.absPath)

	case client.OpenFileAtMsg:
		if msg.Col >= 0 {
			return a, a.doOpenFileAtPos(msg.Path, msg.Line, msg.Col)
		}
		return a, a.doOpenFileAt(msg.Path, msg.Line)

	case switchBufferMsg:
		if msg.idx >= 0 && msg.idx < len(a.buffers) {
			a.active = msg.idx
			if msg.line >= 0 {
				if msg.col >= 0 && msg.matchLen > 0 {
					a.buffers[a.active] = a.buffers[a.active].AtMatch(msg.line, msg.col, msg.matchLen, a.bufHeight())
				} else if msg.col >= 0 {
					a.buffers[a.active] = a.buffers[a.active].AtPos(msg.line, msg.col, a.bufHeight())
				} else {
					a.buffers[a.active] = a.buffers[a.active].AtLine(msg.line)
				}
			}
		}
		return a, a.buffers[a.active].ReportActiveContextCmd()

	// ---- file opened ----
	case bufferOpenedMsg:
		m := msg.model
		// The server hands an already-open file back under the same bufID, so
		// an open that raced another open of the same file (or came from a path
		// that skipped the already-open check) would otherwise add a second tab
		// onto one server buffer. Two Models sharing a bufID is broken rather
		// than merely redundant: RoutableMsg dispatch delivers every bufID-tagged
		// result — highlighting, polls, send failures — to the first match only,
		// so the second tab never highlights or syncs, and closing either tab
		// releases the buffer the other is still showing.
		for i := range a.buffers {
			if a.buffers[i].BufID() == m.BufID() {
				idx := i
				return a, func() tea.Msg { return switchBufferMsg{idx: idx, line: msg.line, col: msg.col, matchLen: msg.matchLen} }
			}
		}
		recordRecentFile(a.workDir, recentRootOr(a.workDir), m.FilePath())
		if msg.line >= 0 {
			if msg.col >= 0 && msg.matchLen > 0 {
				m = m.AtMatch(msg.line, msg.col, msg.matchLen, a.bufHeight())
			} else if msg.col >= 0 {
				m = m.AtPos(msg.line, msg.col, a.bufHeight())
			} else {
				m = m.AtLine(msg.line)
			}
		}
		a.buffers = append(a.buffers, m)
		a.active = len(a.buffers) - 1
		a.restoreFailed = slices.DeleteFunc(slices.Clone(a.restoreFailed), func(p string) bool { return p == m.FilePath() })
		// Resize ALL buffers — the tab bar may have just become visible,
		// which changes the available height for every buffer. Groups first:
		// a file with a saved group can bring in the group strip, and with it
		// the tab bar.
		a = a.syncGroups()
		resizeCmd := a.resizeAllBuffers()
		return a, tea.Batch(m.Init(), resizeCmd)

	case errorOpenMsg:
		a.status = "E: " + msg.err.Error()
		return a, nil

	// ---- buffer close ----
	case client.CloseBufferMsg:
		return a.handleCloseBuffer()

	// ---- server connection lost ----
	case client.ServerDisconnectedMsg:
		a.serverGone = true
		return a, tea.Quit

	// ---- connection re-established (dev containers; see reconnect.go) ----
	case client.ServerReconnectingMsg:
		return a.handleReconnecting(), nil

	case client.ServerReconnectedMsg:
		return a.handleReconnected(msg)

	case client.ReattachedMsg:
		return a.handleBufferReattached(msg)

	// ---- quit all ----
	case client.QuitAllMsg:
		return a.handleQuitAll(msg)

	// ---- buffer navigation ----
	case client.NextBufferMsg:
		if len(a.buffers) == 0 {
			return a, nil
		}
		a = a.cycleBuffer(1)
		return a, a.buffers[a.active].ReportActiveContextCmd()

	case client.PrevBufferMsg:
		if len(a.buffers) == 0 {
			return a, nil
		}
		a = a.cycleBuffer(-1)
		return a, a.buffers[a.active].ReportActiveContextCmd()

	case client.GoToTabMsg:
		if len(a.buffers) == 0 {
			return a, nil
		}
		a = a.goToTab(msg.N)
		return a, a.buffers[a.active].ReportActiveContextCmd()

	// ---- tab groups ----
	case client.TabGroupMsg:
		return a.handleTabGroup(msg)

	case tabGroupNamedMsg:
		return a.handleTabGroupNamed(msg)

	case sessionLoadedMsg:
		return a.handleSessionLoaded(msg)

	case sessionRestoredMsg:
		return a.handleSessionRestored(msg)

	// ---- cleanup done ----
	case appQuitMsg:
		return a, tea.Quit

	// ---- external file change notification from server ----
	case client.ReportBufferStateMsg:
		// Handled here rather than in client.Model because only App sees every
		// buffer: the generic fallback would route this to the active tab,
		// which would answer "no such buffer" for any backgrounded one and make
		// a consistency check across tabs useless.
		//
		// The send is non-blocking by construction (Reply is buffered and
		// written once). That matters: the callback abandons its wait when the
		// server's timeout expires, so there may be no reader left, and
		// blocking here would wedge the update loop — the editor would stop
		// accepting keystrokes because a diagnostic asked it a question.
		var rep client.BufferStateReport
		for _, m := range a.buffers {
			if m.BufID() == msg.BufID {
				rep = m.BufferStateFor()
				break
			}
		}
		select {
		case msg.Reply <- rep: // rep.Known stays false when no tab holds it
		default:
		}
		return a, nil

	case client.DebugChangedMsg:
		return a.handleDebugChanged(msg)
	case debugStateMsg:
		return a.handleDebugState(msg)
	case debugBreakpointsMsg:
		return a.handleDebugBreakpoints(msg), nil

	case client.FileChangedMsg:
		appLog("FileChangedMsg received: BufID=%d dirty=%v numBufs=%d", msg.BufID, msg.Dirty, len(a.buffers))
		idx := -1
		for i, buf := range a.buffers {
			appLog("  buf[%d].BufID()=%d", i, buf.BufID())
			if buf.BufID() == msg.BufID {
				idx = i
				break
			}
		}
		appLog("FileChangedMsg: idx=%d", idx)
		if idx < 0 {
			return a, nil
		}
		// Both must agree the buffer is clean before reloading without asking.
		//
		// msg.Dirty is the server's answer, sampled when it dispatched this
		// notification, and the fan-out is concurrent with its own per-client
		// timeout — so two external writes can be reported out of order, and an
		// older dirty=false can arrive after the user has started typing.
		// Acting on it alone silently discards their unsaved edits, since this
		// branch reloads with no prompt. This client's own buffer is the
		// authority on its unsaved state and is read here, at handling time,
		// which no ordering of the server's messages can invalidate.
		//
		// The server's answer still matters and is still required: another
		// window may hold unsaved changes to the same buffer that this one
		// cannot see. A stale dirty=true only costs a prompt that could have
		// been skipped, which is the harmless direction.
		if !msg.Dirty && !a.buffers[idx].Dirty() {
			// Buffer is clean — reload silently.
			appLog("FileChangedMsg: calling doReloadBuffer(%d)", idx)
			return a, a.doReloadBuffer(idx)
		}
		// Buffer has unsaved edits — show the overlay prompt.
		return a.askFileChanged(msg.BufID), nil

	case reloadConflictMsg:
		// By BufID, not msg.idx: a tab closed during the round trip shifts the
		// indexes, and the conflict is still about the same buffer.
		return a.askFileChanged(msg.bufID), nil

	case bufferReloadedMsg:
		if msg.idx < 0 || msg.idx >= len(a.buffers) || a.buffers[msg.idx].BufID() != msg.oldBufID {
			// The tab at idx closed, or tabs shifted (e.g. an earlier tab
			// closed while this reload's round trip was in flight), so idx no
			// longer names the buffer this reload was for — applying
			// msg.model here would silently overwrite whatever unrelated
			// buffer now sits at that index.
			//
			// Just drop it. This used to also CloseBuffer, because the old
			// CloseBuffer+OpenFile reload left a freshly-opened buffer that
			// nothing displayed. ReloadBuffer opens nothing — it mutates the
			// existing buffer in place and returns the same bufID — so there
			// is nothing to leak, and closing it here would instead drop this
			// client's hold on a buffer that may still be open in another tab
			// or another window.
			return a, nil
		}
		a.buffers[msg.idx] = msg.model
		// Sized whether or not it is the active tab. msg.model is freshly
		// built and has never seen a WindowSizeMsg, and a Model with no width
		// renders only "loading…". This used to size only the active tab, but
		// the usual reload is a background one — a file changed on disk
		// under a tab with no unsaved changes — so switching to that tab
		// showed "loading…" until an unrelated resize came along, while keys
		// still reached the invisible buffer (a Space-menu command could open
		// a dialog nobody saw being asked for).
		//
		// The resize's command — a viewport report — is dropped as before: the
		// server keeps one viewport per client, and a background tab's must not
		// replace the active tab's.
		if a.width > 0 {
			updated, _ := a.buffers[msg.idx].Update(
				tea.WindowSizeMsg{Width: a.width, Height: a.bufHeight()})
			a.buffers[msg.idx] = updated.(client.Model)
		}
		return a, a.buffers[msg.idx].Init()

	// ---- edit jump list ----
	case client.EditRecordMsg:
		a.applyEditRecord(msg)
		return a, nil

	case client.RemoteEditMsg:
		// Shift only. A remote edit moves the lines existing jump entries point
		// at, but is not itself somewhere the user jumped from.
		a.shiftJumpEntries(msg.FilePath, msg.AtLine, msg.LineDelta, msg.UndoDepth)
		return a, nil

	case client.JumpBackMsg:
		return a.doJumpBack()

	case client.JumpForwardMsg:
		return a.doJumpForward()

	case client.UndoMsg:
		a.handleUndoJump(msg)
		return a, nil

	case client.RedoMsg:
		a.handleRedoJump(msg)
		return a, nil

	// ---- plugin-driven UI ----
	case client.ShowPluginPopupMsg:
		a.pluginPopup = &appPluginPopup{
			title:  msg.Title,
			items:  msg.Items,
			idx:    0,
			width:  a.width,
			height: a.height,
		}
		return a, nil

	case client.HidePluginPopupMsg:
		a.pluginPopup = nil
		return a, nil

	case client.ShowInputPromptMsg:
		a.pluginInput = &appPluginInput{
			title:       msg.Title,
			placeholder: msg.Placeholder,
			width:       a.width,
			height:      a.height,
		}
		return a, nil

	case client.BreakpointPromptMsg:
		return a.handleBreakpointPrompt(msg), nil

	case client.AttachPromptMsg:
		return a.openProcPicker(client.DebugConfig{Adapter: "go", Request: "attach"}, true)

	case client.PickProcessMsg:
		return a.openProcPicker(msg.Config, false)

	case procListMsg:
		return a.handleProcList(msg), nil

	case attachResultMsg:
		switch {
		case msg.err != nil:
			a.status = "E: attach: " + msg.err.Error()
		case msg.warning != "":
			a.status = "W: attached to " + msg.what + ", but " + msg.warning
		default:
			a.status = "Attached to " + msg.what
		}
		return a, nil

	case breakpointSetMsg:
		if msg.err != nil {
			a.status = "E: set breakpoint: " + msg.err.Error()
		}
		return a, nil

	case client.HideInputPromptMsg:
		a.pluginInput = nil
		return a, nil

	// ---- server push (plugin effects) ----
	// client.PluginShowMsgMsg is deliberately NOT handled here: it falls
	// through to the active buffer, which shows it in the status bar.
	// (Plugins are not allowed to write to the tab bar.)

	case client.PluginMoveCursorMsg:
		for i, buf := range a.buffers {
			if buf.BufID() == msg.BufID {
				a.buffers[i] = buf.AtLine(int(msg.Line))
				if i == a.active {
					a.active = i
				}
				break
			}
		}
		return a, nil

	case client.OpenSymbolPickerMsg:
		if len(a.buffers) > 0 {
			a.symbolPicker = newSymbolPicker(msg.BufID, a.width, a.height)
		}
		return a, nil

	case client.OpenDocSymbolPickerMsg:
		filters := defaultDocSymbolFilters()
		if a.docSymFilters != nil {
			filters = *a.docSymFilters
		}
		a.docSymbolPicker = newDocSymbolPicker(msg.Syms, filters, a.width, a.height)
		return a, nil

	case client.OpenRefPickerMsg:
		if len(msg.Refs) > 0 {
			a.refPicker = newRefPicker(msg.Title, msg.Refs, a.width, a.height)
		}
		return a, nil

	case symbolResultsMsg:
		if a.symbolPicker != nil && msg.query == a.symbolPicker.query {
			a.symbolPicker.results = msg.syms
			a.symbolPicker.cursor = 0
			a.symbolPicker.loading = false
		}
		return a, nil
	}

	if blocked, cmd, ok := a.blockedWhileReconnecting(msg); ok {
		return blocked, cmd
	}

	// The App's status is drawn on the tab bar, and a key press dismisses it,
	// as it does a buffer's status line. Nothing else did except a tab click
	// or a group switch, so an error stayed on the tab bar for the rest of the
	// session. Cleared after the reconnect check, so "reconnecting…" stays up
	// while keys are refused; the key itself still goes on to its handler.
	if _, ok := msg.(tea.KeyPressMsg); ok {
		a.status = ""
	}

	// Each picker intercepts key input only. Non-key messages (tickMsg, diagnosticsMsg,
	// decorationsMsg, etc.) fall through to the active buffer so the tick chain and
	// async fetch loops keep running while any picker is open.
	// Stale-server prompt: intercept ALL keys while it is visible. It is
	// shown at startup, before anything else could have opened. A paste is
	// dropped too: it is its own message type in v2, so it would otherwise
	// reach handlePaste below and land in the picker or buffer behind it.
	if a.staleServer != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handleStaleServerKey(km)
		}
		if _, ok := msg.(tea.PasteMsg); ok {
			return a, nil
		}
	}

	// File-changed overlay: intercept ALL keys while the prompt is visible.
	if a.fileChangedIdx >= 0 {
		if km, ok := msg.(tea.KeyMsg); ok {
			switch km.String() {
			case "up", "k":
				a.fileChangedSel = 0
			case "down", "j":
				a.fileChangedSel = 1
			case "enter":
				idx := a.fileChangedIdx
				sel := a.fileChangedSel
				a = a.nextFileChanged()
				if sel == 0 {
					return a, a.doReloadBuffer(idx)
				}
			case "esc":
				a = a.nextFileChanged()
			}
			return a, nil // swallow all keys while overlay is open
		}
		// A paste would otherwise reach the buffer behind the prompt, as the
		// stale-server prompt above notes.
		if _, ok := msg.(tea.PasteMsg); ok {
			return a, nil
		}
	}

	// Paste is its own message type in Bubble Tea v2, so it matches none of
	// the KeyMsg routing below; route it to whichever modal takes text first.
	if pm, ok := msg.(tea.PasteMsg); ok {
		if m, cmd, handled := a.handlePaste(pm); handled {
			return m, cmd
		}
	}

	if a.picker != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handlePickerKey(km)
		}
	}
	if a.grep != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handleGrepKey(km)
		}
	}
	if a.diagBrowser != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handleDiagBrowserKey(km)
		}
	}
	if a.procPicker != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handleProcPickerKey(km)
		}
	}
	if a.bufPicker != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handleBufPickerKey(km)
		}
	}
	if a.groupPicker != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handleGroupPickerKey(km)
		}
	}
	if a.searchReplace != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handleSearchReplaceKey(km)
		}
		if _, ok := msg.(tea.MouseMsg); ok {
			return a, nil // modal: don't let clicks reach the buffer underneath
		}
	}
	if a.pluginInput != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handlePluginInputKey(km)
		}
	}
	if a.newFileInput != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handleNewFileInputKey(km)
		}
	}
	if a.newFileMkdirConfirm != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handleNewFileMkdirConfirmKey(km)
		}
	}
	if a.pluginPopup != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handlePluginPopupKey(km)
		}
	}
	if a.symbolPicker != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handleSymbolPickerKey(km)
		}
	}
	if a.docSymbolPicker != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handleDocSymbolPickerKey(km)
		}
	}
	if a.refPicker != nil {
		if km, ok := msg.(tea.KeyMsg); ok {
			return a.handleRefPickerKey(km)
		}
	}

	// No buffer open: handle essential keys at the App level.
	if len(a.buffers) == 0 {
		if km, ok := msg.(tea.KeyMsg); ok {
			switch km.String() {
			case "ctrl+p":
				a.picker = a.newDirectoryPicker()
				// Same trio as every other picker-opening path. Without the
				// listing this branch showed an empty browser for ever, since
				// newDirectoryPicker only marks the load as pending.
				return a, tea.Batch(a.loadPickerDir(), a.startPickerFileScan(a.workDir), a.filterRecentFiles())
			case "ctrl+c", "q":
				return a, a.doDisconnectAndQuit()
			}
		}
		return a, nil
	}
	// The tab bar occupies terminal row 0 when visible, so mouse coordinates
	// must shift up one row to be buffer-relative. A left-click on the tab
	// bar switches to the clicked tab instead of being forwarded; any other
	// click there is swallowed (wheel events pass through — scrolling
	// should work wherever the pointer is).
	if mm, ok := msg.(tea.MouseMsg); ok && a.showTabBar() {
		mouse := mm.Mouse()
		_, isWheel := msg.(tea.MouseWheelMsg)
		_, isClick := msg.(tea.MouseClickMsg)
		if mouse.Y == 0 {
			if isClick && mouse.Button == tea.MouseLeft {
				if gi, ok := a.groupAtColumn(mouse.X); ok {
					if gi != a.activeGroup() {
						a = a.switchToGroup(gi)
						return a, a.buffers[a.active].ReportActiveContextCmd()
					}
					return a, nil
				}
				if idx, ok := a.tabAtColumn(mouse.X); ok && idx != a.active {
					a.active = idx
					a.status = ""
					return a, a.buffers[a.active].ReportActiveContextCmd()
				}
			}
			if !isWheel {
				return a, nil
			}
		}
		mouse.Y--
		msg = withMousePos(msg, mouse)
	}
	updated, cmd := a.buffers[a.active].Update(msg)
	a.buffers[a.active] = updated.(client.Model)
	return a, cmd
}

// askFileChanged shows the file-changed prompt for the buffer bufID, or queues
// it while the prompt is open for another buffer. Retargeting an open prompt
// would make Enter reload a different buffer from the one the user read the
// prompt about. A buffer no longer open is ignored.
func (a App) askFileChanged(bufID uint32) App {
	idx := a.bufIndex(bufID)
	if idx < 0 {
		return a
	}
	if a.fileChangedIdx < 0 {
		a.fileChangedIdx, a.fileChangedSel = idx, 0
		return a
	}
	if a.fileChangedIdx == idx || slices.Contains(a.fileChangedQueue, bufID) {
		return a
	}
	a.fileChangedQueue = append(slices.Clone(a.fileChangedQueue), bufID)
	return a
}

// nextFileChanged closes the file-changed prompt and opens it for the next
// queued buffer that is still open, if any.
func (a App) nextFileChanged() App {
	a.fileChangedIdx, a.fileChangedSel = -1, 0
	for len(a.fileChangedQueue) > 0 {
		bufID := a.fileChangedQueue[0]
		a.fileChangedQueue = a.fileChangedQueue[1:]
		if idx := a.bufIndex(bufID); idx >= 0 {
			a.fileChangedIdx = idx
			break
		}
	}
	return a
}

// resizeAllBuffers sends the current effective height to every buffer.
// Must be called whenever the tab bar appears or disappears (buffer count
// crosses the 1↔2 boundary) so no buffer is off by one row.
func (a *App) resizeAllBuffers() tea.Cmd {
	if a.width == 0 {
		return nil
	}
	bh := a.bufHeight()
	var cmds []tea.Cmd
	for i := range a.buffers {
		updated, cmd := a.buffers[i].Update(tea.WindowSizeMsg{Width: a.width, Height: bh})
		a.buffers[i] = updated.(client.Model)
		cmds = append(cmds, cmd)
	}
	return tea.Batch(cmds...)
}

// activeFileDir returns the workspace-relative directory containing the
// active buffer's file, or "" (project root) if there is no active buffer
// or its file lies outside workDir.
func (a App) activeFileDir() string {
	if len(a.buffers) == 0 {
		return ""
	}
	dir := filepath.Dir(a.buffers[a.active].FilePath())
	rel, err := filepath.Rel(a.workDir, dir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return rel
}

// handleCloseBuffer closes the active buffer and switches to the next, or quits.
// The next is its neighbour in its tab group (closeSuccessor), so closing a
// tab doesn't drop you into a group you weren't looking at.
func (a App) handleCloseBuffer() (tea.Model, tea.Cmd) {
	next, hasNext := a.closeSuccessor()
	a.forgetTabUse(a.buffers[a.active].BufID())
	a.buffers = append(a.buffers[:a.active], a.buffers[a.active+1:]...)
	if len(a.buffers) == 0 {
		return a, a.doDisconnectAndQuit()
	}
	if i := a.bufIndex(next); hasNext && i >= 0 {
		a.active = i
	} else if a.active >= len(a.buffers) {
		a.active = len(a.buffers) - 1
	}
	// Resize remaining buffers — tab bar may have just disappeared, with the
	// last named group, so the groups are brought up to date first.
	a = a.syncGroups()
	return a, a.resizeAllBuffers()
}

// handleQuitAll implements :qa, :qa!, :wqa.
// ServerDisconnected reports whether this model's final Update was caused by
// the server connection dying rather than a normal quit. Checked by main.go
// on the model p.Run() returns, since by that point the alt screen is torn
// down and there's nowhere left in the TUI to show the error.
func (a App) ServerDisconnected() bool {
	return a.serverGone
}

func (a App) handleQuitAll(msg client.QuitAllMsg) (tea.Model, tea.Cmd) {
	if msg.SaveAll {
		return a, a.doSaveAllAndQuit()
	}
	if !msg.Force {
		dirty := 0
		for _, m := range a.buffers {
			if m.Dirty() {
				dirty++
			}
		}
		if dirty > 0 {
			a.status = fmt.Sprintf("E: %d unsaved file(s) (use :qa! to force)", dirty)
			return a, nil
		}
	}
	return a, a.doCloseAllAndQuit()
}

// frameHeight splits a terminal of termHeight rows into the rows indigo draws
// in and the empty rows left below the status bar.
//
// One row is left empty, as Helix does with its message line. Some
// terminals (Ghostty's window-padding-color = extend, and Rex) paint the
// padding below the grid in the colours of the last row, so with the status
// bar on the last row that padding turned status-bar blue. A one-row
// terminal has no row to spare.
func frameHeight(termHeight int) (height, blankRows int) {
	if termHeight > 1 {
		return termHeight - 1, 1
	}
	return termHeight, 0
}

// bufHeight returns the height available to buffer views (minus tab bar).
func (a App) bufHeight() int {
	if a.showTabBar() {
		return max(1, a.height-1)
	}
	return a.height
}

func (a App) showTabBar() bool {
	return !a.cfg.HideTabs && (len(a.buffers) > 1 || a.showGroupStrip())
}
