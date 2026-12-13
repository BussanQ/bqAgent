// Package version identifies the running binary, independent of the workspace.
package version

import (
	"runtime/debug"
	"time"
)

// build is set by the project's build scripts with -ldflags -X.
var build string

func init() {
	if build != "" {
		return
	}
	// Plain go build records the commit time, but not the build date.
	build = "dev"
	if info, ok := debug.ReadBuildInfo(); ok {
		build = vcsVersion(info.Settings)
	}
}

func String() string { return build }

func vcsVersion(settings []debug.BuildSetting) string {
	var revision, timestamp string
	for _, setting := range settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.time":
			timestamp = setting.Value
		}
	}
	committed, err := time.Parse(time.RFC3339, timestamp)
	if err != nil || len(revision) < 7 {
		return "dev"
	}
	return committed.In(time.FixedZone("UTC+8", 8*60*60)).Format("v20060102-") + revision[:7]
}
