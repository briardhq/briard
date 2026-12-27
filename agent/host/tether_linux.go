package host

import "path/filepath"

// tether's names on Linux, fixed by its own install (`briard-tether install`, as root).
const (
	tetherExe  = "briard-tether"
	tetherUnit = "briard-tether.service"
)

func tetherInstalledPath(prefix string) string { return filepath.Join(prefix, tetherExe) }

func tetherConfigPath() string { return "/etc/tether/config.json" }
