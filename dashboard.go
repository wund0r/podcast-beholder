package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

var (
	accent   = lipgloss.NewStyle().Foreground(lipgloss.Color("86")).Bold(true)
	muted    = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	selected = lipgloss.NewStyle().Background(lipgloss.Color("236")).Bold(true)
)

type dashboard struct {
	cfg                  config
	data                 snapshot
	filter, cursor       int
	width, height        int
	loading              bool
	job                  *pipelineJob
	progress             videoProgress
	notice               string
	noticeError          bool
	cancelling, quitting bool
	archivedEpisodes     map[string]episode
}

func newDashboard(cfg config) dashboard {
	return dashboard{cfg: cfg, width: 100, height: 30, loading: true, archivedEpisodes: map[string]episode{}}
}

func (m dashboard) Init() tea.Cmd { return m.refresh() }

func (m dashboard) refresh() tea.Cmd {
	return func() tea.Msg { return scan(m.cfg) }
}

func (m dashboard) rows() []episode {
	if m.filter == 0 {
		return m.data.episodes
	}
	var rows []episode
	for _, e := range m.data.episodes {
		if e.podcast.folder == m.data.podcasts[m.filter-1].folder {
			rows = append(rows, e)
		}
	}
	return rows
}

func (m dashboard) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case snapshot:
		for directory, archivedEpisode := range m.archivedEpisodes {
			found := false
			for i := range msg.episodes {
				if msg.episodes[i].directory == directory {
					msg.episodes[i] = archivedEpisode
					found = true
					break
				}
			}
			if !found {
				msg.episodes = append(msg.episodes, archivedEpisode)
			}
		}
		previous := ""
		rows := m.rows()
		if m.cursor < len(rows) {
			previous = rows[m.cursor].directory
		}
		m.data, m.loading = msg, false
		if m.filter > len(m.data.podcasts) {
			m.filter = 0
		}
		rows = m.rows()
		m.cursor = min(m.cursor, max(0, len(rows)-1))
		for i, e := range rows {
			if e.directory == previous {
				m.cursor = i
			}
		}
	case progressMsg:
		if msg.job == m.job {
			m.progress = msg.progress
			return m, waitForPipeline(m.job)
		}
	case stepFinishedMsg:
		if msg.job != m.job {
			return m, nil
		}
		m.notice, m.noticeError = msg.job.message, msg.job.err != nil
		if msg.job.err == nil && msg.job.result.archived {
			if m.archivedEpisodes == nil {
				m.archivedEpisodes = map[string]episode{}
			}
			e := msg.job.episode
			e.stage, e.next, e.shareURL = archived, "Archived at "+msg.job.result.archivePath, ""
			m.archivedEpisodes[e.directory] = e
		}
		if errors.Is(msg.job.err, context.Canceled) {
			m.notice, m.noticeError = "Action cancelled. Run the next step again to retry.", false
		} else if msg.job.err != nil {
			m.notice = msg.job.err.Error()
		}
		m.job, m.cancelling = nil, false
		if m.quitting {
			return m, tea.Quit
		}
		m.loading = true
		return m, m.refresh()
	case fileManagerFinishedMsg:
		if msg.err != nil {
			m.notice, m.noticeError = "Could not open lf: "+msg.err.Error(), true
		}
		m.loading = true
		return m, m.refresh()
	case reaperOpenedMsg:
		m.noticeError = msg.err != nil
		if msg.err != nil {
			m.notice = "Could not open REAPER: " + msg.err.Error()
		} else {
			m.notice = "Opening " + msg.project + " in REAPER. Press R to refresh after saving."
		}
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "ctrl+c", "esc":
			if m.job != nil {
				m.job.cancel()
				m.cancelling = true
				m.quitting = m.quitting || msg.String() == "q"
				return m, nil
			}
			return m, tea.Quit
		case "enter":
			rows := m.rows()
			if len(rows) > 0 && rows[m.cursor].stage == archived {
				m.notice, m.noticeError = rows[m.cursor].next, false
				return m, nil
			}
			if m.job == nil && !m.loading && len(rows) > 0 {
				m.notice, m.noticeError = "", false
				m.progress = videoProgress{phase: "Checking the next step…"}
				m.job = startPipelineJob(m.cfg, rows[m.cursor])
				return m, waitForPipeline(m.job)
			}
		case " ":
			rows := m.rows()
			if len(rows) > 0 && (rows[m.cursor].stage == archived || rows[m.cursor].archivePending) {
				m.notice, m.noticeError = "This episode is archived or being archived; its local folder is unavailable.", false
				return m, nil
			}
			if len(rows) > 0 {
				return m, tea.ExecProcess(fileManagerCommand(rows[m.cursor]), func(err error) tea.Msg {
					return fileManagerFinishedMsg{err}
				})
			}
		case "down", "j":
			m.cursor = min(m.cursor+1, max(0, len(m.rows())-1))
		case "up", "k":
			m.cursor = max(0, m.cursor-1)
		case "home", "g":
			m.cursor = 0
		case "end", "G":
			m.cursor = max(0, len(m.rows())-1)
		case "tab", "right", "l":
			m.filter = (m.filter + 1) % (len(m.data.podcasts) + 1)
			m.cursor = 0
		case "shift+tab", "left", "h":
			m.filter = (m.filter + len(m.data.podcasts)) % (len(m.data.podcasts) + 1)
			m.cursor = 0
		case "r":
			rows := m.rows()
			if len(rows) > 0 && (rows[m.cursor].stage == archived || rows[m.cursor].archivePending) {
				m.notice, m.noticeError = "This episode is archived or being archived; its local project is unavailable.", false
				return m, nil
			}
			if m.job == nil && !m.loading && len(rows) > 0 {
				m.notice, m.noticeError = "", false
				return m, openReaper(rows[m.cursor])
			}
		case "R":
			if !m.loading && m.job == nil {
				m.loading = true
				return m, m.refresh()
			}
		}
	}
	return m, nil
}

