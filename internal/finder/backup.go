package finder

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/view"
)

type backupRestoreOpts struct {
	conflict    backup.ConflictPolicy
	dirOverride string
	toHarness   string
}

func defaultBackupRestoreOpts() backupRestoreOpts {
	return backupRestoreOpts{conflict: backup.ConflictSkip}
}

func (o backupRestoreOpts) summary() string {
	text := fmt.Sprintf("conflict=%s", o.conflict)
	if o.dirOverride != "" {
		text += " dir=" + o.dirOverride
	}
	if o.toHarness != "" {
		text += " to=" + o.toHarness
	}
	return text
}

func (o *backupRestoreOpts) handleRune(p *backupExplorer, r rune) bool {
	switch r {
	case 'o':
		o.conflict = nextConflictPolicy(o.conflict)
	case 'd':
		if v, ok := p.promptBackupText("Override destination dir (blank for original)", o.dirOverride); ok {
			o.dirOverride = strings.TrimSpace(v)
		}
	case 'h':
		if v, ok := p.promptBackupText("Target harness override (blank for original)", o.toHarness); ok {
			o.toHarness = strings.TrimSpace(v)
		}
	default:
		return false
	}
	return true
}

func toggleAllMatchedKeys[T any](items []T, matches []int, selected map[string]bool, keyFn func(T) string) {
	allOn := len(matches) > 0
	for _, idx := range matches {
		if !selected[keyFn(items[idx])] {
			allOn = false
			break
		}
	}
	for _, idx := range matches {
		selected[keyFn(items[idx])] = !allOn
	}
}

func countSelectedKeys[T any](items []T, selected map[string]bool, keyFn func(T) string) int {
	n := 0
	for _, it := range items {
		if selected[keyFn(it)] {
			n++
		}
	}
	return n
}

// BrowseBackups launches the standalone TUI Backup Explorer for `ax backup browse`.
func BrowseBackups(cfg config.Config, initialTarget string) error {
	sc, err := openScreen()
	if err != nil {
		return err
	}
	defer sc.close()
	sc.setMouse(cfg.Mouse == nil || *cfg.Mouse)
	p := &picker{View: View{Config: cfg}, sc: sc}
	p.openBackupExplorer(initialTarget)
	return nil
}

func (p *picker) backupBodyRows() int {
	if p.sc == nil {
		return 12
	}
	return max(3, min(14, p.sc.rows-12))
}

func (p *picker) backupOverlay(box []string) []string {
	if p.sc == nil {
		return box
	}
	if len(p.Sessions) == 0 && len(p.matches) == 0 && p.mx == nil {
		return composite(make([]string, p.sc.rows), box, p.sc.rows, p.sc.cols)
	}
	return p.overlay(box)
}

type backupExplorer struct {
	*picker
	changed bool
}

// The modal can outlive a config edit. Never reinterpret a removed name as
// a local path, or act on a different store than the one the user browsed.
func (p *backupExplorer) operations(target string) (service.Backups, error) {
	cfg, err := config.Load()
	if err != nil {
		return service.Backups{}, err
	}
	before, _ := p.Config.BackupByName(target)
	now, _ := cfg.BackupByName(target)
	if before != now {
		return service.Backups{}, fmt.Errorf("backup location changed; reopen the explorer")
	}
	return service.Backups{Config: cfg, OnRestore: func() { p.changed = true }}, nil
}

func (p *picker) openBackupExplorer(initialTarget string) {
	if p.sc == nil {
		p.notice = "Backup explorer requires an interactive terminal"
		return
	}
	cfg, err := config.Load()
	if err != nil {
		p.notice = err.Error()
		return
	}
	p.Config.Backups = cfg.Backups
	explorer := backupExplorer{picker: p}
	explorer.browse(initialTarget)
	if explorer.changed && p.Reindex != nil {
		// One full refresh on return, including merged restores. A background
		// scan from before the modal must not replace the newly indexed rows.
		if p.reindexInFlight {
			p.reindexReady = make(chan HostUpdate, 1)
			p.reindexInFlight = false
		}
		scan := p.reindexTask()
		p.applyReindex(scan())
	}
}

