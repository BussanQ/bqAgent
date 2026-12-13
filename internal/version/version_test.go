package version

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"testing"
)

func TestBuildVersionScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("POSIX shell unavailable")
	}
	tools := t.TempDir()
	writeTool := func(t *testing.T, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(tools, name), []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	writeTool(t, "date", `[ "$TZ $1" = "UTC-8 +%Y%m%d" ] || exit 1
echo 20261213`)
	for _, tc := range []struct{ name, git, want string }{
		{"with Git", `[ "$*" = "rev-parse --short=7 HEAD" ] && echo e7038c0`, "v20261213-e7038c0"},
		{"without Git metadata", "exit 1", "v20261213-unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeTool(t, "git", tc.git)
			cmd := exec.Command(sh, "../../scripts/build-version.sh")
			cmd.Env = []string{"PATH=" + tools}
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != tc.want+"\n" {
				t.Fatalf("build version = %q, err = %v, want %q", out, err, tc.want)
			}
		})
	}
}

func TestVCSVersionUsesCommitInUTCPlusEight(t *testing.T) {
	settings := []debug.BuildSetting{
		{Key: "vcs.time", Value: "2026-12-12T16:01:00Z"},
		{Key: "vcs.revision", Value: "e7038c0a98765432"},
	}
	if got := vcsVersion(settings); got != "v20261213-e7038c0" {
		t.Fatalf("version = %q", got)
	}
	for _, incomplete := range [][]debug.BuildSetting{nil, settings[:1], settings[1:]} {
		if got := vcsVersion(incomplete); got != "dev" {
			t.Fatalf("incomplete VCS version = %q", got)
		}
	}
}