func (m dashboard) View() string {
	width := min(136, max(20, m.width-4))
	var b strings.Builder
	b.WriteString(accent.Render("PODCAST BEHOLDER") + muted.Render("  /  workflow prototype") + "\n")
	var tabs []string
	names := []string{"All podcasts"}
	for _, pod := range m.data.podcasts {
		names = append(names, pod.name)
	}
	for i, name := range names {
		if i == m.filter {
			tabs = append(tabs, accent.Render("["+name+"]"))
		} else {
			tabs = append(tabs, muted.Render(" "+name+" "))
		}
	}
	b.WriteString(strings.Join(tabs, "  ") + "\n")
	rows := m.rows()
	counts := map[stage]int{}
	for _, e := range rows {
		counts[e.stage]++
	}
	status := fmt.Sprintf("%d episodes · %d rendered · %d ready to publish · %d transferred", len(rows), counts[ready], counts[publishable], counts[transferred])
	if counts[archived] > 0 {
		status += fmt.Sprintf(" · %d archived", counts[archived])
	}
	if m.loading {
		status += " · scanning…"
	} else {
		status += " · " + m.data.at.Format("15:04:05")
	}
	b.WriteString(muted.Render(ansi.Truncate(status, width, "…")) + "\n\n")
	if m.width < 65 || m.height < 18 {
		b.WriteString("Enlarge the terminal to at least 65 × 18.\n")
		if m.job != nil {
			b.WriteString(m.progress.String() + "\nEsc cancel · q quit")
		} else {
			b.WriteString("Use --plain for a text snapshot.\n\nq quit")
		}
		return lipgloss.NewStyle().Padding(1, 2).Render(b.String())
	}
	// Keep the active step visible in a short terminal; selection keys still work.
	if m.height < 24 {
		if len(rows) > 0 {
			e := rows[m.cursor]
			b.WriteString(accent.Render(ansi.Truncate(e.podcast.name+" / "+e.id+" · "+e.title, width, "…")) + "\n")
			b.WriteString(stageStyle(e.stage).Render(string(e.stage)) + "\n" + ansi.Truncate("Next: "+e.next, width, "…") + "\n")
			if e.shareURL != "" {
				b.WriteString("MP3 share: " + e.shareURL + "\n")
			}
		}
		if m.job != nil {
			line := m.progress.String()
			if m.cancelling {
				line = "Cancelling…"
			}
			b.WriteString("\n" + ansi.Truncate(line, width, "…") + "\nEsc/Ctrl+C cancel\n")
		} else if m.notice != "" {
			b.WriteString("\n" + ansi.Truncate(strings.Join(strings.Fields(m.notice), " "), width, "…") + "\n")
		}
		b.WriteString("\n↑/↓ select · tab podcast · Enter next · Space lf\nr REAPER · R refresh · q quit")
		return lipgloss.NewStyle().Padding(1, 2).Render(b.String())
	}
	titleWidth := width - 40
	b.WriteString(muted.Render("  "+fit("PODCAST", 13)+" "+fit("EP", 5)+" "+fit("TITLE", titleWidth)+"  STAGE") + "\n")
	b.WriteString(muted.Render(strings.Repeat("─", width)) + "\n")
	extra := 0
	if m.job != nil {
		extra = 3
	} else if m.notice != "" {
		extra = 2
	}
	capacity := max(1, m.height-20-extra-min(1, len(m.data.warnings)))
	start := max(0, m.cursor-capacity+1)
	end := min(len(rows), start+capacity)
	for i := start; i < end; i++ {
		e := rows[i]
		marker := "  "
		if i == m.cursor {
			marker = "› "
		}
		label := string(e.stage)
		if m.job != nil && m.job.episode.directory == e.directory {
			label = "Working…"
			if e.stage == transferred || e.archivePending {
				label = "Archiving"
			} else if strings.HasPrefix(m.progress.phase, "Copying blog") {
				label = "Copying blog"
			} else if strings.Contains(strings.ToLower(m.progress.phase), "upload") || strings.Contains(m.progress.phase, "storage") {
				label = "Uploading media"
			} else if strings.Contains(m.progress.phase, "REAPER") || strings.Contains(m.progress.phase, "MP3") {
				label = "Rendering audio"
			} else if m.progress.duration > 0 && m.progress.fraction < 1 {
				label = "Generating video"
			} else if e.videoReady || strings.Contains(m.progress.phase, "posts") {
				label = "Preparing posts"
			}
		}
		line := marker + fit(e.podcast.name, 13) + " " + fit(e.id, 5) + " " + fit(e.title, titleWidth) + "  " + stageStyle(e.stage).Render(fit(label, 16))
		if i == m.cursor {
			line = selected.Render(line)
		}
		b.WriteString(line + "\n")
	}
	if len(rows) == 0 {
		b.WriteString("  No episode directories found.\n")
	}
	if len(rows) > capacity {
		b.WriteString(muted.Render(fmt.Sprintf("  %d–%d of %d", start+1, end, len(rows))) + "\n")
	}
	b.WriteString("\n" + muted.Render(strings.Repeat("─", width)) + "\n")
	if len(rows) > 0 {
		e := rows[m.cursor]
		b.WriteString(accent.Render(ansi.Truncate(e.podcast.name+" / "+e.id+" · "+e.title, width, "…")) + "\n")
		b.WriteString(ansi.Truncate("Next: "+e.next, width, "…") + "\n")
		b.WriteString(muted.Render(ansi.Truncate("Files: "+artifacts(e), width, "…")) + "\n")
		b.WriteString(muted.Render(ansi.Truncate("Folder: "+e.directory, width, "…")) + "\n")
		if e.shareURL != "" {
			b.WriteString("MP3 share: " + e.shareURL + " (expires " + e.shareExpiry + ")\n")
		}
		if e.titleSource != "" {
			b.WriteString(muted.Render(ansi.Truncate("Title from: "+e.titleSource, width, "…")) + "\n")
		} else {
			b.WriteString(muted.Render("Title has not been set yet.") + "\n")
		}
	}
	if len(m.data.warnings) > 0 {
		b.WriteString(stageStyle(broken).Render(ansi.Truncate(m.data.warnings[0], width, "…")) + "\n")
	}
	if m.job != nil {
		e := m.job.episode
		b.WriteString("\n" + ansi.Truncate("Working on "+e.podcast.name+" / "+e.id, width, "…"))
		if m.progress.color != "" {
			b.WriteString(" · " + lipgloss.NewStyle().Foreground(lipgloss.Color(m.progress.color)).Render(m.progress.color))
		}
		line := m.progress.String()
		if m.cancelling {
			line = "Cancelling…"
		}
		b.WriteString("\n" + ansi.Truncate(line, width, "…") + "\n")
	} else if m.notice != "" {
		style := accent
		if m.noticeError {
			style = stageStyle(broken)
		}
		b.WriteString("\n" + style.Render(ansi.Truncate(strings.Join(strings.Fields(m.notice), " "), width, "…")) + "\n")
	}
	b.WriteString("\n" + muted.Render("↑/↓ select · tab podcast · Enter next · Space lf") + "\n")
	if m.job != nil {
		b.WriteString(muted.Render("Esc/Ctrl+C cancel · q cancel and quit") + "\n")
	} else {
		b.WriteString(muted.Render("r REAPER · R refresh · q quit") + "\n")
	}
	b.WriteString(muted.Render(ansi.Truncate("Local files and recorded uploads · blog deployment not checked", width, "…")))
	return lipgloss.NewStyle().Padding(1, 2).Render(b.String())
}