func (p *backupExplorer) runBackupSelectEvent(e ev, opts *backupRestoreOpts, curKey string, selected map[string]bool, toggleAll func(), preview func(), restore func() string) (notice string, closeModal, handled bool) {
	toggle := func() {
		if curKey != "" {
			selected[curKey] = !selected[curKey]
		}
	}
	switch e.t {
	case evCtrlC, evEsc:
		return "", true, true
	case evEnter:
		return restore(), false, true
	case evAction:
		switch e.r {
		case 't':
			toggle()
			return "", false, true
		case 'r':
			return restore(), false, true
		case 'q':
			return "", true, true
		}
	case evRune:
		if opts.handleRune(p, e.r) {
			return "", false, true
		}
		switch e.r {
		case ' ':
			toggle()
		case 'a':
			toggleAll()
		case 'c':
			clear(selected)
		case 'p':
			preview()
		case 'R':
			return restore(), false, true
		case 'q':
			return "", true, true
		default:
			return "", false, false
		}
		return "", false, true
	}
	return "", false, false
}

func (p *backupExplorer) browse(initialTarget string) {
	target := strings.TrimSpace(initialTarget)
	if target == "" && len(p.Config.Backups) > 0 {
		target = p.Config.Backups[0].Name
	}
	if target == "" {
		var ok bool
		target, ok = p.promptBackupText("Backup location (path, file://, s3://, sftp://)", "")
		if !ok || strings.TrimSpace(target) == "" {
			return
		}
	}

	ctx := context.Background()
	mergedMode := false
	query, notice, locLabel, loadErr := "", "", "", ""
	menu := &menuState{filter: backupFilterMode(p.Config.PopupVimOn())}
	defer menu.stopHold()

	var entries []backup.BackupEntry
	var mergedRows []backup.MergedSession

	reload := func() {
		loadErr = ""
		ops, err := p.operations(target)
		if err != nil {
			loadErr, entries, mergedRows = err.Error(), nil, nil
			return
		}
		if mergedMode {
			rows, loc, err := backup.InspectMerged(ctx, ops.Config, target, backup.FilterOptions{})
			locLabel = cmp.Or(loc, target)
			if err != nil {
				loadErr, mergedRows = err.Error(), nil
				return
			}
			mergedRows = rows
			return
		}
		list, loc, err := backup.List(ctx, ops.Config, target, "", time.Time{}, true)
		locLabel = cmp.Or(loc, target)
		if err != nil {
			loadErr, entries = err.Error(), nil
			return
		}
		entries = list
	}
	reload()

	selectedMerged := map[string]bool{}
	opts := defaultBackupRestoreOpts()
	switchMode := func(nextMerged bool) {
		mergedMode = nextMerged
		query, menu.cursor, menu.top = "", 0, 0
		reload()
	}
	switchLocation := func(clearSelection bool) {
		if next, ok := p.pickBackupLocation(target); ok {
			target = next
			query, menu.cursor, menu.top = "", 0, 0
			if clearSelection {
				clear(selectedMerged)
			}
			reload()
		}
	}
	createBackup := func() {
		ops, err := p.operations(target)
		if err != nil {
			notice = err.Error()
			return
		}
		if res, err := ops.Create(ctx, backup.CreateOptions{Target: target}); err != nil {
			notice = "backup failed: " + err.Error()
		} else {
			notice = backupCreatedNotice(res)
			reload()
		}
	}

	for {
		bodyRows := p.backupBodyRows()
		if mergedMode {
			matches := matchMergedSessions(mergedRows, query)
			menu.viewport(len(matches), bodyRows)
			p.sc.render(p.backupOverlay(p.backupMergedBox(locLabel, mergedRows, matches, selectedMerged, opts, query, cmp.Or(loadErr, notice), menu)))
			e, handled := menu.nextFiltered(p.sc, len(matches), ev{t: evAction, r: 't'})
			notice = ""
			if handled || menu.handleFilterModalKey(&query, e) {
				continue
			}
			curIdx := menu.matchIndex(matches)
			curKey := ""
			if curIdx >= 0 {
				curKey = mergedKey(mergedRows[curIdx])
			}
			msg, closeModal, done := p.runBackupSelectEvent(e, &opts, curKey, selectedMerged,
				func() { toggleAllMatchedKeys(mergedRows, matches, selectedMerged, mergedKey) },
				func() {
					if curIdx >= 0 {
						row := mergedRows[curIdx]
						p.previewBackupSession(ctx, target, row.BackupName, row.Summary.SessionID)
					}
				},
				func() string {
					return p.restoreSelectedMerged(ctx, target, mergedRows, matches, curIdx, selectedMerged, opts)
				})
			notice = msg
			if closeModal {
				return
			}
			if !done {
				switch {
				case (e.t == evAction || e.t == evRune) && e.r == 'm':
					switchMode(false)
				case e.t == evAction && e.r == 'l' || e.t == evRune && e.r == 'L':
					switchLocation(true)
				}
			}
			continue
		}

		// Level 1: Backups list in the active location.
		matches := matchBackupEntries(entries, query)
		menu.viewport(len(matches), bodyRows)
		p.sc.render(p.backupOverlay(p.backupListBox(locLabel, entries, matches, query, cmp.Or(loadErr, notice), menu)))
		e, handled := menu.nextFiltered(p.sc, len(matches), ev{t: evEnter})
		notice = ""
		if handled || menu.handleFilterModalKey(&query, e) {
			continue
		}
		curIdx := menu.matchIndex(matches)
		switch {
		case e.t == evCtrlC || e.t == evEsc || (e.t == evAction || e.t == evRune) && e.r == 'q':
			return
		case e.t == evEnter && curIdx >= 0:
			if msg := p.openBackupArchiveSessions(ctx, target, entries[curIdx]); msg != "" {
				notice = msg
			}
		case (e.t == evAction && e.r == 'r' || e.t == evRune && e.r == 'R') && curIdx >= 0:
			notice = p.restoreFullArchive(ctx, target, entries[curIdx].Object.Name)
		case (e.t == evAction || e.t == evRune) && e.r == 'm':
			switchMode(true)
		case e.t == evAction && e.r == 'l' || e.t == evRune && e.r == 'L':
			switchLocation(false)
		case (e.t == evAction || e.t == evRune) && e.r == 'n':
			createBackup()
		case e.t == evRune && e.r == 'v' && curIdx >= 0:
			ops, err := p.operations(target)
			if err != nil {
				notice = err.Error()
			} else if vr, _, err := ops.Verify(ctx, entries[curIdx].Object.Name, target, nil); err != nil {
				notice = "verify error: " + err.Error()
			} else if vr.OK {
				notice = fmt.Sprintf("verify ok: %d/%d sessions valid", vr.Verified, vr.SessionCount)
			} else {
				notice = fmt.Sprintf("verify FAILED: %d errors", len(vr.Errors))
			}
		}
	}
}

