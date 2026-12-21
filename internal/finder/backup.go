package finder

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/fuzzy"
	"github.com/agentswitch-org/ax/internal/view"
)

// BrowseBackups launches the standalone TUI Backup Explorer for `ax backup browse`.
func BrowseBackups(cfg config.Config, initialTarget string) error {
	sc, err := openScreen()
	if err != nil {
		return err
	}
	defer sc.close()
	sc.setMouse(cfg.Mouse == nil || *cfg.Mouse)
	p := &picker{
		View: View{Config: cfg},
		sc:   sc,
	}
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
		base := make([]string, p.sc.rows)
		return composite(base, box, p.sc.rows, p.sc.cols)
	}
	return p.overlay(box)
}

func (p *picker) openBackupExplorer(initialTarget string) {
	if p.sc == nil {
		p.notice = "Backup explorer requires an interactive terminal"
		return
	}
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
	query, notice := "", ""
	menu := &menuState{filter: backupFilterMode(p.Config.PopupVimOn())}

	var entries []backup.BackupEntry
	var mergedRows []backup.MergedSession
	var locLabel string
	var loadErr string

	reload := func() {
		loadErr = ""
		if mergedMode {
			rows, loc, err := backup.InspectMerged(ctx, p.Config, target, backup.FilterOptions{})
			locLabel = cmp.Or(loc, target)
			if err != nil {
				loadErr = err.Error()
				mergedRows = nil
				return
			}
			mergedRows = rows
		} else {
			list, loc, err := backup.List(ctx, p.Config, target, "", time.Time{}, true)
			locLabel = cmp.Or(loc, target)
			if err != nil {
				loadErr = err.Error()
				entries = nil
				return
			}
			entries = list
		}
	}
	reload()

	selectedMerged := map[string]bool{}
	conflict := backup.ConflictSkip
	dirOverride := ""
	toHarness := ""

	for {
		bodyRows := p.backupBodyRows()
		if mergedMode {
			matches := matchMergedSessions(mergedRows, query)
			menu.viewport(len(matches), bodyRows)
			box := p.backupMergedBox(locLabel, mergedRows, matches, selectedMerged, conflict, dirOverride, toHarness, query, cmp.Or(loadErr, notice), menu)
			p.sc.render(p.backupOverlay(box))
			e, handled := menu.nextFiltered(p.sc, len(matches), ev{t: evAction, r: 't'})
			notice = ""
			if handled {
				continue
			}
			curIdx := -1
			if len(matches) > 0 && menu.cursor >= 0 && menu.cursor < len(matches) {
				curIdx = matches[menu.cursor]
			}
			switch e.t {
			case evCtrlC:
				return
			case evEsc:
				if !menu.filter.navigating() {
					menu.filter = filterNormal
					continue
				}
				return
			case evBack:
				if !menu.filter.navigating() {
					query, menu.cursor, menu.top = dropLastRune(query), 0, 0
				}
			case evEnter:
				if !menu.filter.navigating() {
					menu.filter = filterNormal
					continue
				}
				notice = p.restoreSelectedMerged(ctx, target, mergedRows, matches, curIdx, selectedMerged, conflict, dirOverride, toHarness)
			case evAction:
				switch e.r {
				case 't':
					if curIdx >= 0 {
						k := mergedKey(mergedRows[curIdx])
						selectedMerged[k] = !selectedMerged[k]
					}
				case 'r':
					notice = p.restoreSelectedMerged(ctx, target, mergedRows, matches, curIdx, selectedMerged, conflict, dirOverride, toHarness)
				case 'm':
					mergedMode = false
					query, menu.cursor, menu.top = "", 0, 0
					reload()
				case 'l':
					if next, ok := p.pickBackupLocation(target); ok {
						target = next
						query, menu.cursor, menu.top = "", 0, 0
						clear(selectedMerged)
						reload()
					}
				case 'q':
					return
				}
			case evRune:
				if !menu.filter.navigating() {
					query += string(e.r)
					menu.cursor, menu.top = 0, 0
					continue
				}
				switch e.r {
				case '/', 'i':
					menu.filter = filterInsert
				case ' ':
					if curIdx >= 0 {
						k := mergedKey(mergedRows[curIdx])
						selectedMerged[k] = !selectedMerged[k]
					}
				case 'a':
					allOn := len(matches) > 0
					for _, idx := range matches {
						if !selectedMerged[mergedKey(mergedRows[idx])] {
							allOn = false
							break
						}
					}
					for _, idx := range matches {
						selectedMerged[mergedKey(mergedRows[idx])] = !allOn
					}
				case 'c':
					clear(selectedMerged)
				case 'o':
					conflict = nextConflictPolicy(conflict)
				case 'd':
					if v, ok := p.promptBackupText("Override destination dir (blank for original)", dirOverride); ok {
						dirOverride = strings.TrimSpace(v)
					}
				case 'h':
					if v, ok := p.promptBackupText("Target harness override (blank for original)", toHarness); ok {
						toHarness = strings.TrimSpace(v)
					}
				case 'p':
					if curIdx >= 0 {
						row := mergedRows[curIdx]
						p.previewBackupSession(ctx, target, row.BackupName, row.Summary.SessionID)
					}
				case 'R':
					notice = p.restoreSelectedMerged(ctx, target, mergedRows, matches, curIdx, selectedMerged, conflict, dirOverride, toHarness)
				case 'm':
					mergedMode = false
					query, menu.cursor, menu.top = "", 0, 0
					reload()
				case 'L':
					if next, ok := p.pickBackupLocation(target); ok {
						target = next
						query, menu.cursor, menu.top = "", 0, 0
						clear(selectedMerged)
						reload()
					}
				case 'q':
					return
				}
			}
			continue
		}

		// Level 1: Backups list in the active location.
		matches := matchBackupEntries(entries, query)
		menu.viewport(len(matches), bodyRows)
		box := p.backupListBox(locLabel, entries, matches, query, cmp.Or(loadErr, notice), menu)
		p.sc.render(p.backupOverlay(box))
		e, handled := menu.nextFiltered(p.sc, len(matches), ev{t: evEnter})
		notice = ""
		if handled {
			continue
		}
		curIdx := -1
		if len(matches) > 0 && menu.cursor >= 0 && menu.cursor < len(matches) {
			curIdx = matches[menu.cursor]
		}
		switch e.t {
		case evCtrlC:
			return
		case evEsc:
			if !menu.filter.navigating() {
				menu.filter = filterNormal
				continue
			}
			return
		case evBack:
			if !menu.filter.navigating() {
				query, menu.cursor, menu.top = dropLastRune(query), 0, 0
			}
		case evEnter:
			if !menu.filter.navigating() {
				menu.filter = filterNormal
				continue
			}
			if curIdx >= 0 {
				if msg := p.openBackupArchiveSessions(ctx, target, entries[curIdx]); msg != "" {
					notice = msg
				}
			}
		case evAction:
			switch e.r {
			case 'r':
				if curIdx >= 0 {
					notice = p.restoreFullArchive(ctx, target, entries[curIdx].Object.Name)
				}
			case 'm':
				mergedMode = true
				query, menu.cursor, menu.top = "", 0, 0
				reload()
			case 'l':
				if next, ok := p.pickBackupLocation(target); ok {
					target = next
					query, menu.cursor, menu.top = "", 0, 0
					reload()
				}
			case 'n':
				res, err := backup.Create(ctx, p.Config, backup.CreateOptions{Target: target})
				if err != nil {
					notice = "backup failed: " + err.Error()
				} else {
					notice = fmt.Sprintf("created %s (%d sessions)", res.Filename, res.SessionCount)
					reload()
				}
			case 'q':
				return
			}
		case evRune:
			if !menu.filter.navigating() {
				query += string(e.r)
				menu.cursor, menu.top = 0, 0
				continue
			}
			switch e.r {
			case '/', 'i':
				menu.filter = filterInsert
			case 'R':
				if curIdx >= 0 {
					notice = p.restoreFullArchive(ctx, target, entries[curIdx].Object.Name)
				}
			case 'v':
				if curIdx >= 0 {
					vr, _, err := backup.Verify(ctx, p.Config, entries[curIdx].Object.Name, target, nil)
					if err != nil {
						notice = "verify error: " + err.Error()
					} else if vr.OK {
						notice = fmt.Sprintf("verify ok: %d/%d sessions valid", vr.Verified, vr.SessionCount)
					} else {
						notice = fmt.Sprintf("verify FAILED: %d errors", len(vr.Errors))
					}
				}
			case 'n':
				res, err := backup.Create(ctx, p.Config, backup.CreateOptions{Target: target})
				if err != nil {
					notice = "backup failed: " + err.Error()
				} else {
					notice = fmt.Sprintf("created %s (%d sessions)", res.Filename, res.SessionCount)
					reload()
				}
			case 'm':
				mergedMode = true
				query, menu.cursor, menu.top = "", 0, 0
				reload()
			case 'L':
				if next, ok := p.pickBackupLocation(target); ok {
					target = next
					query, menu.cursor, menu.top = "", 0, 0
					reload()
				}
			case 'q':
				return
			}
		}
	}
}

