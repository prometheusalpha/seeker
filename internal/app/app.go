// Package app owns seeker's state: the saved profiles and the sessions they
// open, the sidebar tree, the tabs and the dialogs. The view reads it and
// calls it; nothing here builds elements.
//
// Everything runs on the window's thread, except the work that talks to a
// database or the keychain: those goroutines publish their result through
// Update, and drop it when the generation or the attempt they started under
// has moved on.
package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/egoist/mygo/ui/editor"

	"seeker/internal/grid"
	"seeker/internal/model"
	"seeker/internal/pool"
	"seeker/internal/redis"
	"seeker/internal/secret"
	"seeker/internal/store"
	"seeker/internal/theme"
)

// Keys of the settings table: recall kept these in localStorage, which the
// store cannot import, so a fresh install starts from the defaults.
const (
	settingTheme  = "theme"
	settingFont   = "font"
	settingLayout = "layout"
	settingScale  = "scale"
	settingTabs   = "tabs"
	// saveDelay is how long typing holds off a write; recall used 300 ms for
	// tabs.
	saveDelay = 300 * time.Millisecond
)

// Update runs fn on the window's thread and redraws it.
type Update func(fn func())

// UI is the settings that describe the window rather than the data.
type UI struct {
	Theme       theme.Settings
	Font        theme.Font
	SidebarW    float32
	EditorPct   float32
	HideSidebar bool
	// FilesW is the width of the Files panel on the right, HideFiles
	// whether it is closed.
	FilesW    float32
	HideFiles bool
	// CharW is the advance of the table font as the view measured it, 0
	// before it has.
	CharW float64
	// Scale is the zoom of the whole window in percent, on ScaleStep's grid.
	Scale int
}

// Scale's band and step are recall's: percent rather than a multiplier, as
// 17 steps of 0.05 would drift off the grid and into the stored value.
const (
	ScaleMin  = 80
	ScaleMax  = 150
	ScaleStep = 5
)

// SnapScale clamps into the band and onto the step grid, so a stored 103
// reads 105; 0, what a missing setting leaves, is 100.
func SnapScale(percent int) int {
	if percent == 0 {
		return 100
	}
	return min(ScaleMax, max(ScaleMin, (percent+ScaleStep/2)/ScaleStep*ScaleStep))
}

type layout struct {
	SidebarW    float32 `json:"sidebarW"`
	EditorPct   float32 `json:"editorPct"`
	HideSidebar bool    `json:"hideSidebar"`
	FilesW      float32 `json:"filesW"`
	HideFiles   bool    `json:"hideFiles"`
}

// CharWidth is the monospace advance of the grid's font in px: what the view
// measured, or until it has, the 8px the widths were tuned to at 12pt
// scaled by the size (a monospace advance scales with it, for the 0.6em
// families).
func (u UI) CharWidth() float64 {
	if u.CharW > 0 {
		return u.CharW
	}
	return grid.GridCharWidth * u.Font.Size / 12
}

func defaultUI() UI {
	return UI{Theme: theme.DefaultSettings(), Font: theme.DefaultFont(), SidebarW: 260, EditorPct: 48, FilesW: 240, Scale: 100}
}

// Toast is a message the view shows once. Action, with Run, adds a button.
type Toast struct {
	Message string
	Action  string
	Run     func()
}

