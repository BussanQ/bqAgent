package tui

import (
	"strings"
	"testing"

	"bqagent/internal/version"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestStartupRobotRespectsNoColor(t *testing.T) {
	var dark string
	for _, tc := range []struct {
		light, noColor bool
	}{
		{false, false},
		{true, false},
		{false, true},
	} {
		model := NewModel(&fakeBackend{}, Config{Workspace: t.TempDir(), AgentDir: t.TempDir(), NoColor: tc.noColor})
		model.lightBackground = tc.light
		art := model.startupRobot()
		for _, row := range art {
			if ansi.StringWidth(row) != 11 {
				t.Fatalf("unexpected pixel width in %q", row)
			}
		}
		got := strings.Join(art[:], "\n")
		if (got == ansi.Strip(got)) != tc.noColor {
			t.Fatalf("unexpected color output with NoColor=%v: %q", tc.noColor, got)
		}
		if dark == "" {
			dark = got
		} else if ansi.Strip(got) != ansi.Strip(dark) || got == dark {
			t.Fatal("light and plain variants should change colors only")
		}
	}
}

func TestStartupBannerResizesWithoutLosingModeNotice(t *testing.T) {
	for _, mode := range []string{"ask", "run"} {
		t.Run(mode, func(t *testing.T) {
			model := NewModel(&fakeBackend{}, Config{Workspace: t.TempDir(), AgentDir: t.TempDir()})
			model.runtime.Mode = mode
			model.startup = model.startupLines()
			model.height = 24
			updated, _ := model.Update(startupMsg{})
			model = updated.(Model)
			full := ansi.Strip(model.startup[1])
			compact, _, _ := strings.Cut(full, "，")
			for _, width := range []int{160, 48, 36, 80} {
				updated, _ = model.Update(tea.WindowSizeMsg{Width: width, Height: 24})
				model = updated.(Model)
				rows := strings.Split(ansi.Strip(model.View().Content), "\n")
				visible := strings.Contains(rows[0], "▄▄▄█▄▄▄")
				if visible != (width != 36) {
					t.Fatalf("width %d: unexpected banner %q", width, rows[:4])
				}
				columns := 0
				if visible {
					if !strings.HasSuffix(rows[0], "bqAgent  Harness "+version.String()) {
						t.Fatalf("width %d: missing build version in %q", width, rows[0])
					}
					offset := strings.Index(rows[0], "bqAgent")
					columns = ansi.StringWidth(rows[0][:offset])
				}
				want := full
				if width == 48 || width == 36 {
					want = compact + "。"
				}
				if got := ansi.TruncateLeft(rows[1], columns, ""); got != want {
					t.Fatalf("width %d: expected single-line notice %q in %q", width, want, rows[:4])
				}
				if visible && ansi.TruncateLeft(rows[2], columns, "") != "/ 命令   @ 文件   Esc 中断" {
					t.Fatalf("width %d: shortcuts should immediately follow the notice: %q", width, rows[:4])
				}
				assertLiveFrameFits(t, model)
			}
		})
	}
}