func (p *picker) openBackupArchiveSessions(ctx context.Context, fromTarget string, entry backup.BackupEntry) string {
	manifest, _, err := backup.Inspect(ctx, p.Config, entry.Object.Name, fromTarget, backup.FilterOptions{}, nil)
	if err != nil {
		return "inspect failed: " + err.Error()
	}
	selected := map[string]bool{}
	conflict := backup.ConflictSkip
	dirOverride := ""
	toHarness := ""
	query, notice := "", ""
	menu := &menuState{filter: backupFilterMode(p.Config.PopupVimOn())}

	for {
		matches := matchSessionSummaries(manifest.Sessions, query)
		bodyRows := p.backupBodyRows()
		menu.viewport(len(matches), bodyRows)
		box := p.backupSessionsBox(entry.Object.Name, manifest, matches, selected, conflict, dirOverride, toHarness, query, notice, menu)
		p.sc.render(p.backupOverlay(box))
		e, handled := menu.nextFiltered(p.sc, len(matches), ev{t: evAction, r: 't'})
		notice = ""
		if handled {
			continue
		}
		curIdx := -1
		if len(matches) > 0 && menu.cursor >= 0 && menu.cursor < len(matches) {
			curIdx = matches[menu.cursor]
		}
		switch e.t {
		case evCtrlC:
			return ""
		case evEsc:
			if !menu.filter.navigating() {
				menu.filter = filterNormal
				continue
			}
			return ""
		case evBack:
			if !menu.filter.navigating() {
				query, menu.cursor, menu.top = dropLastRune(query), 0, 0
			}
		case evEnter:
			if !menu.filter.navigating() {
				menu.filter = filterNormal
				continue
			}
			notice = p.restoreFromArchive(ctx, fromTarget, entry.Object.Name, manifest.Sessions, curIdx, selected, conflict, dirOverride, toHarness, false)
		case evAction:
			switch e.r {
			case 't':
				if curIdx >= 0 {
					sid := manifest.Sessions[curIdx].SessionID
					selected[sid] = !selected[sid]
				}
			case 'r':
				notice = p.restoreFromArchive(ctx, fromTarget, entry.Object.Name, manifest.Sessions, curIdx, selected, conflict, dirOverride, toHarness, false)
			case 'A':
				notice = p.restoreFromArchive(ctx, fromTarget, entry.Object.Name, manifest.Sessions, curIdx, selected, conflict, dirOverride, toHarness, true)
			case 'q':
				return ""
			}
		case evRune:
			if !menu.filter.navigating() {
				query += string(e.r)
				menu.cursor, menu.top = 0, 0
				continue
			}
			switch e.r {
			case '/', 'i':
				menu.filter = filterInsert
			case ' ':
				if curIdx >= 0 {
					sid := manifest.Sessions[curIdx].SessionID
					selected[sid] = !selected[sid]
				}
			case 'a':
				allOn := len(matches) > 0
				for _, idx := range matches {
					if !selected[manifest.Sessions[idx].SessionID] {
						allOn = false
						break
					}
				}
				for _, idx := range matches {
					selected[manifest.Sessions[idx].SessionID] = !allOn
				}
			case 'c':
				clear(selected)
			case 'o':
				conflict = nextConflictPolicy(conflict)
			case 'd':
				if v, ok := p.promptBackupText("Override destination dir (blank for original)", dirOverride); ok {
					dirOverride = strings.TrimSpace(v)
				}
			case 'h':
				if v, ok := p.promptBackupText("Target harness override (blank for original)", toHarness); ok {
					toHarness = strings.TrimSpace(v)
				}
			case 'p':
				if curIdx >= 0 {
					p.previewBackupSession(ctx, fromTarget, entry.Object.Name, manifest.Sessions[curIdx].SessionID)
				}
			case 'R':
				notice = p.restoreFromArchive(ctx, fromTarget, entry.Object.Name, manifest.Sessions, curIdx, selected, conflict, dirOverride, toHarness, false)
			case 'q':
				return ""
			}
		}
	}
}

