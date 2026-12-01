package tui

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"

	"xray-runner/internal/updater"
)

// The update screen (task #8): reached from the subscription list, it downloads
// a fresh xray core or the geo databases from the official XTLS repo and swaps
// them in atomically, verifying the SHA-256 of the core before installing.

type updateStage int

const (
	updMenu     updateStage = iota // pick core / geo / back
	updReleases                    // pick which core version to install
	updWorking                     // fetching or installing; async in flight
	updDone                        // show the result
)

type updateKind int

const (
	kindCore updateKind = iota
	kindGeo
)

type releasesMsg struct {
	releases []updater.Release
	err      error
}
type geoReleaseMsg struct {
	release updater.Release
	err     error
}
type installedMsg struct{ err error }

// The installers, as variables for tests.
var (
	installReleaseGeo = updater.InstallReleaseGeo
	installCoreBinary = updater.InstallCore
)

// opGuard lets the screen's closing wait for the installs it started. Bubble
// Tea runs a command on its own goroutine and may not have started it, or may
// still be running it, when the program returns, so a bare WaitGroup would
// either hang on a command that never starts or let one start after the wait.
type opGuard struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

// start registers an operation and reports whether it may run; after
// closeAndWait it may not.
func (g *opGuard) start() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.wg.Add(1)
	return true
}

// done ends an operation start allowed.
func (g *opGuard) done() { g.wg.Done() }

// closeAndWait refuses any further start and waits for the operations that
// already started.
func (g *opGuard) closeAndWait() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.wg.Wait()
}

type updateModel struct {
	ctx      context.Context
	ops      *opGuard // installs in flight; closed when the screen returns
	xrayPath string
	dir      string
	// foreign is a core that is not the program's own (xray.Bundled): found on
	// PATH, it is updated the way it was installed, not by this screen (H05).
	foreign   bool
	installed string // current core version number, e.g. "26.6.27" ("" if unknown)
	geoDate   string // geoip.dat modification date, e.g. "2026-07-16" ("" if unknown)

	stage      updateStage
	kind       updateKind
	cursor     int
	pendingTag string            // core release tag being installed, for the header refresh
	geoTag     string            // geo release tag being installed, remembered once it lands
	releases   []updater.Release // core releases carrying an asset for this platform
	status     string
	err        error
	width      int
	height     int
	spinner    spinner.Model
}

var updateMenu = []string{"Обновить ядро xray", "Обновить гео-базы"}

// RunUpdate shows the update screen. xrayPath is the core binary; the geo
// databases live next to it. installed is the currently-running core version
// (empty if it could not be determined), shown so the user knows what they are
// updating from. bundled says whether that core is the program's own; one that
// is not is left alone, databases included.
//
// When the screen closes, an install still running is cancelled and waited for,
// and none starts after that: RunUpdate returns only once nothing it started is
// still changing files.
func RunUpdate(ctx context.Context, xrayPath, installed string, bundled bool) error {
	dir := filepath.Dir(xrayPath)
	sp := newSpinner()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ops := &opGuard{}
	m := updateModel{ctx: ctx, ops: ops, xrayPath: xrayPath, dir: dir, foreign: !bundled, installed: installed, geoDate: geoDate(dir), spinner: sp}
	_, err := runScreen(m)
	cancel()
	ops.closeAndWait()
	return err
}

// geoDate is the modification date of geoip.dat next to the core — the closest
// thing to a geo-database version we have. Empty when the file is missing.
func geoDate(dir string) string {
	fi, err := os.Stat(filepath.Join(dir, "geoip.dat"))
	if err != nil {
		return ""
	}
	return fi.ModTime().Format("2006-01-02")
}

func (m updateModel) Init() tea.Cmd { return m.spinner.Tick }

// fail ends the screen on err and puts it in the log too, so a failure survives
// the keypress that closes the screen. A nil err is the success path.
func (m *updateModel) fail(err error) {
	m.stage = updDone
	m.err = err
	if err != nil {
		slog.Error("обновление не выполнено", "kind", m.kind, "error", err)
	}
}

func (m updateModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, onResize()
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	case releasesMsg:
		return m.onReleases(msg)
	case geoReleaseMsg:
		return m.onGeoRelease(msg)
	case installedMsg:
		m.fail(msg.err)
		m.status = ""
		if msg.err == nil {
			// Refresh the header so it reflects what we just installed instead of
			// the values captured when the screen opened — otherwise the old core
			// version / geo date lingers until the user leaves and re-enters.
			switch m.kind {
			case kindCore:
				m.installed = strings.TrimPrefix(strings.ToLower(m.pendingTag), "v")
			case kindGeo:
				m.geoDate = geoDate(m.dir)
				updater.MarkGeoInstalled(m.geoTag)
			}
		}
		return m, nil
	case tea.KeyMsg:
		return m.updateKey(msg)
	}
	return m, nil
}

