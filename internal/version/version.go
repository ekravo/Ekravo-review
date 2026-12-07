// Package version reports the build metadata stamped into the binary.
package version

import "runtime/debug"

// DevVersion is the version an unstamped local build reports. Release builds
// override Version, Commit, and Date with -ldflags (the Makefile, Dockerfile,
// and release workflow all do this).
const DevVersion = "0.1.0-dev"

// Set by -ldflags at build time.
var (
	Version = DevVersion
	Commit  = "none"
	Date    = "unknown"
)

// init fills Version from the module version for binaries installed with
// `go install module@version`, which carries a version in its build info but no
// -ldflags stamp. An explicit -ldflags value always wins; a `(devel)` build
// keeps DevVersion.
func init() {
	module := ""
	if info, ok := debug.ReadBuildInfo(); ok {
		module = info.Main.Version
	}
	Version = resolveVersion(Version, module)
}

// resolveVersion picks the version to report. It is a pure function so the
// precedence rule is testable without rebuilding the test binary.
func resolveVersion(stamped, module string) string {
	if stamped != "" && stamped != DevVersion {
		return stamped
	}
	if module != "" && module != "(devel)" {
		return module
	}
	return DevVersion
}
