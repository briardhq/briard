package docker

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"slices"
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

// The two files a new project is filled with, ours, and what ours may replace: Arcane's own
// defaults, which it writes where none is, and, once ours changes, each earlier text of ours.
// The project needs no variables, so its environment file is empty.
var templates = []struct {
	name, ours string
	replaces   []string
}{
	{".compose.template", composeTemplate, []string{arcaneCompose}},
	{".env.template", "", []string{arcaneEnv}},
}

// writeTemplates puts our templates in place, as Arcane puts its own: where a file is
// positively absent, or still one we may replace. A file the household changed in Arcane's
// page is kept, and one that cannot be read is left as it is.
func writeTemplates(ctx context.Context, x Executor) error {
	for _, t := range templates {
		path := TemplatesDir + "/" + t.name
		raw, err := x.ReadFile(path)
		switch {
		case err == nil && !slices.Contains(t.replaces, string(raw)):
			continue
		case err != nil && !errors.Is(err, fs.ErrNotExist):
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

// Arcane's defaults, as Arcane 3.2.1 writes them (pkg/projects/fs_templates.go).
const arcaneCompose = `services:
  nginx:
    image: nginx:alpine
    container_name: nginx_service
    ports:
      - "${NGINX_HOST_PORT:-8080}:80"
    volumes:
      - nginx_data:/usr/share/nginx/html
    restart: unless-stopped

volumes:
  nginx_data:
    driver: local
`

const arcaneEnv = `# Project variables
# These values are interpolated into compose.yaml.
# Example syntax in compose.yaml:
#   ports:
#     - "${NGINX_HOST_PORT:-8080}:80"

# Host port that serves the nginx container
NGINX_HOST_PORT=8080
`
