package drbd

import (
	"os"
	"path/filepath"
	"testing"
)

// Fixtures are real `drbdsetup status --json` captured from the drbd-witness
// nixosTest (status-primary/status-witness); status-noquorum is the minority
// case (a primary that lost quorum), hand-built on the same captured schema.
func TestParseStatus(t *testing.T) {
	tests := []struct {
		fixture   string
		primary   bool
		quorate   bool
		connected int
	}{
		{"status-primary.json", true, true, 2},   // quorate primary, both peers connected
		{"status-witness.json", false, true, 2},  // diskless witness: secondary, quorate, 2 peers
		{"status-noquorum.json", true, false, 0}, // primary in the minority: no quorum, no peers
	}
	for _, tt := range tests {
		t.Run(tt.fixture, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", tt.fixture))
			if err != nil {
				t.Fatal(err)
			}
			got, err := ParseStatus(raw, "r0")
			if err != nil {
				t.Fatal(err)
			}
			if got.Primary != tt.primary || got.Quorate != tt.quorate || got.Connected != tt.connected {
				t.Errorf("ParseStatus(%s) = %+v; want Primary=%v Quorate=%v Connected=%d",
					tt.fixture, got, tt.primary, tt.quorate, tt.connected)
			}
		})
	}
}

func TestParseStatusErrors(t *testing.T) {
	if _, err := ParseStatus([]byte("not json"), "r0"); err == nil {
		t.Error("want error on malformed JSON")
	}
	if _, err := ParseStatus([]byte("[]"), "r0"); err == nil {
		t.Error("want error when the resource is absent from status")
	}
}

// PeerCounts reports configured peers vs. currently-connected — the deadman quorum gate inputs.
func TestPeerCounts(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "status-primary.json"))
	if err != nil {
		t.Fatal(err)
	}
	peers, connected, err := PeerCounts(raw)
	if err != nil {
		t.Fatal(err)
	}
	if peers != 2 || connected != 2 {
		t.Errorf("status-primary PeerCounts = (peers=%d, connected=%d), want (2, 2)", peers, connected)
	}

	// A configured-but-disconnected peer still counts toward the total (quorum denominator),
	// but not toward connected — so a node at the quorum edge is detectable.
	disconnected := []byte(`[{"name":"r0","role":"Primary","devices":[{"quorum":true}],` +
		`"connections":[{"connection-state":"Connected"},{"connection-state":"StandAlone"}]}]`)
	peers, connected, err = PeerCounts(disconnected)
	if err != nil {
		t.Fatal(err)
	}
	if peers != 2 || connected != 1 {
		t.Errorf("mixed PeerCounts = (peers=%d, connected=%d), want (2, 1)", peers, connected)
	}

	if _, _, err := PeerCounts([]byte("[]")); err == nil {
		t.Error("want error when status is empty")
	}
}
