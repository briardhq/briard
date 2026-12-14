package esphome

import "testing"

// A month's patch releases and their revisions share a release; the next month is another.
func TestReleaseIsTheMonth(t *testing.T) {
	for _, c := range []struct{ version, want string }{
		{"2026.11.0", "2026.11"},
		{"2026.11.3", "2026.11"},
		{"2026.11.3.1", "2026.11"},
		{"2026.12.0", "2026.12"},
		{"2027.1.0", "2027.1"},
		{"dev", "dev"},
	} {
		if got := Release(c.version); got != c.want {
			t.Errorf("Release(%q) = %q, want %q", c.version, got, c.want)
		}
	}
	if Release("2026.11.3") == Release("2026.12.0") {
		t.Error("two months share a release")
	}
}
