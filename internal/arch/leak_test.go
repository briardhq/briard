package arch

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The V3.7c leak gate. The public repo is extracted from a private monorepo, so the
// audit that made the tree publishable has to become a standing check rather than a
// one-time read -- otherwise the next comment citing a private document, or the next
// operator address pasted into a fixture, walks straight back in.
//
// These live beside the architecture guards because they are the same shape: a rule
// that would otherwise be reviewer-argued, turned into a failing test. They run in
// public CI as part of `go test ./...`, which also means they guard against an
// outside contributor reintroducing a reference no local config could catch.
//
// Scope note: `publicTree` lists the directories that publish. In the private
// monorepo `cloud/` and `lab/` are deliberately absent from it -- they are the other
// side of the split (V3.7b) and are free to cite whatever they like.

// publicTree is the set of top-level directories that go to the public repo.
// Kept in sync with V3.7a's split; a directory missing here is simply unscanned,
// so add new public top-level dirs as they appear.
var publicTree = []string{
	"agent", "shared", "tlsproxy", "internal", "dummy-service",
	"guest-image", "nixosTest", "scripts",
}

// privateFiles are the cloud-coupled tests that live inside a public directory but
// go to the private repo (V3.7b chose to leave them in place rather than move them,
// so the boundary is a list rather than a path prefix). They may cite whatever they
// like. MUST stay in sync with nixosTest/outputs-private.nix, which is the primary
// declaration of this same set; after extraction these files are simply absent and
// the list goes inert.
var privateFiles = map[string]bool{
	"nixosTest/store.nix":                  true,
	"nixosTest/witness-proxy.nix":          true,
	"nixosTest/witness-proxy-bins.nix":     true,
	"nixosTest/witness-proxy-fence.nix":    true,
	"nixosTest/witness-proxy-gray.nix":     true,
	"nixosTest/witness-proxy-topology.nix": true,
	"nixosTest/witness-tap-link.nix":       true,
	"nixosTest/netbird-selfhost.nix":       true,
	"nixosTest/outputs-private.nix":        true,
}

// publicRootDocs are the top-level markdown files that publish. Listed explicitly
// rather than globbed, because the root also holds the private doc set (AGENTS.md).
//
// A new public root doc must be added here to be scanned. That is the fail-safe
// direction only because the list is short and reviewed; if the root grows, switch
// to globbing with an exclusion list instead.
var publicRootDocs = []string{
	"README.md", "ARCHITECTURE.md", "CONTRIBUTING.md", "SECURITY.md", "TRADEMARK.md",
}

