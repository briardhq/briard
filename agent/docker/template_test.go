package docker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// Our templates are written where none is and over Arcane's own defaults; one the household
// changed in Arcane's page, and one already ours, are left as they are.
func TestTheTemplatesReplaceOnlyWhatIsNotTheHouseholds(t *testing.T) {
	compose, env := TemplatesDir+"/.compose.template", TemplatesDir+"/.env.template"
	for name, c := range map[string]struct {
		before, after map[string]string
		writes        bool
	}{
		"none":       {map[string]string{}, map[string]string{compose: composeTemplate, env: ""}, true},
		"Arcane's":   {map[string]string{compose: arcaneCompose, env: arcaneEnv}, map[string]string{compose: composeTemplate, env: ""}, true},
		"changed":    {map[string]string{compose: "services: {}\n", env: "A=1\n"}, map[string]string{compose: "services: {}\n", env: "A=1\n"}, false},
		"ours":       {map[string]string{compose: composeTemplate, env: ""}, map[string]string{compose: composeTemplate, env: ""}, false},
		"one of two": {map[string]string{compose: "services: {}\n", env: arcaneEnv}, map[string]string{compose: "services: {}\n", env: ""}, true},
	} {
		t.Run(name, func(t *testing.T) {
			x := &fake{files: map[string]string{}}
			for k, v := range c.before {
				x.files[k] = v
			}
			if err := writeTemplates(context.Background(), x); err != nil {
				t.Fatal(err)
			}
			for k, v := range c.after {
				if x.files[k] != v {
					t.Errorf("%s is %q, want %q", k, x.files[k], v)
				}
			}
			if wrote := len(x.runs) > 0; wrote != c.writes {
				t.Errorf("wrote %t, want %t: %v", wrote, c.writes, x.runs)
			}
			if c.writes && !slices.ContainsFunc(x.runs, func(r string) bool { return strings.HasPrefix(r, "sync -f "+TemplatesDir) }) {
				t.Errorf("a template was written and not made durable: %v", x.runs)
			}
		})
	}
}

// A template that cannot be read is not replaced: it may be the household's.
func TestATemplateNotReadIsNeverReplaced(t *testing.T) {
	x := &fake{files: map[string]string{}, readErr: errors.New("input/output error")}
	if err := writeTemplates(context.Background(), x); err == nil || len(x.runs) > 0 {
		t.Fatalf("an unreadable template: err %v, ran %v", err, x.runs)
	}
}

// The first Prepare puts the templates in place, Arcane's to read and to change.
func TestPrepareWritesTheTemplates(t *testing.T) {
	x := &fake{files: map[string]string{}}
	if err := Prepare(context.Background(), x, entry()); err != nil {
		t.Fatal(err)
	}
	if x.files[TemplatesDir+"/.compose.template"] != composeTemplate || !slices.Contains(x.runs, "chown "+arcaneUser+" "+TemplatesDir+"/.compose.template.new") {
		t.Errorf("the template is not Arcane's to read: %v", x.runs)
	}
}