type App struct {
	ctx context.Context
	// chords are the shortcuts the user changed; recording pauses them all
	// while the settings take a new one.
	chords    map[Command]Chord
	recording bool
	// chordsChanged rebuilds the native menu, which holds some chords.
	chordsChanged func()
	db            *store.Store
	pl            *pool.Pool
	// rd holds the Redis profiles' clients, which the SQL pool has no part in.
	rd        *redis.Pool
	redisTabs map[string]*RedisTab
	upd       Update

	profiles []model.Profile
	conns    map[string]*connState
	pins     []model.PinnedTable
	pinAt    map[model.PinnedTable]int

	tree  Tree
	files Files
	quick QuickOpen
	find  FindInFiles
	// quickTables caches what the palette searches, per connection id.
	quickTables map[string]*quickEntry
	tabs        Tabs
	dlg         Dialogs
	ui          UI

	savedUI     UI
	savedTabs   []Tab
	savedActive string
	saves       *saver

	toasts  []Toast
	testGen int // counts connection tests, across dialogs

	// The editors of query tabs, by tab id, and the theme they wear.
	editors   map[string]*tabEditor
	codeTheme *editor.Theme
	cat       *catalog
	warmed    warmStamp

	// File tabs: the version of each file as last read or written, the
	// autosaves waiting out their delay, the tabs whose last write was
	// refused, and the datasource each file is bound to, newest first.
	fileVer     map[string]string
	autosave    map[string]*time.Timer
	saveBlocked map[string]bool
	// newDir is the folder a scratch tab's Save panel opens in, chosen when
	// the tab was made: the active file's folder.
	newDir    map[string]string
	bindings  []binding
	dbLists   map[string][]string
	dbLoading map[string]bool

	bookmarks []model.Bookmark
	jump      *jump

	// The rows of table tabs, by tab id.
	tables map[string]*TableView
}

