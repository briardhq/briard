package host

import (
	"os"
	"path/filepath"
)

// tether's names on Windows, fixed by its own install. The binary its service runs is under
// Program Files, where only an administrator can replace it, and not in briard's own tree.
const (
	tetherExe  = "briard-tether.exe"
	tetherUnit = "briard-tether"
)

func tetherInstalledPath(string) string {
	dir := os.Getenv("ProgramFiles")
	if dir == "" {
		dir = `C:\Program Files`
	}
	return filepath.Join(dir, "briard", tetherExe)
}

func tetherConfigPath() string {
	dir := os.Getenv("ProgramData")
	if dir == "" {
		dir = `C:\ProgramData`
	}
	return filepath.Join(dir, "tether", "config.json")
}
