package version

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const releaseTag = "v20261213-e7038c0"

// Run only the packaging script against a temporary workspace. The fake
// compiler records its target and link-time version in place of a binary.
func releaseCommand(t *testing.T, tag string) *exec.Cmd {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("POSIX shell unavailable")
	}
	script, err := filepath.Abs("../../scripts/build-release.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, name := range []string{"README.md", "README_CN.md"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	const compiler = `#!/bin/sh
set -eu
[ "${FAIL_BUILD:-0}" != 1 ] || exit 7
while [ "$1" != "-ldflags" ]; do shift; done
flags=$2
while [ "$1" != "-o" ]; do shift; done
printf '%s/%s cgo=%s %s' "$GOOS" "$GOARCH" "$CGO_ENABLED" "$flags" > "$2"
chmod +x "$2"
`
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(compiler), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sh, script)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "RELEASE_TAG=" + tag}
	return cmd
}

func TestReleaseArchives(t *testing.T) {
	cmd := releaseCommand(t, releaseTag)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("package release: %v: %s", err, out)
	}
	dir := filepath.Join(cmd.Dir, "release")
	if files, err := os.ReadDir(dir); err != nil || len(files) != 7 {
		t.Fatalf("expected six archives and checksums, got %v, err=%v", files, err)
	}
	sums, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(sums), "\n") != 6 {
		t.Fatalf("unexpected checksum list: %s", sums)
	}
	for _, platform := range []string{"linux", "darwin", "windows"} {
		for _, arch := range []string{"amd64", "arm64"} {
			name := "bqagent_" + releaseTag + "_" + platform + "_" + arch
			t.Run(name, func(t *testing.T) {
				binary, archive := "bqagent", name+".tar.gz"
				dest := t.TempDir()
				var unpack *exec.Cmd
				if platform == "windows" {
					binary, archive = "bqagent.exe", name+".zip"
					unpack = exec.Command("unzip", "-q", filepath.Join(dir, archive), "-d", dest)
				} else {
					unpack = exec.Command("tar", "-xzf", filepath.Join(dir, archive), "-C", dest)
				}
				data, err := os.ReadFile(filepath.Join(dir, archive))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(sums), fmt.Sprintf("%x  %s\n", sha256.Sum256(data), "./"+archive)) {
					t.Fatalf("incorrect checksum for %s", archive)
				}
				if out, err := unpack.CombinedOutput(); err != nil {
					t.Fatalf("unpack: %v: %s", err, out)
				}
				files, err := os.ReadDir(dest)
				if err != nil || len(files) != 3 {
					t.Fatalf("unexpected archive entries: %v, err=%v", files, err)
				}
				want := platform + "/" + arch + " cgo=0 -s -w -X bqagent/internal/version.build=" + releaseTag
				for file, content := range map[string]string{binary: want, "README.md": "README.md", "README_CN.md": "README_CN.md"} {
					if got, err := os.ReadFile(filepath.Join(dest, file)); err != nil || string(got) != content {
						t.Fatalf("%s = %q, err=%v, want %q", file, got, err, content)
					}
				}
				if platform != "windows" {
					if info, err := os.Stat(filepath.Join(dest, binary)); err != nil || info.Mode()&0111 == 0 {
						t.Fatal("binary lost executable permission")
					}
				}
			})
		}
	}
}

func TestReleaseFailures(t *testing.T) {
	for _, tag := range []string{"", "../bad", "bad tag", "v0.0.1", "v20261213-unknown", "v20261213-abcd"} {
		cmd := releaseCommand(t, tag)
		if cmd.Run() == nil {
			t.Fatalf("accepted invalid release tag %q", tag)
		}
		if _, err := os.Stat(filepath.Join(cmd.Dir, "release")); !os.IsNotExist(err) {
			t.Fatalf("invalid tag %q produced output", tag)
		}
	}
	t.Run("compiler failure", func(t *testing.T) {
		cmd := releaseCommand(t, releaseTag)
		cmd.Env = append(cmd.Env, "FAIL_BUILD=1")
		if err := cmd.Run(); err == nil || cmd.ProcessState.ExitCode() != 7 {
			t.Fatalf("expected compiler exit code 7, got %v", err)
		}
		if files, err := os.ReadDir(filepath.Join(cmd.Dir, "release")); err != nil || len(files) != 0 {
			t.Fatalf("unexpected artifacts: %v, err=%v", files, err)
		}
	})
	t.Run("existing output", func(t *testing.T) {
		cmd := releaseCommand(t, releaseTag)
		dir := filepath.Join(cmd.Dir, "release")
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(dir, "keep")
		if err := os.WriteFile(marker, []byte("existing"), 0644); err != nil {
			t.Fatal(err)
		}
		if cmd.Run() == nil {
			t.Fatal("accepted existing output directory")
		}
		if data, err := os.ReadFile(marker); err != nil || string(data) != "existing" {
			t.Fatal("existing output changed")
		}
	})
}