// onReleases handles the core-version list: keep only releases with a build for
// this platform and let the user pick one.
func (m updateModel) onReleases(msg releasesMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.fail(msg.err)
		return m, nil
	}
	var withCore []updater.Release
	for _, r := range msg.releases {
		if _, ok := updater.CoreAsset(r); ok {
			withCore = append(withCore, r)
		}
	}
	if len(withCore) == 0 {
		m.fail(fmt.Errorf("в последних релизах нет сборки ядра под вашу ОС/архитектуру"))
		return m, nil
	}
	m.releases = updater.TrimToLatestStable(withCore)
	m.cursor = 0
	m.stage = updReleases
	return m, nil
}

// onGeoRelease installs the geo databases straight from the latest geo release.
func (m updateModel) onGeoRelease(msg geoReleaseMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.fail(msg.err)
		return m, nil
	}
	ip, site, ok := updater.GeoAssets(msg.release)
	if !ok {
		m.fail(fmt.Errorf("в последнем релизе гео-баз нет geoip-full.dat/geosite.dat"))
		return m, nil
	}
	// Task #4: the same release is already on disk — re-entering the screen and
	// hitting → again must not re-download it.
	if updater.GeoInstalled(msg.release.Tag) {
		m.stage = updDone
		m.status = "Гео-базы уже актуальны"
		return m, nil
	}
	m.geoTag = msg.release.Tag
	m.stage = updWorking
	m.status = "Скачивание гео-баз…"
	return m, m.installGeo(ip, site)
}

func (m updateModel) updateKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	if key.Type == tea.KeyCtrlC {
		return m, tea.Quit
	}

	switch m.stage {
	case updMenu:
		return m.keyMenu(key)
	case updReleases:
		return m.keyReleases(key)
	case updDone:
		// Any key returns to the update menu, ← included: it means "one step back"
		// everywhere else, and quitting the whole screen on it dropped the user all
		// the way out to the subscription list. Only q leaves.
		if s := key.String(); s == "q" || s == "й" {
			return m, tea.Quit
		}
		m.stage = updMenu
		m.status = ""
		m.err = nil
		return m, nil
	case updWorking:
		// Ignore input while a download is in flight.
		return m, nil
	}
	return m, nil
}

func (m updateModel) keyMenu(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "esc", "left", "q", "й":
		return m, tea.Quit
	case "up", "k", "л":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j", "о":
		if m.cursor < len(updateMenu)-1 {
			m.cursor++
		}
	case "enter", "right":
		if m.foreign {
			m.fail(fmt.Errorf("ядро найдено в %s — это не папка программы (его, скорее всего, поставил пакетный менеджер). "+
				"Программа обновляет только своё ядро и его гео-базы: рядом с собой или в bin/. Обновите это ядро тем же способом, каким его ставили", m.dir))
			return m, nil
		}
		switch m.cursor {
		case 0:
			m.kind = kindCore
			m.stage = updWorking
			m.status = "Получение списка релизов…"
			return m, m.fetchReleases()
		case 1:
			m.kind = kindGeo
			m.stage = updWorking
			m.status = "Получение свежих гео-баз…"
			return m, m.fetchGeoRelease()
		}
	}
	return m, nil
}

func (m updateModel) keyReleases(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "esc", "left":
		m.stage = updMenu
		return m, nil
	case "q", "й":
		return m, tea.Quit
	case "up", "k", "л":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j", "о":
		if m.cursor < len(m.releases)-1 {
			m.cursor++
		}
	case "enter", "right":
		r := m.releases[m.cursor]
		// Task #4: this version is already running — downloading it again would
		// swap the binary for a copy of itself.
		if updater.SameVersion(r.Tag, m.installed) {
			m.stage = updDone
			m.status = "Это ядро уже установлено"
			return m, nil
		}
		a, _ := updater.CoreAsset(r)
		m.pendingTag = r.Tag
		m.stage = updWorking
		m.status = fmt.Sprintf("Скачивание и установка %s…", a.Name)
		return m, m.installCore(a)
	}
	return m, nil
}

func (m updateModel) fetchReleases() tea.Cmd {
	ctx := m.ctx
	return func() tea.Msg {
		rels, err := updater.FetchReleases(ctx, 20)
		return releasesMsg{releases: rels, err: err}
	}
}

func (m updateModel) fetchGeoRelease() tea.Cmd {
	ctx := m.ctx
	return func() tea.Msg {
		r, err := updater.FetchLatestGeoRelease(ctx)
		return geoReleaseMsg{release: r, err: err}
	}
}

