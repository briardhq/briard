package host

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"briard.io/shared/notify"
)

// What the household reads across the starts of one PC. Each start asserts; the store keeps what is
// news.
func TestEmulatedAlerts(t *testing.T) {
	s := newAlertStore(filepath.Join(t.TempDir(), "alerts.json"), nil, quiet)
	for _, start := range []struct {
		name          string
		emulated, off bool
		open          string // the one key that needs attention after it, "" for none
		says          string
		records       int
	}{
		{"a PC that runs it", false, false, "", "", 0},
		{"virtualization off", true, true, virtualizationAlertKey, virtualizationPage, 1},
		{"still off", true, true, virtualizationAlertKey, virtualizationPage, 1},
		{"turned on", false, false, "", "", 2},
		{"the hypervisor runs, and qemu cannot use it", true, false, emulatedAlertKey, "slower", 3},
		{"and now it does not run", true, true, virtualizationAlertKey, virtualizationPage, 5},
		{"mended", false, false, "", "", 6},
	} {
		for _, a := range emulatedAlerts(start.emulated, start.off) {
			fireAlert(context.Background(), s, quiet, a)
		}
		recs, _ := s.snapshot()
		if len(recs) != start.records {
			t.Errorf("%s: %d records, want %d", start.name, len(recs), start.records)
		}
		at := notify.Attention(recs)
		if start.open == "" {
			if len(at) != 0 {
				t.Errorf("%s: %+v asks for attention", start.name, at)
			}
			continue
		}
		if len(at) != 1 || at[0].Key != start.open || !strings.Contains(at[0].Body, start.says) {
			t.Errorf("%s: %+v, want %s alone, saying %q", start.name, at, start.open, start.says)
		}
	}
	if !reportable(emulatedAlerts(true, false)[1]) || reportable(emulatedAlerts(true, true)[0]) {
		t.Error("only the one the household cannot mend is for a report")
	}
}