func (p *backupExplorer) openBackupArchiveSessions(ctx context.Context, fromTarget string, entry backup.BackupEntry) string {
	ops, err := p.operations(fromTarget)
	if err != nil {
		return err.Error()
	}
	manifest, _, err := backup.Inspect(ctx, ops.Config, entry.Object.Name, fromTarget, backup.FilterOptions{}, nil)
	if err != nil {
		return "inspect failed: " + err.Error()
	}
	selected := map[string]bool{}
	opts := defaultBackupRestoreOpts()
	query, notice := "", ""
	menu := &menuState{filter: backupFilterMode(p.Config.PopupVimOn())}
	defer menu.stopHold()

	for {
		matches := matchSessionSummaries(manifest.Sessions, query)
		menu.viewport(len(matches), p.backupBodyRows())
		p.sc.render(p.backupOverlay(p.backupSessionsBox(entry.Object.Name, manifest, matches, selected, opts, query, notice, menu)))
		e, handled := menu.nextFiltered(p.sc, len(matches), ev{t: evAction, r: 't'})
		notice = ""
		if handled || menu.handleFilterModalKey(&query, e) {
			continue
		}
		curIdx := menu.matchIndex(matches)
		curKey := ""
		if curIdx >= 0 {
			curKey = manifest.Sessions[curIdx].SessionID
		}
		msg, closeModal, done := p.runBackupSelectEvent(e, &opts, curKey, selected,
			func() {
				toggleAllMatchedKeys(manifest.Sessions, matches, selected, func(s backup.SessionSummary) string { return s.SessionID })
			},
			func() {
				if curIdx >= 0 {
					p.previewBackupSession(ctx, fromTarget, entry.Object.Name, manifest.Sessions[curIdx].SessionID)
				}
			},
			func() string {
				return p.restoreFromArchive(ctx, fromTarget, entry.Object.Name, manifest.Sessions, curIdx, selected, opts, false)
			})
		notice = msg
		if closeModal {
			return ""
		}
		if !done && e.t == evAction && e.r == 'A' {
			notice = p.restoreFromArchive(ctx, fromTarget, entry.Object.Name, manifest.Sessions, curIdx, selected, opts, true)
		}
	}
}

