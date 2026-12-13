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
	if available < 4 || len(model.startup) != 2 || len(rows) < 2 || len(rows) > 4 || rows[0] != model.startup[0] {
		return rows
	}
	first, second := model.startupNotice()
	if ansi.Strip(strings.Join(rows[1:], "")) != first+second {
		return rows
	}
	key := model.styles.accent.Render
	dim := model.startupStyle("#A6AAB8", "#5C6070").Render
	hints := key("/") + dim(" 命令   ") + key("@") + dim(" 文件   ") + key("Esc") + dim(" 中断")
	text := []string{rows[0], dim(first), dim(second), hints}
	robot := model.startupRobot()
	gap := "  "
	if ansi.StringWidth(robot[0])+len(gap)+ansi.StringWidth(text[0]) > model.contentWidth() {
		gap = " "
	}
	for i, pixels := range robot {
		text[i] = pixels + gap + text[i]
		if ansi.StringWidth(text[i]) > model.contentWidth() {
			return rows
		}
	}
	return text
}