// scanPublicSource calls fn for every line of every source file in the public tree.
// This file is skipped: it necessarily contains the very patterns it forbids.
func scanPublicSource(t *testing.T, fn func(path string, line int, text string)) {
	t.Helper()
	root := moduleRoot(t)
	for _, name := range publicRootDocs {
		b, err := os.ReadFile(filepath.Join(root, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			fn(name, i+1, line)
		}
	}
	for _, dir := range publicTree {
		base := filepath.Join(root, dir)
		if _, err := os.Stat(base); os.IsNotExist(err) {
			continue // tolerate a tree where the dir has not been created yet
		}
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			switch filepath.Ext(path) {
			case ".go", ".nix", ".sh", ".md":
			default:
				return nil
			}
			if filepath.Base(path) == "leak_test.go" {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			if privateFiles[filepath.ToSlash(rel)] {
				return nil
			}
			for i, line := range strings.Split(string(b), "\n") {
				fn(rel, i+1, line)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walking %s: %v", dir, err)
		}
	}
}

// TestNoPrivateDocReferences fails if public code cites a document that ships only
// with the private repo. A reader who follows such a reference hits nothing, which
// is worse than no citation at all -- and `internal/arch` was the worst offender
// before V3.7c repointed it (its own guards cited AGENTS.md five times).
//
// The contributor-facing invariants now live in CONTRIBUTING.md, which is public.
//
// NOT covered, and now deliberately so: `DESIGN §…`, ~124 occurrences. The original
// plan was to repoint them at ARCHITECTURE.md once V3.7e wrote it, but V3.7e's brief
// is a short, high-level document with no section numbering -- there is nothing for a
// `§7.4` to point AT, and inventing a parallel numbering just to host these
// references would be the tail wagging the dog.
//
// So they are treated as the internal TODO-ID markers are (B.42): provenance
// breadcrumbs, disclosed in CONTRIBUTING.md's "note on comment markers" rather than
// deleted. Every one of them sits beside a comment that already says what it means
// in plain language, so a reader loses nothing by ignoring it.
//
// Do not add `DESIGN` to the banned list without first repointing all ~124 sites.
func TestNoPrivateDocReferences(t *testing.T) {
	// Documents that exist only in the private repo.
	banned := []string{
		"AGENTS.md", "AGENTS §", "AGENTS)",
		"BUSINESS.md", "BUSINESS §",
		"FableReport", "LTSReport",
		"OSS.md", "OSS §",
	}
	// Epoch docs: `docs/V3.md`, `V1.md §5`, and similar.
	epochDoc := regexp.MustCompile(`V\d+\.md`)

	// Deliberately NOT checked: a bare `§4.2`-style reference. One such citation did
	// hide an AGENTS invariant inside a t.Errorf string (found and fixed in V3.7c),
	// but the pattern is ambiguous -- DESIGN.md also has §4.x sections, and every
	// other bare `§` in the tree is a DESIGN reference. A rule that fires on those
	// would be a false gate. The bare-§ population is subsumed by the DESIGN sweep
	// that V3.7e owes anyway.

	scanPublicSource(t, func(path string, line int, text string) {
		for _, b := range banned {
			if strings.Contains(text, b) {
				t.Errorf("%s:%d cites private doc %q; repoint at CONTRIBUTING.md or drop it\n\t%s",
					path, line, b, strings.TrimSpace(text))
			}
		}
		if m := epochDoc.FindString(text); m != "" {
			t.Errorf("%s:%d cites private epoch doc %q; repoint or drop it\n\t%s",
				path, line, m, strings.TrimSpace(text))
		}
	})
}

// TestNoOperatorIdentifiers fails if a maintainer's personal address or account name
// is baked into public source. V3.7c found exactly one (an ACME registration email
// in a Cloudflare acceptance test); the point of the gate is that the second one
// fails the build instead of shipping.
func TestNoOperatorIdentifiers(t *testing.T) {
	banned := []string{"chatzi.org", "kostas@"}
	scanPublicSource(t, func(path string, line int, text string) {
		for _, b := range banned {
			if strings.Contains(strings.ToLower(text), b) {
				t.Errorf("%s:%d contains operator identifier %q; use an env var with a project default\n\t%s",
					path, line, b, strings.TrimSpace(text))
			}
		}
	})
}

// TestNoSecretMaterial fails on key material or credentials committed to the public
// tree. This one is the unrecoverable failure the whole audit exists to prevent: a
// live token in a public repo cannot be withdrawn once pushed, only rotated.
//
// The tree was clean when this was written, so this guard is purely prospective.
func TestNoSecretMaterial(t *testing.T) {
	patterns := map[string]*regexp.Regexp{
		"private key block": regexp.MustCompile(`BEGIN (RSA |EC |DSA |OPENSSH |PGP )?PRIVATE KEY`),
		"certificate block": regexp.MustCompile(`BEGIN CERTIFICATE`),
		"github token":      regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{16,}`),
		"gitlab token":      regexp.MustCompile(`glpat-[A-Za-z0-9_-]{16,}`),
		"aws access key":    regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
		"slack token":       regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`),
		// Cloudflare API tokens are 40 chars of [A-Za-z0-9_-]; match only when it
		// is being assigned to something token-shaped, to stay off store hashes.
		"cloudflare token": regexp.MustCompile(`(?i)(cloudflare|cf)[_a-z]*token[\"'\s:=]+[A-Za-z0-9_-]{40}`),
	}
	scanPublicSource(t, func(path string, line int, text string) {
		for name, re := range patterns {
			if re.MatchString(text) {
				t.Errorf("%s:%d looks like committed %s; secrets belong in .env (gitignored), never the tree",
					path, line, name)
			}
		}
	})
}
