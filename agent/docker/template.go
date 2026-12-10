package docker

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"briard.io/agent/appdir"
)

// composeTemplate is what a new project in Arcane starts as: a container serving a folder of the
// household's files on a port, with a volume of its own, the two places a project keeps data.
//
//go:embed compose.template
var composeTemplate string

// TemplatesDir is Arcane's templates directory as the guest sees it, where the two files a new
// project is filled with live.
const TemplatesDir = ArcaneDataDir + "/templates"

// The two files a new project is filled with, and ours. The project needs no variables, so its
// environment file is empty. Prepare runs before Arcane's first start, so ours are there before
// Arcane would write its own.
var templates = []struct{ name, ours string }{
	{".compose.template", composeTemplate},
	{".env.template", ""},
}

// writeTemplates puts our templates in place where a file is positively absent, as Arcane puts
// its own. A file there is the household's to change in Arcane's page and is kept, and one that
// cannot be read is left as it is.
func writeTemplates(ctx context.Context, x Executor) error {
	for _, t := range templates {
		path := TemplatesDir + "/" + t.name
		_, err := x.ReadFile(path)
		if err == nil {
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("docker: read %s: %w", path, err)
		}
		if _, err := x.Run(ctx, "mkdir", "-p", TemplatesDir); err != nil {
			return fmt.Errorf("docker: %s: %w", TemplatesDir, err)
		}
		if err := appdir.Write(ctx, x, path, []byte(t.ours), arcaneUser, "0644"); err != nil {
			return fmt.Errorf("docker: the template: %w", err)
		}
		// On the replicated volume, where a guest stop is a power cut: an empty file left by one
		// would be kept as the household's.
		if out, err := x.Run(ctx, "sync", "-f", path); err != nil {
			return fmt.Errorf("docker: sync %s: %w: %s", path, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}
