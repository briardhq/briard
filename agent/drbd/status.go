package drbd

import (
	"encoding/json"
	"fmt"

	"briard.io/shared/model"
)

// statusResource is the subset of `drbdsetup status --json` the agent reads.
// encoding/json ignores the rest. The keys match real drbd-utils 9.x output,
// captured as the testdata fixtures from the nixosTest (DESIGN §9.1).
type statusResource struct {
	Name    string `json:"name"`
	Role    string `json:"role"`
	Devices []struct {
		Quorum bool `json:"quorum"`
	} `json:"devices"`
	Connections []struct {
		ConnectionState string `json:"connection-state"`
	} `json:"connections"`
}

// ParseStatus reads `drbdsetup status --json` output for the named resource into
// a QuorumState — the ground truth the agent follows (DESIGN §2): is this node the
// primary, does it currently have quorum, how many peers are connected. It only
// reads; it never decides or drives the lifecycle (AGENTS §4.2).
func ParseStatus(raw []byte, resource string) (model.QuorumState, error) {
	var resources []statusResource
	if err := json.Unmarshal(raw, &resources); err != nil {
		return model.QuorumState{}, fmt.Errorf("drbd: parse status: %w", err)
	}
	for _, r := range resources {
		if r.Name != resource {
			continue
		}
		// Quorum is per-device; any volume without quorum means this node cannot
		// write (on-no-quorum=io-error, §2) — treat the whole node as non-quorate.
		quorate := len(r.Devices) > 0
		for _, d := range r.Devices {
			if !d.Quorum {
				quorate = false
			}
		}
		connected := 0
		for _, c := range r.Connections {
			if c.ConnectionState == "Connected" {
				connected++
			}
		}
		return model.QuorumState{
			Primary:   r.Role == "Primary",
			Quorate:   quorate,
			Connected: connected,
		}, nil
	}
	return model.QuorumState{}, fmt.Errorf("drbd: resource %q not in status", resource)
}
