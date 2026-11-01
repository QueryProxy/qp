package cli

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

func (a *App) versionString() string {
	if v := a.Build.Version; v != "" && v != "dev" {
		return v
	}

	// A `go install` build carries the module version instead of a linker flag.
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}

	return "dev"
}

func (a *App) version(args []string) error {
	if len(args) > 0 {
		return usageError{"version takes no arguments"}
	}

	line := "qp " + a.versionString()

	if a.Build.Commit != "" || a.Build.Date != "" {
		line += fmt.Sprintf(" (commit %s, built %s)", orUnknown(a.Build.Commit), orUnknown(a.Build.Date))
	}

	fmt.Fprintf(a.Stdout, "%s %s/%s %s\n", line, runtime.GOOS, runtime.GOARCH, runtime.Version())

	return nil
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}

	return s
}
