// Package version reports build metadata injected via -ldflags, falling back
// to the VCS information Go embeds in the binary.
package version

import "runtime/debug"

// Set with: -ldflags "-X github.com/wnnce/sipstage/internal/version.Version=v1.2.3 ..."
var (
	Version   = "dev"
	Commit    = ""
	BuildTime = ""
)

// Info is the build metadata exposed on /version and in startup logs.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildTime string `json:"build_time"`
	GoVersion string `json:"go_version"`
}

// Get returns the build metadata for the running binary.
func Get() Info {
	info := Info{Version: Version, Commit: Commit, BuildTime: BuildTime}
	if bi, ok := debug.ReadBuildInfo(); ok {
		info.GoVersion = bi.GoVersion
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				if info.Commit == "" {
					info.Commit = s.Value
				}
			case "vcs.time":
				if info.BuildTime == "" {
					info.BuildTime = s.Value
				}
			}
		}
	}
	return info
}