func (m updateModel) installCore(a updater.Asset) tea.Cmd {
	ctx, ops, path := m.ctx, m.ops, m.xrayPath
	return func() tea.Msg {
		if !ops.start() {
			return installedMsg{err: context.Canceled}
		}
		defer ops.done()
		return installedMsg{err: installCoreBinary(ctx, a, path)}
	}
}

func (m updateModel) installGeo(geoip, geosite updater.Asset) tea.Cmd {
	ctx, ops, dir := m.ctx, m.ops, m.dir
	return func() tea.Msg {
		if !ops.start() {
			return installedMsg{err: context.Canceled}
		}
		defer ops.done()
		return installedMsg{err: installReleaseGeo(ctx, geoip, geosite, dir)}
	}
}

// releaseNote builds the styled "(последняя, стабильная)" style suffix shown next
// to a version tag. stableIdx is the index of the newest stable release (-1 if
// none). The suffix is empty when a release carries no note.
func releaseNote(i, stableIdx int, r updater.Release) string {
	var notes []string
	if i == 0 {
		notes = append(notes, "последняя")
	}
	if i == stableIdx {
		notes = append(notes, "стабильная")
	}
	if r.Prerelease {
		notes = append(notes, "pre-release")
	}
	if len(notes) == 0 {
		return ""
	}
	text := "  (" + strings.Join(notes, ", ") + ")"
	switch {
	case r.Prerelease:
		return warnStyle.Render(text)
	case i == stableIdx:
		return okStyle.Render(text)
	default:
		return dimStyle.Render(text)
	}
}

func (m updateModel) View() string {
	var b strings.Builder
	b.WriteString(titleStyle.Render("  Обновление") + "\n")
	cur := m.installed
	if cur == "" {
		cur = "неизвестно"
	}
	geo := m.geoDate
	if geo == "" {
		geo = "неизвестно"
	}
	b.WriteString("  " + dimStyle.Render("Текущее ядро: ") + textStyle.Render(cur) + "\n")
	b.WriteString("  " + dimStyle.Render("Гео-базы: ") + textStyle.Render(geo) + "\n\n")

	switch m.stage {
	case updMenu:
		for i, item := range updateMenu {
			cursor := "  "
			line := textStyle.Render(item)
			if i == m.cursor {
				cursor = cursorStyle.Render("▸ ")
				line = selectedStyle.Render(item)
			}
			b.WriteString("  " + cursor + line + "\n")
		}
		b.WriteString(legend(m.width, "  ↑/↓ выбор · → выбрать · ← назад"))

	case updReleases:
		b.WriteString(dimStyle.Render("  Выберите версию ядра:") + "\n\n")
		stableIdx := -1
		for i, r := range m.releases {
			if !r.Prerelease {
				stableIdx = i
				break
			}
		}

		keys := "  ↑/↓ выбор · → установить · ← назад"
		// L-3: fit the list into the terminal like the other list screens do,
		// reserving the fixed chrome: title(1) + header(2) + prompt(2) + legend +
		// the two scroll indicator lines.
		budget := len(m.releases)
		if m.height > 0 {
			if budget = m.height - (1 + 2 + 2 + legendHeight(m.width, keys) + 2); budget < 1 {
				budget = 1
			}
		}
		start, end, above, below := window(len(m.releases), m.cursor, budget)

		b.WriteString(moreUp(above))
		for i := start; i < end; i++ {
			r := m.releases[i]
			cursor := "  "
			tag := textStyle.Render(r.Tag)
			if i == m.cursor {
				cursor = cursorStyle.Render("▸ ")
				tag = selectedStyle.Render(r.Tag)
			}
			note := releaseNote(i, stableIdx, r)
			if updater.SameVersion(r.Tag, m.installed) {
				note += okStyle.Render("  (установлено)")
			}
			b.WriteString("  " + cursor + clip(tag+note, m.width-4) + "\n")
		}
		b.WriteString(moreDown(below))
		b.WriteString(legend(m.width, keys))

	case updWorking:
		b.WriteString("  " + m.spinner.View() + " " + dimStyle.Render(m.status) + "\n")
		b.WriteString(legend(m.width, "  подождите…"))

	case updDone:
		switch {
		case m.err != nil:
			b.WriteString("  " + errStyle.Render(m.err.Error()) + "\n")
		case m.status != "":
			// Nothing was downloaded — say why instead of claiming an install.
			b.WriteString("  " + okStyle.Render(m.status) + "\n")
		default:
			b.WriteString("  " + okStyle.Render("Готово") + "\n")
		}
		b.WriteString(legend(m.width, "  любая клавиша назад в меню · q выход"))
	}

	return b.String()
}