func backupCreatedNotice(res backup.CreateResult) string {
	if len(res.Warnings) > 0 {
		label := "warning"
		if res.Partial {
			label = "PARTIAL"
		}
		return fmt.Sprintf("%s: %s (%d warnings, %d saved)", label, res.Warnings[0], len(res.Warnings), res.SessionCount)
	}
	return fmt.Sprintf("created %s (%d sessions)", res.Filename, res.SessionCount)
}

func (p *backupExplorer) restoreFullArchive(ctx context.Context, fromTarget, archiveName string) string {
	ops, err := p.operations(fromTarget)
	if err != nil {
		return err.Error()
	}
	res, err := ops.Restore(ctx, backup.RestoreOptions{
		From:       fromTarget,
		ArchiveRef: archiveName,
		All:        true,
		Conflict:   backup.ConflictSkip,
	})
	if err != nil {
		return "restore failed: " + err.Error()
	}
	return fmt.Sprintf("restored=%d forked=%d skipped=%d errors=%d", res.Restored, res.Forked, res.Skipped, res.Errors)
}

func formatBackupRestoreSummary(restored, forked, overwritten, skipped, errs int) string {
	return fmt.Sprintf("restored=%d forked=%d overwritten=%d skipped=%d errors=%d",
		restored, forked, overwritten, skipped, errs)
}

func selectedOrCurrent[T any](items []T, curIdx int, selected map[string]bool, keyFn func(T) string) []T {
	var out []T
	for _, it := range items {
		if selected[keyFn(it)] {
			out = append(out, it)
		}
	}
	if len(out) == 0 && curIdx >= 0 && curIdx < len(items) {
		out = append(out, items[curIdx])
	}
	return out
}

func (o backupRestoreOpts) toRestoreOptions(fromTarget, archiveName string, sessions []string, all bool) backup.RestoreOptions {
	return backup.RestoreOptions{
		From:          fromTarget,
		ArchiveRef:    archiveName,
		All:           all,
		Filter:        backup.FilterOptions{Sessions: sessions},
		TargetHarness: o.toHarness,
		DirOverride:   o.dirOverride,
		Conflict:      o.conflict,
	}
}

func (p *backupExplorer) restoreFromArchive(ctx context.Context, fromTarget, archiveName string, all []backup.SessionSummary, curIdx int, selected map[string]bool, prefs backupRestoreOpts, restoreAll bool) string {
	var ids []string
	if !restoreAll {
		picked := selectedOrCurrent(all, curIdx, selected, func(s backup.SessionSummary) string { return s.SessionID })
		if len(picked) == 0 {
			return "select at least one session"
		}
		ids = make([]string, len(picked))
		for i, s := range picked {
			ids[i] = s.SessionID
		}
	}
	ops, err := p.operations(fromTarget)
	if err != nil {
		return err.Error()
	}
	res, err := ops.Restore(ctx, prefs.toRestoreOptions(fromTarget, archiveName, ids, restoreAll))
	if err != nil {
		return "restore failed: " + err.Error()
	}
	return formatBackupRestoreSummary(res.Restored, res.Forked, res.Overwritten, res.Skipped, res.Errors)
}

func (p *backupExplorer) restoreSelectedMerged(ctx context.Context, fromTarget string, rows []backup.MergedSession, matches []int, curIdx int, selected map[string]bool, prefs backupRestoreOpts) string {
	picked := selectedOrCurrent(rows, curIdx, selected, mergedKey)
	if len(picked) == 0 {
		return "select at least one session"
	}
	byArchive := map[string][]string{}
	for _, r := range picked {
		byArchive[r.BackupName] = append(byArchive[r.BackupName], r.Summary.SessionID)
	}
	ops, err := p.operations(fromTarget)
	if err != nil {
		return err.Error()
	}
	var restored, forked, overwritten, skipped, errs int
	for arch, ids := range byArchive {
		res, err := ops.Restore(ctx, prefs.toRestoreOptions(fromTarget, arch, ids, false))
		if err != nil {
			errs += len(ids)
			continue
		}
		restored += res.Restored
		forked += res.Forked
		overwritten += res.Overwritten
		skipped += res.Skipped
		errs += res.Errors
	}
	return formatBackupRestoreSummary(restored, forked, overwritten, skipped, errs)
}