func (p *picker) restoreFullArchive(ctx context.Context, fromTarget, archiveName string) string {
	res, err := backup.Restore(ctx, p.Config, backup.RestoreOptions{
		From:       fromTarget,
		ArchiveRef: archiveName,
		All:        true,
		Conflict:   backup.ConflictSkip,
		AllowLoss:  true,
	})
	if err != nil {
		return "restore failed: " + err.Error()
	}
	return fmt.Sprintf("restored=%d forked=%d skipped=%d errors=%d", res.Restored, res.Forked, res.Skipped, res.Errors)
}

func (p *picker) restoreFromArchive(ctx context.Context, fromTarget, archiveName string, all []backup.SessionSummary, curIdx int, selected map[string]bool, conflict backup.ConflictPolicy, dirOverride, toHarness string, restoreAll bool) string {
	opts := backup.RestoreOptions{
		From:          fromTarget,
		ArchiveRef:    archiveName,
		All:           restoreAll,
		TargetHarness: toHarness,
		DirOverride:   dirOverride,
		Conflict:      conflict,
		AllowLoss:     true,
	}
	if !restoreAll {
		var ids []string
		for _, s := range all {
			if selected[s.SessionID] {
				ids = append(ids, s.SessionID)
			}
		}
		if len(ids) == 0 && curIdx >= 0 && curIdx < len(all) {
			ids = []string{all[curIdx].SessionID}
		}
		if len(ids) == 0 {
			return "select at least one session"
		}
		opts.Filter.Sessions = ids
	}
	res, err := backup.Restore(ctx, p.Config, opts)
	if err != nil {
		return "restore failed: " + err.Error()
	}
	return fmt.Sprintf("restored=%d forked=%d overwritten=%d skipped=%d errors=%d",
		res.Restored, res.Forked, res.Overwritten, res.Skipped, res.Errors)
}