func stageStyle(s stage) lipgloss.Style {
	color := "245"
	switch s {
	case planned:
		color = "245" // gray
	case editing:
		color = "214" // orange
	case prepare:
		color = "220" // gold
	case render:
		color = "75" // blue
	case draft:
		color = "183" // lavender
	case ready:
		color = "45" // cyan
	case postsPending:
		color = "212" // pink
	case publishable:
		color = "141" // purple
	case reviewBlog:
		color = "229" // pale yellow
	case transferred:
		color = "82" // green
	case archived:
		color = "110" // steel blue
	case broken:
		color = "203" // red
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(color))
}

func fit(value string, width int) string {
	value = ansi.Truncate(value, width, "…")
	return value + strings.Repeat(" ", max(0, width-ansi.StringWidth(value)))
}

func artifacts(e episode) string {
	if e.stage == archived {
		return "✓ verified archive · local folder removed"
	}
	var items []string
	for _, item := range []struct {
		name string
		ok   bool
	}{
		{"notes", e.notes != ""}, {"RPP", e.project}, {"covers", e.covers},
		{"audio art", e.audioCover}, {"metadata", e.metadataReady},
		{"final MP3", e.final}, {"FLAC master", e.master}, {"spectrum video", e.videoReady}, {"drafts", e.postsReady}, {"blog copied", e.blogCopied},
		{"uploaded", e.mediaUploaded},
	} {
		if item.name == "uploaded" && e.podcast.storage == nil {
			continue
		}
		if item.ok {
			items = append(items, "✓ "+item.name)
		} else {
			items = append(items, "· "+item.name)
		}
	}
	return strings.Join(items, "  ")
}

func printSnapshot(data snapshot) {
	fmt.Println("PODCAST BEHOLDER · status")
	fmt.Println()
	fmt.Println(fit("PODCAST", 13) + " " + fit("EP", 5) + " " + fit("TITLE", 52) + " STAGE")
	for _, e := range data.episodes {
		fmt.Println(fit(e.podcast.name, 13) + " " + fit(e.id, 5) + " " + fit(e.title, 52) + " " + string(e.stage))
		if e.shareURL != "" {
			fmt.Printf("  MP3 share: %s (expires %s)\n", e.shareURL, e.shareExpiry)
		}
	}
	for _, warning := range data.warnings {
		fmt.Println("Warning:", warning)
	}
	fmt.Println("\nStages inferred from local files and recorded uploads; blog deployment is not checked.")
}