func (p *backupExplorer) previewBackupSession(ctx context.Context, fromTarget, archiveName, sessionID string) {
	ops, err := p.operations(fromTarget)
	if err != nil {
		return
	}
	rec, _, err := backup.ReadSessionRecord(ctx, ops.Config, archiveName, fromTarget, sessionID, nil)
	if err != nil {
		return
	}
	lines := []string{
		fmt.Sprintf("Session: %s (%s · %s)", rec.Origin.SessionID, rec.Origin.Harness, rec.Origin.Hostname),
		fmt.Sprintf("Dir:     %s", rec.Origin.Dir),
	}
	if rec.Meta.Name != "" {
		lines = append(lines, fmt.Sprintf("Name:    %s", rec.Meta.Name))
	}
	lines = append(lines, strings.Repeat("─", 48))
	for _, m := range rec.Messages {
		var parts []string
		for _, pt := range m.Parts {
			switch pt.Kind {
			case "text":
				parts = append(parts, pt.Text)
			case "call":
				parts = append(parts, fmt.Sprintf("[tool:%s]", pt.Name))
			case "image":
				parts = append(parts, fmt.Sprintf("[image:%s]", pt.MIME))
			}
		}
		header := fmt.Sprintf("[%s]", m.Role)
		if m.Model != "" {
			header += " " + m.Model
		}
		lines = append(lines, view.ANSI("1;36", header))
		for _, ln := range strings.Split(strings.Join(parts, "\n"), "\n") {
			lines = append(lines, "  "+ln)
		}
	}
	top := 0
	for {
		maxW := min(88, max(44, p.sc.cols-6))
		bodyRows := max(5, p.sc.rows-8)
		top = clamp(top, 0, max(0, len(lines)-bodyRows))
		end := min(len(lines), top+bodyRows)
		body := make([]string, 0, end-top)
		for _, ln := range lines[top:end] {
			body = append(body, view.Clip(ln, maxW))
		}
		heading := []string{view.ANSI("1;36", view.Clip("≡ Backup session preview · "+cmp.Or(rec.Meta.Name, rec.Summary.Title, rec.Origin.SessionID), maxW))}
		footer := []string{view.ANSI("2", view.Clip("j/k scroll · Esc/q close", maxW))}
		p.sc.render(p.backupOverlay((&menuState{}).box(p.sc, maxW, heading, body, footer)))
		e, ok := <-p.sc.events
		if !ok || e.t == evEOF || e.t == evEsc || e.t == evCtrlC {
			return
		}
		if p.sc.acceptResize(e) {
			continue
		}
		switch {
		case e.t == evDown || e.t == evRune && e.r == 'j':
			top++
		case e.t == evUp || e.t == evRune && e.r == 'k':
			top--
		case e.t == evRune && e.r == 'd':
			top += max(1, bodyRows/2)
		case e.t == evRune && e.r == 'u':
			top -= max(1, bodyRows/2)
		case e.t == evRune && e.r == 'q':
			return
		}
	}
}

