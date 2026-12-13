package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func (model Model) startupStyle(dark, light string) lipgloss.Style {
	if model.config.NoColor {
		return lipgloss.Style{}
	}
	if model.lightBackground {
		return lipgloss.NewStyle().Foreground(lipgloss.Color(light))
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(dark))
}

// Each terminal cell holds two vertical pixels. Keep the silhouette legible
// without background colors so NO_COLOR and transparent terminals work too.
func (model Model) startupRobot() [4]string {
	crown := model.startupStyle("#D6C1FF", "#9860E8").Render
	shell := model.startupStyle("#B491FF", "#7547D0").Render
	base := model.startupStyle("#9364ED", "#5425A4").Render
	glow := model.startupStyle("#67E8DF", "#007D83").Render
	return [4]string{
		"  " + crown("▄▄▄") + glow("█") + crown("▄▄▄") + "  ",
		" " + shell("█▀") + " " + glow("▄ ▄") + " " + shell("▀█") + " ",
		base("█") + shell("█") + "  " + glow("▀ ▀") + "  " + shell("█") + base("█"),
		" " + base("▀▀█▀▀▀█▀▀") + " ",
	}
}

// Decorate only the intact startup banner. The transcript keeps the original
// text, including when the window is resized or the first turn is submitted.
func (model Model) startupBanner(rows []string, available int) []string {
	if model.sequence != 0 || model.sessionID != "" || model.active != nil || len(model.tools.items) > 0 || model.stream != "" || model.reply != "" {
		return rows
	}
	if len(model.startup) != 2 || len(rows) < 2 || len(rows) > 4 || rows[0] != model.startup[0] {
		return rows
	}
	notice := ansi.Strip(model.startup[1])
	if ansi.Strip(strings.Join(rows[1:], "")) != notice {
		return rows
	}
	// Keep the mode's capabilities visible even when the full notice won't fit.
	noticeFor := func(width int) string {
		if ansi.StringWidth(notice) <= width {
			return notice
		}
		first, _, _ := strings.Cut(notice, "，")
		return ansi.Truncate(first+"。", width, "…")
	}
	width := model.contentWidth()
	plain := []string{rows[0], model.styles.dim.Render(noticeFor(width))}
	if available < 4 {
		return plain
	}
	key := model.styles.accent.Render
	dim := model.startupStyle("#A6AAB8", "#5C6070").Render
	hints := key("/") + dim(" 命令   ") + key("@") + dim(" 文件   ") + key("Esc") + dim(" 中断")
	robot := model.startupRobot()
	space := width - ansi.StringWidth(robot[0])
	gap := "  "
	required := max(ansi.StringWidth(rows[0]), ansi.StringWidth(hints))
	if required > space-1 {
		return plain
	}
	if required == space-1 || ansi.StringWidth(notice) == space-1 {
		gap = " "
	}
	text := []string{rows[0], dim(noticeFor(space - len(gap))), hints, ""}
	for i, pixels := range robot {
		text[i] = strings.TrimRight(pixels+gap+text[i], " ")
	}
	return text
}