// New opens the app's database at dbPath, imports recall's file at
// recallPath once, and reads the saved settings, profiles, pins and tabs.
// A failed import is a toast, not a failure to start.
func New(ctx context.Context, dbPath, recallPath string) (*App, error) {
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	a := &App{
		ctx:   ctx,
		db:    db,
		pl:    pool.New(),
		rd:    redis.NewPool(),
		conns: map[string]*connState{},
		pinAt: map[model.PinnedTable]int{},
		ui:    defaultUI(),
		saves: newSaver(),

		editors:     map[string]*tabEditor{},
		cat:         newCatalog(),
		quickTables: map[string]*quickEntry{},
		fileVer:     map[string]string{},
		autosave:    map[string]*time.Timer{},
		saveBlocked: map[string]bool{},
		newDir:      map[string]string{},
		dbLists:     map[string][]string{},
		dbLoading:   map[string]bool{},
	}
	a.tabs.Active = -1
	a.tree.init()
	a.files.init()
	a.pl.OnLost = a.connectionLost

	if n, err := db.ImportRecall(ctx, recallPath); err != nil {
		a.toast("Could not import recall's connections: " + err.Error())
	} else if n > 0 {
		a.toast(fmt.Sprintf("Imported %d connections from Recall", n))
	}
	if a.profiles, err = db.Connections(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if a.pins, err = db.PinnedTables(ctx); err != nil {
		db.Close()
		return nil, err
	}
	a.indexPins()
	if err := db.Setting(ctx, settingTheme, &a.ui.Theme); err != nil && !errors.Is(err, store.ErrNoSetting) {
		a.toast("Could not read the theme: " + err.Error())
	}
	if err := db.Setting(ctx, settingFont, &a.ui.Font); err != nil && !errors.Is(err, store.ErrNoSetting) {
		a.toast("Could not read the fonts: " + err.Error())
	}
	if err := db.Setting(ctx, settingScale, &a.ui.Scale); err != nil && !errors.Is(err, store.ErrNoSetting) {
		a.toast("Could not read the UI size: " + err.Error())
	}
	a.ui.Scale = SnapScale(a.ui.Scale)
	var l layout
	if err := db.Setting(ctx, settingLayout, &l); err != nil && !errors.Is(err, store.ErrNoSetting) {
		a.toast("Could not read the window layout: " + err.Error())
	} else if err == nil {
		a.ui.SidebarW, a.ui.EditorPct, a.ui.HideSidebar = l.SidebarW, l.EditorPct, l.HideSidebar
		a.ui.HideFiles = l.HideFiles
		if l.FilesW > 0 {
			a.ui.FilesW = l.FilesW
		}
	}
	var saved savedTabs
	if err := db.Setting(ctx, settingTabs, &saved); err != nil && !errors.Is(err, store.ErrNoSetting) {
		a.toast("Could not read the tabs: " + err.Error())
	} else if err == nil {
		a.restoreTabs(saved)
	}
	if err := db.Setting(ctx, settingBindings, &a.bindings); err != nil && !errors.Is(err, store.ErrNoSetting) {
		a.toast("Could not read the file bindings: " + err.Error())
	}
	a.bindings = a.bindings[:min(len(a.bindings), maxBindings)]
	var fs filesSettings
	if err := db.Setting(ctx, settingFiles, &fs); err != nil && !errors.Is(err, store.ErrNoSetting) {
		a.toast("Could not read the folders: " + err.Error())
	} else if err == nil {
		a.files.Folders, a.files.Filter, a.files.saved = fs.Folders, fs.Filter, fs
		for _, f := range fs.Folders {
			a.files.Out.Open.Add(f)
		}
	}
	a.loadShortcuts()
	a.loadBookmarks()
	a.savedUI = a.ui
	a.snapshotTabs()
	return a, nil
}

// Attach is the window's Update, which publishes work done off its thread.
// The tab the store restored opens its connection now, so it is ready when
// the workspace needs it.
func (a *App) Attach(upd Update) {
	a.upd = upd
	a.RescanAll()
	if t, ok := a.ActiveTab(); ok {
		a.ensureTabConnected(t)
	}
	// The folders are read by now; the row waits for the scan to list it.
	a.RevealActiveFile()
}

// Close ends every session and closes the app's database, on quit.
func (a *App) Close() {
	if a.files.filterTimer != nil {
		a.files.filterTimer.Stop()
	}
	if a.tree.filterTimer != nil {
		a.tree.filterTimer.Stop()
	}
	a.stopFind()
	a.flushAutosaves()
	// Writes still waiting out their delay happen now, before the store
	// closes, and later ones are dropped.
	a.saves.flush()
	a.pl.CloseAll()
	a.rd.CloseAll()
	a.db.Close()
}

// Toast queues a message for the view's next frame.
func (a *App) toast(msg string) { a.toasts = append(a.toasts, Toast{Message: msg}) }

// Toast queues a message from the view, which shows it next frame.
func (a *App) Toast(msg string) { a.toast(msg) }

func (a *App) toastAction(msg, action string, run func()) {
	a.toasts = append(a.toasts, Toast{Message: msg, Action: action, Run: run})
}

// TakeToasts hands the queued messages to the view, which shows them once.
func (a *App) TakeToasts() []Toast {
	t := a.toasts
	a.toasts = nil
	return t
}

// Sync saves what the view changed since the last frame. Values bound to a
// control change after the frame that built it, so the app compares rather
// than hooking every control.
func (a *App) Sync() {
	if a.ui != a.savedUI {
		a.savedUI = a.ui
		ui := a.ui
		a.saves.later(settingTheme, func() {
			if err := a.db.SetSetting(a.ctx, settingTheme, ui.Theme); err != nil {
				a.upd(func() { a.toast("Could not save the theme: " + err.Error()) })
			}
		})
		a.saves.later(settingFont, func() {
			if err := a.db.SetSetting(a.ctx, settingFont, ui.Font); err != nil {
				a.upd(func() { a.toast("Could not save the fonts: " + err.Error()) })
			}
		})
		a.saves.later(settingScale, func() {
			if err := a.db.SetSetting(a.ctx, settingScale, ui.Scale); err != nil {
				a.upd(func() { a.toast("Could not save the UI size: " + err.Error()) })
			}
		})
		l := layout{a.ui.SidebarW, a.ui.EditorPct, a.ui.HideSidebar, a.ui.FilesW, a.ui.HideFiles}
		a.saves.later(settingLayout, func() {
			if err := a.db.SetSetting(a.ctx, settingLayout, l); err != nil {
				a.upd(func() { a.toast("Could not save the window layout: " + err.Error()) })
			}
		})
	}
	if active := a.tabs.activeID(); !slices.Equal(a.tabs.Items, a.savedTabs) || active != a.savedActive {
		a.snapshotTabs()
		saved := savedTabs{Tabs: slices.Clone(a.tabs.Items), ActiveTabID: active}
		a.saves.later(settingTabs, func() {
			if err := a.db.SetSetting(a.ctx, settingTabs, saved); err != nil {
				a.upd(func() { a.toast("Could not save the tabs: " + err.Error()) })
			}
		})
	}
}

func (a *App) snapshotTabs() {
	a.savedTabs = slices.Clone(a.tabs.Items)
	a.savedActive = a.tabs.activeID()
}

// UI returns the window settings, which the view binds and edits in place.
func (a *App) UI() *UI { return &a.ui }

// Profiles lists the saved connections in their order.
func (a *App) Profiles() []model.Profile { return a.profiles }

// Profile finds a saved connection.
func (a *App) Profile(id string) (model.Profile, bool) {
	i := slices.IndexFunc(a.profiles, func(p model.Profile) bool { return p.ID == id })
	if i < 0 {
		return model.Profile{}, false
	}
	return a.profiles[i], true
}

// SaveProfile adds or replaces a profile and starts connecting it, as
// recall's dialog does: the profile is saved even when the connect fails.
func (a *App) SaveProfile(p model.Profile, password string) error {
	return a.saveProfile(p, password, true)
}

// saveProfile is SaveProfile; writeSecret false leaves the keychain item as
// it is, for a form that never learned the saved password.
func (a *App) saveProfile(p model.Profile, password string, writeSecret bool) error {
	if p.Name == "" {
		p.Name = p.Host
	}
	i := slices.IndexFunc(a.profiles, func(x model.Profile) bool { return x.ID == p.ID })
	if i < 0 {
		a.profiles = append(a.profiles, p)
	} else {
		a.profiles[i] = p
	}
	if err := a.db.SaveConnections(a.ctx, a.profiles); err != nil {
		return err
	}
	c := a.conn(p.ID)
	c.setPassword(password)
	if writeSecret {
		go a.savePassword(p, password)
	}
	a.dropConn(p.ID)
	a.bump()
	a.Reconnect(p.ID)
	return nil
}

// savePassword writes or forgets the keychain item of p; the first read of
// one recall created may ask the user for permission, which the dialog
// cannot wait on.
func (a *App) savePassword(p model.Profile, password string) {
	var err error
	if p.SavePassword {
		err = secret.Save(p.ID, p.Username, password)
	} else {
		err = secret.Remove(p.ID, p.Username)
	}
	if err != nil {
		a.upd(func() { a.toast("Could not save the password: " + err.Error()) })
	}
}

// SetHiddenDatabases replaces the databases the sidebar leaves out, which
// the dialog writes through on every toggle.
func (a *App) SetHiddenDatabases(id string, hidden []string) error {
	i := slices.IndexFunc(a.profiles, func(p model.Profile) bool { return p.ID == id })
	if i < 0 {
		return nil
	}
	a.profiles[i].HiddenDatabases = hidden
	if err := a.db.SaveConnections(a.ctx, a.profiles); err != nil {
		return err
	}
	a.dropConn(id)
	a.refreshQuick(id)
	a.bump()
	return nil
}

// The saver debounces writes per key, so a tab's SQL being typed writes once
// when typing pauses.
type saver struct {
	mu      sync.Mutex
	seq     map[string]int
	stop    map[string]*time.Timer
	pending map[string]func()
	closed  bool
}

func newSaver() *saver {
	return &saver{seq: map[string]int{}, stop: map[string]*time.Timer{}, pending: map[string]func(){}}
}

// flush runs the writes still waiting and refuses new ones.
func (s *saver) flush() {
	s.mu.Lock()
	s.closed = true
	var fns []func()
	for key, fn := range s.pending {
		fns = append(fns, fn)
		s.stop[key].Stop()
	}
	clear(s.pending)
	s.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

func (s *saver) later(key string, fn func()) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.pending[key] = fn
	s.seq[key]++
	seq := s.seq[key]
	if t := s.stop[key]; t != nil {
		t.Stop()
	}
	s.stop[key] = time.AfterFunc(saveDelay, func() {
		s.mu.Lock()
		if s.seq[key] != seq {
			s.mu.Unlock()
			return
		}
		delete(s.stop, key)
		delete(s.pending, key)
		s.mu.Unlock()
		fn()
	})
	s.mu.Unlock()
}