func (p *picker) pickBackupLocation(current string) (string, bool) {
	if len(p.Config.Backups) == 0 {
		return p.promptBackupText("Backup location (path, file://, s3://, sftp://)", current)
	}
	items := make([]string, 0, len(p.Config.Backups)+1)
	for _, b := range p.Config.Backups {
		items = append(items, fmt.Sprintf("%s  (%s)", b.Name, b.URI))
	}
	items = append(items, "+ Custom path / URI (file://, s3://, sftp://)")

	menu := &menuState{}
	defer menu.stopHold()
	for {
		bodyRows := min(10, len(items))
		menu.viewport(len(items), bodyRows)
		maxW := min(76, max(44, p.sc.cols-6))
		body := make([]string, 0, bodyRows)
		for i := menu.top; i < min(len(items), menu.top+bodyRows); i++ {
			row := view.Clip(" "+items[i], maxW)
			if i == menu.cursor {
				row = view.HighlightRow(row, maxW, true)
			}
			body = append(body, row)
		}
		heading := []string{view.ANSI("1;36", "≡ Select backup location")}
		footer := []string{view.ANSI("2", "j/k move · Enter choose · Esc cancel")}
		p.sc.render(p.backupOverlay(menu.box(p.sc, maxW, heading, body, footer)))
		e, handled := menu.next(p.sc, len(items), true, ev{t: evEnter})
		if handled {
			continue
		}
		switch {
		case e.t == evEsc || e.t == evCtrlC || e.t == evRune && e.r == 'q':
			return "", false
		case e.t == evEnter:
			if menu.cursor < len(p.Config.Backups) {
				return p.Config.Backups[menu.cursor].Name, true
			}
			return p.promptBackupText("Backup location (path, file://, s3://, sftp://)", current)
		}
	}
}

func (p *picker) promptBackupText(label, initial string) (string, bool) {
	return p.sc.editText(initial, func(text string) []string {
		return p.backupOverlay(p.sc.textBox("❯ ", label, text))
	})
}

func checkBox(on bool) string {
	if on {
		return "[x]"
	}
	return "[ ]"
}

func (p *picker) backupModalBox(maxW int, title, emptyMsg, defaultHelp, query, notice string, matches []int, menu *menuState, controls []menuControl, rowText func(int) string) []string {
	inner := min(maxW, max(44, p.sc.cols-6))
	bodyRows := p.backupBodyRows()
	menu.viewport(len(matches), bodyRows)
	end := min(len(matches), menu.top+bodyRows)

	heading := []string{
		view.ANSI("1;36", view.Clip(title, inner)),
		view.Clip("filter ❯ "+query+menu.filter.caret(), inner),
	}
	var body []string
	if len(matches) == 0 {
		body = append(body, view.ANSI("2", emptyMsg))
	} else {
		for i := menu.top; i < end; i++ {
			clipped := view.Clip(rowText(matches[i]), inner)
			if i == menu.cursor {
				clipped = view.HighlightRow(clipped, inner, true)
			}
			body = append(body, clipped)
		}
	}
	menu.controls = controls
	footer := []string{view.ANSI("2", view.Clip(cmp.Or(notice, defaultHelp), inner))}
	return menu.box(p.sc, inner, heading, body, footer)
}

func (p *picker) backupListBox(locLabel string, entries []backup.BackupEntry, matches []int, query, notice string, menu *menuState) []string {
	title := fmt.Sprintf("≡ Backups · %s (%d)", locLabel, len(entries))
	if hint := menu.filter.hint(); hint != "" {
		title += "  " + hint
	}
	return p.backupModalBox(88, title,
		"  no backups found (press n to create one or L to switch location)",
		"Enter explore · R restore full · m merged view · v verify · n new backup · L location · Esc close",
		query, notice, matches, menu,
		[]menuControl{
			{text: " explore ", event: ev{t: evEnter}},
			{text: " restore full (R) ", event: ev{t: evAction, r: 'r'}},
			{text: " merged (m) ", event: ev{t: evAction, r: 'm'}},
			{text: " new (n) ", event: ev{t: evAction, r: 'n'}},
			{text: " location (L) ", event: ev{t: evAction, r: 'l'}},
			{text: " close ", event: ev{t: evAction, r: 'q'}},
		},
		func(idx int) string {
			e := entries[idx]
			if e.Manifest != nil {
				return fmt.Sprintf(" %s  %-12s %-11s %3d sess  %7s  %s",
					e.Manifest.CreatedAt.UTC().Format("2006-01-02 15:04"),
					e.Manifest.Hostname, e.Manifest.Kind, e.Manifest.SessionCount,
					humanBytes(e.Object.Size), e.Object.Name)
			}
			row := fmt.Sprintf(" %s  %7s  %s", e.Object.ModTime.UTC().Format("2006-01-02 15:04"), humanBytes(e.Object.Size), e.Object.Name)
			if e.Error != "" {
				row += "  [err]"
			}
			return row
		})
}