func (p *picker) restoreSelectedMerged(ctx context.Context, fromTarget string, rows []backup.MergedSession, matches []int, curIdx int, selected map[string]bool, conflict backup.ConflictPolicy, dirOverride, toHarness string) string {
	byArchive := map[string][]string{}
	for _, r := range rows {
		if selected[mergedKey(r)] {
			byArchive[r.BackupName] = append(byArchive[r.BackupName], r.Summary.SessionID)
		}
	}
	if len(byArchive) == 0 && curIdx >= 0 && curIdx < len(rows) {
		r := rows[curIdx]
		byArchive[r.BackupName] = []string{r.Summary.SessionID}
	}
	if len(byArchive) == 0 {
		return "select at least one session"
	}
	var restored, forked, overwritten, skipped, errs int
	for arch, ids := range byArchive {
		res, err := backup.Restore(ctx, p.Config, backup.RestoreOptions{
			From:          fromTarget,
			ArchiveRef:    arch,
			Filter:        backup.FilterOptions{Sessions: ids},
			TargetHarness: toHarness,
			DirOverride:   dirOverride,
			Conflict:      conflict,
			AllowLoss:     true,
		})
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
	return fmt.Sprintf("restored=%d forked=%d overwritten=%d skipped=%d errors=%d",
		restored, forked, overwritten, skipped, errs)
}

func (p *picker) previewBackupSession(ctx context.Context, fromTarget, archiveName, sessionID string) {
	rec, _, err := backup.ReadSessionRecord(ctx, p.Config, archiveName, fromTarget, sessionID, nil)
	if err != nil {
		return
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("Session: %s (%s · %s)", rec.Origin.SessionID, rec.Origin.Harness, rec.Origin.Hostname))
	lines = append(lines, fmt.Sprintf("Dir:     %s", rec.Origin.Dir))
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
		if top > max(0, len(lines)-bodyRows) {
			top = max(0, len(lines)-bodyRows)
		}
		end := min(len(lines), top+bodyRows)
		body := make([]string, 0, end-top)
		for _, ln := range lines[top:end] {
			body = append(body, view.Clip(ln, maxW))
		}
		heading := []string{view.ANSI("1;36", view.Clip("≡ Backup session preview · "+cmp.Or(rec.Meta.Name, rec.Summary.Title, rec.Origin.SessionID), maxW))}
		footer := []string{view.ANSI("2", view.Clip("j/k scroll · Esc/q close", maxW))}
		menu := &menuState{}
		p.sc.render(p.backupOverlay(menu.box(p.sc, maxW, heading, body, footer)))
		e, ok := <-p.sc.events
		if !ok || e.t == evEOF || e.t == evEsc || e.t == evCtrlC {
			return
		}
		if p.sc.acceptResize(e) {
			continue
		}
		switch e.t {
		case evDown:
			top++
		case evUp:
			top = max(0, top-1)
		case evRune:
			switch e.r {
			case 'j':
				top++
			case 'k':
				top = max(0, top-1)
			case 'd':
				top += max(1, bodyRows/2)
			case 'u':
				top = max(0, top-max(1, bodyRows/2))
			case 'q':
				return
			}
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

	menu := &menuState{filter: backupFilterMode(p.Config.PopupVimOn())}
	for {
		bodyRows := min(10, len(items))
		menu.viewport(len(items), bodyRows)
		maxW := min(76, max(44, p.sc.cols-6))
		body := make([]string, 0, len(items))
		for i, it := range items {
			row := view.Clip(" "+it, maxW)
			if i == menu.cursor {
				body = append(body, view.HighlightRow(row, maxW, true))
			} else {
				body = append(body, row)
			}
		}
		heading := []string{view.ANSI("1;36", "≡ Select backup location")}
		footer := []string{view.ANSI("2", "j/k move · Enter choose · Esc cancel")}
		p.sc.render(p.backupOverlay(menu.box(p.sc, maxW, heading, body, footer)))
		e, ok := <-p.sc.events
		if !ok || e.t == evEOF || e.t == evEsc || e.t == evCtrlC {
			return "", false
		}
		if p.sc.acceptResize(e) {
			continue
		}
		switch e.t {
		case evDown:
			if menu.cursor < len(items)-1 {
				menu.cursor++
			}
		case evUp:
			if menu.cursor > 0 {
				menu.cursor--
			}
		case evRune:
			switch e.r {
			case 'j':
				if menu.cursor < len(items)-1 {
					menu.cursor++
				}
			case 'k':
				if menu.cursor > 0 {
					menu.cursor--
				}
			case 'q':
				return "", false
			}
		case evEnter:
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

func (p *picker) backupListBox(locLabel string, entries []backup.BackupEntry, matches []int, query, notice string, menu *menuState) []string {
	inner := min(88, max(44, p.sc.cols-6))
	bodyRows := p.backupBodyRows()
	menu.viewport(len(matches), bodyRows)
	end := min(len(matches), menu.top+bodyRows)

	title := fmt.Sprintf("≡ Backups · %s (%d)", locLabel, len(entries))
	if hint := menu.filter.hint(); hint != "" {
		title += "  " + hint
	}
	heading := []string{
		view.ANSI("1;36", view.Clip(title, inner)),
		view.Clip("filter ❯ "+query+menu.filter.caret(), inner),
	}
	var body []string
	if len(matches) == 0 {
		body = append(body, view.ANSI("2", "  no backups found (press n to create one or L to switch location)"))
	} else {
		for i := menu.top; i < end; i++ {
			e := entries[matches[i]]
			var row string
			if e.Manifest != nil {
				row = fmt.Sprintf(" %s  %-12s %-11s %3d sess  %7s  %s",
					e.Manifest.CreatedAt.UTC().Format("2006-01-02 15:04"),
					e.Manifest.Hostname, e.Manifest.Kind, e.Manifest.SessionCount,
					humanBytes(e.Object.Size), e.Object.Name)
			} else {
				row = fmt.Sprintf(" %s  %7s  %s", e.Object.ModTime.UTC().Format("2006-01-02 15:04"), humanBytes(e.Object.Size), e.Object.Name)
				if e.Error != "" {
					row += "  [err]"
				}
			}
			clipped := view.Clip(row, inner)
			if i == menu.cursor {
				body = append(body, view.HighlightRow(clipped, inner, true))
			} else {
				body = append(body, clipped)
			}
		}
	}
	help := "Enter explore · R restore full · m merged view · v verify · n new backup · L location · Esc close"
	if notice != "" {
		help = notice
	}
	menu.controls = []menuControl{
		{text: " explore ", event: ev{t: evEnter}},
		{text: " restore full (R) ", event: ev{t: evAction, r: 'r'}},
		{text: " merged (m) ", event: ev{t: evAction, r: 'm'}},
		{text: " new (n) ", event: ev{t: evAction, r: 'n'}},
		{text: " location (L) ", event: ev{t: evAction, r: 'l'}},
		{text: " close ", event: ev{t: evAction, r: 'q'}},
	}
	footer := []string{view.ANSI("2", view.Clip(help, inner))}
	return menu.box(p.sc, inner, heading, body, footer)
}

func (p *picker) backupSessionsBox(archiveName string, m backup.Manifest, matches []int, selected map[string]bool, conflict backup.ConflictPolicy, dirOverride, toHarness, query, notice string, menu *menuState) []string {
	inner := min(92, max(44, p.sc.cols-6))
	bodyRows := p.backupBodyRows()
	menu.viewport(len(matches), bodyRows)
	end := min(len(matches), menu.top+bodyRows)

	selN := 0
	for _, s := range m.Sessions {
		if selected[s.SessionID] {
			selN++
		}
	}
	opts := fmt.Sprintf("conflict=%s", conflict)
	if dirOverride != "" {
		opts += " dir=" + dirOverride
	}
	if toHarness != "" {
		opts += " to=" + toHarness
	}
	title := fmt.Sprintf("≡ %s · %s (%d/%d sel · %s)", archiveName, m.Hostname, selN, len(m.Sessions), opts)
	heading := []string{
		view.ANSI("1;36", view.Clip(title, inner)),
		view.Clip("filter ❯ "+query+menu.filter.caret(), inner),
	}
	var body []string
	if len(matches) == 0 {
		body = append(body, view.ANSI("2", "  no matching sessions"))
	} else {
		for i := menu.top; i < end; i++ {
			s := m.Sessions[matches[i]]
			box := "[ ]"
			if selected[s.SessionID] {
				box = "[x]"
			}
			label := cmp.Or(s.Name, s.Title, s.SessionID)
			row := fmt.Sprintf(" %s %-9s %3d msgs  %-22s  %s", box, s.Harness, s.MessageCount, view.Clip(s.Dir, 22), label)
			clipped := view.Clip(row, inner)
			if i == menu.cursor {
				body = append(body, view.HighlightRow(clipped, inner, true))
			} else {
				body = append(body, clipped)
			}
		}
	}
	help := "Space mark · a all · p preview · Enter/R restore · o conflict · d dir · h harness · Esc back"
	if notice != "" {
		help = notice
	}
	menu.controls = []menuControl{
		{text: fmt.Sprintf(" restore (%d) ", selN), event: ev{t: evAction, r: 'r'}},
		{text: " restore all ", event: ev{t: evAction, r: 'A'}},
		{text: " back ", event: ev{t: evAction, r: 'q'}},
	}
	footer := []string{view.ANSI("2", view.Clip(help, inner))}
	return menu.box(p.sc, inner, heading, body, footer)
}

func (p *picker) backupMergedBox(locLabel string, rows []backup.MergedSession, matches []int, selected map[string]bool, conflict backup.ConflictPolicy, dirOverride, toHarness, query, notice string, menu *menuState) []string {
	inner := min(92, max(44, p.sc.cols-6))
	bodyRows := p.backupBodyRows()
	menu.viewport(len(matches), bodyRows)
	end := min(len(matches), menu.top+bodyRows)

	selN := 0
	for _, r := range rows {
		if selected[mergedKey(r)] {
			selN++
		}
	}
	opts := fmt.Sprintf("conflict=%s", conflict)
	if dirOverride != "" {
		opts += " dir=" + dirOverride
	}
	if toHarness != "" {
		opts += " to=" + toHarness
	}
	title := fmt.Sprintf("≡ All Backed-up Sessions · %s (%d/%d sel · %s)", locLabel, selN, len(rows), opts)
	heading := []string{
		view.ANSI("1;36", view.Clip(title, inner)),
		view.Clip("filter ❯ "+query+menu.filter.caret(), inner),
	}
	var body []string
	if len(matches) == 0 {
		body = append(body, view.ANSI("2", "  no backed-up sessions found"))
	} else {
		for i := menu.top; i < end; i++ {
			r := rows[matches[i]]
			box := "[ ]"
			if selected[mergedKey(r)] {
				box = "[x]"
			}
			label := cmp.Or(r.Summary.Name, r.Summary.Title, r.Summary.SessionID)
			row := fmt.Sprintf(" %s %-10s %-8s %s  %s",
				box, view.Clip(r.Hostname, 10), r.Summary.Harness,
				r.BackupTime.UTC().Format("01-02 15:04"), label)
			clipped := view.Clip(row, inner)
			if i == menu.cursor {
				body = append(body, view.HighlightRow(clipped, inner, true))
			} else {
				body = append(body, clipped)
			}
		}
	}
	help := "Space mark · a all · p preview · Enter/R restore · o conflict · d dir · h harness · m files · L loc · Esc close"
	if notice != "" {
		help = notice
	}
	menu.controls = []menuControl{
		{text: fmt.Sprintf(" restore (%d) ", selN), event: ev{t: evAction, r: 'r'}},
		{text: " files (m) ", event: ev{t: evAction, r: 'm'}},
		{text: " location (L) ", event: ev{t: evAction, r: 'l'}},
		{text: " close ", event: ev{t: evAction, r: 'q'}},
	}
	footer := []string{view.ANSI("2", view.Clip(help, inner))}
	return menu.box(p.sc, inner, heading, body, footer)
}

func matchBackupEntries(entries []backup.BackupEntry, query string) []int {
	out := make([]int, len(entries))
	for i := range out {
		out[i] = i
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return out
	}
	pat := fuzzy.Compile(q)
	return appendMatches(out[:0], out, func(i int) bool {
		e := entries[i]
		hay := e.Object.Name
		if e.Manifest != nil {
			hay += " " + e.Manifest.Hostname + " " + e.Manifest.NodeID + " " + e.Manifest.Kind + " " + e.Manifest.BackupID
		}
		return pat.Matches(hay)
	})
}

func matchSessionSummaries(items []backup.SessionSummary, query string) []int {
	out := make([]int, len(items))
	for i := range out {
		out[i] = i
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return out
	}
	pat := fuzzy.Compile(q)
	return appendMatches(out[:0], out, func(i int) bool {
		s := items[i]
		hay := strings.Join([]string{s.SessionID, s.Harness, s.Name, s.Title, s.Dir, s.Group, s.Model, strings.Join(s.Labels, " ")}, " ")
		return pat.Matches(hay)
	})
}

func matchMergedSessions(rows []backup.MergedSession, query string) []int {
	out := make([]int, len(rows))
	for i := range out {
		out[i] = i
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return out
	}
	pat := fuzzy.Compile(q)
	return appendMatches(out[:0], out, func(i int) bool {
		r := rows[i]
		s := r.Summary
		hay := strings.Join([]string{r.Hostname, r.NodeID, r.BackupName, s.SessionID, s.Harness, s.Name, s.Title, s.Dir, s.Group, s.Model}, " ")
		return pat.Matches(hay)
	})
}

func mergedKey(r backup.MergedSession) string {
	return r.BackupName + "/" + r.Summary.SessionID
}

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