func (p *picker) backupSessionsBox(archiveName string, m backup.Manifest, matches []int, selected map[string]bool, prefs backupRestoreOpts, query, notice string, menu *menuState) []string {
	selN := countSelectedKeys(m.Sessions, selected, func(s backup.SessionSummary) string { return s.SessionID })
	title := fmt.Sprintf("≡ %s · %s (%d/%d sel · %s)", archiveName, m.Hostname, selN, len(m.Sessions), prefs.summary())
	return p.backupModalBox(92, title,
		"  no matching sessions",
		"Space mark · a all · p preview · Enter/R restore · o conflict · d dir · h harness · Esc back",
		query, notice, matches, menu,
		[]menuControl{
			{text: fmt.Sprintf(" restore (%d) ", selN), event: ev{t: evAction, r: 'r'}},
			{text: " restore all ", event: ev{t: evAction, r: 'A'}},
			{text: " back ", event: ev{t: evAction, r: 'q'}},
		},
		func(idx int) string {
			s := m.Sessions[idx]
			return fmt.Sprintf(" %s %-9s %3d msgs  %-22s  %s",
				checkBox(selected[s.SessionID]), s.Harness, s.MessageCount,
				view.Clip(s.Dir, 22), cmp.Or(s.Name, s.Title, s.SessionID))
		})
}

func (p *picker) backupMergedBox(locLabel string, rows []backup.MergedSession, matches []int, selected map[string]bool, prefs backupRestoreOpts, query, notice string, menu *menuState) []string {
	selN := countSelectedKeys(rows, selected, mergedKey)
	title := fmt.Sprintf("≡ All Backed-up Sessions · %s (%d/%d sel · %s)", locLabel, selN, len(rows), prefs.summary())
	return p.backupModalBox(92, title,
		"  no backed-up sessions found",
		"Space mark · a all · p preview · Enter/R restore · o conflict · d dir · h harness · m files · L loc · Esc close",
		query, notice, matches, menu,
		[]menuControl{
			{text: fmt.Sprintf(" restore (%d) ", selN), event: ev{t: evAction, r: 'r'}},
			{text: " files (m) ", event: ev{t: evAction, r: 'm'}},
			{text: " location (L) ", event: ev{t: evAction, r: 'l'}},
			{text: " close ", event: ev{t: evAction, r: 'q'}},
		},
		func(idx int) string {
			r := rows[idx]
			return fmt.Sprintf(" %s %-10s %-8s %s  %s",
				checkBox(selected[mergedKey(r)]), view.Clip(r.Hostname, 10), r.Summary.Harness,
				r.BackupTime.UTC().Format("01-02 15:04"), cmp.Or(r.Summary.Name, r.Summary.Title, r.Summary.SessionID))
		})
}

func matchBackupEntries(entries []backup.BackupEntry, query string) []int {
	return filterIndices(entries, query, func(e backup.BackupEntry) string {
		hay := e.Object.Name
		if e.Manifest != nil {
			hay += " " + e.Manifest.Hostname + " " + e.Manifest.NodeID + " " + e.Manifest.Kind + " " + e.Manifest.BackupID
		}
		return hay
	})
}

func matchSessionSummaries(items []backup.SessionSummary, query string) []int {
	return filterIndices(items, query, func(s backup.SessionSummary) string {
		return strings.Join([]string{s.SessionID, s.Harness, s.Name, s.Title, s.Dir, s.Group, s.Model, strings.Join(s.Labels, " ")}, " ")
	})
}

func matchMergedSessions(rows []backup.MergedSession, query string) []int {
	return filterIndices(rows, query, func(r backup.MergedSession) string {
		s := r.Summary
		return strings.Join([]string{r.Hostname, r.NodeID, r.BackupName, s.SessionID, s.Harness, s.Name, s.Title, s.Dir, s.Group, s.Model}, " ")
	})
}

func mergedKey(r backup.MergedSession) string { return r.BackupName + "/" + r.Summary.SessionID }

func backupFilterMode(vim bool) filterMode {
	if vim {
		return filterNormal
	}
	return filterPlain
}

func nextConflictPolicy(cur backup.ConflictPolicy) backup.ConflictPolicy {
	switch cur {
	case backup.ConflictSkip:
		return backup.ConflictFork
	case backup.ConflictFork:
		return backup.ConflictOverwrite
	default:
		return backup.ConflictSkip
	}
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1fM", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fK", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%dB", n)
	}
}
