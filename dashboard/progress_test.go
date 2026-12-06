package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"briard.io/shared/api"
	"briard.io/shared/dashboard"
)

// Live pull progress: the total from the host's pull record, finished layers from podman's store
// (only those created since the pull started), the layer in flight from the unit's private tmp --
// and no bar at all without a record.
func TestPullProgressAddsFinishedLayersAndTheOneInFlight(t *testing.T) {
	r := newRig(t)
	c := r.trust()
	must(t, os.Remove(filepath.Join(r.dir, "routes.json")))
	port := newFakePort()
	r.app.port = port
	root := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(root, "overlay-layers"), 0o755))
	must(t, os.MkdirAll(filepath.Join(root, "tmp"), 0o755))
	pullDir := t.TempDir()
	r.app.pulls = pullPaths{records: pullDir, layers: filepath.Join(root, "overlay-layers", "layers.json"), tmp: filepath.Join(root, "tmp")}
	// The record the host writes: the pull started a minute ago, 600 MB to download.
	started := time.Now().Add(-time.Minute).UTC()
	rec, _ := json.Marshal(dashboard.Pull{App: "home-assistant", Size: 600 << 20, InstalledSize: 2500 << 20, Started: started})
	must(t, os.WriteFile(filepath.Join(pullDir, "pull-home-assistant.json"), rec, 0o600))
	// podman's store: two layers from an OLD pull (before the start), two finished by this one.
	layers := []map[string]any{
		{"id": "a", "compressed-size": 100 << 20, "created": started.Add(-time.Hour).Format(time.RFC3339Nano)},
		{"id": "b", "compressed-size": 50 << 20, "created": started.Add(-time.Hour).Format(time.RFC3339Nano)},
		{"id": "c", "compressed-size": 120 << 20, "created": started.Add(10 * time.Second).Format(time.RFC3339Nano)},
		{"id": "d", "compressed-size": 80 << 20, "created": started.Add(20 * time.Second).Format(time.RFC3339Nano)},
	}
	raw, _ := json.Marshal(layers)
	must(t, os.WriteFile(r.app.pulls.layers, raw, 0o644))
	// The layer in flight: 40 MB under the pull unit's private tmp, plus a stranger's tmp that
	// must not count.
	inflight := filepath.Join(root, "tmp", "systemd-private-boot1-briard-home-assistant-app-image.service-XyZ", "tmp")
	must(t, os.MkdirAll(inflight, 0o755))
	must(t, os.WriteFile(filepath.Join(inflight, "storage123"), make([]byte, 40<<20), 0o600))
	other := filepath.Join(root, "tmp", "systemd-private-boot1-briard-mosquitto-broker-image.service-Abc", "tmp")
	must(t, os.MkdirAll(other, 0o755))
	must(t, os.WriteFile(filepath.Join(other, "storage9"), make([]byte, 5<<20), 0o600))

	r.do("POST", "/install/home-assistant", c, nil)
	<-port.waiting
	body := r.page(c)
	// 120 + 80 finished + 40 in flight = 240 of 600 -> 40 %.
	if !strings.Contains(body, ">Downloading</span>") || !strings.Contains(body, `<progress max="100" value="40" title="240 MB of 600 MB">`) {
		t.Errorf("the Installing card does not show the pull's progress: %s", body)
	}
	// The in-flight layer completes: tmp empties, the store gains it, the number does not fall.
	must(t, os.Remove(filepath.Join(inflight, "storage123")))
	layers = append(layers, map[string]any{"id": "e", "compressed-size": 40 << 20, "created": started.Add(30 * time.Second).Format(time.RFC3339Nano)})
	raw, _ = json.Marshal(layers)
	must(t, os.WriteFile(r.app.pulls.layers, raw, 0o644))
	if body = r.page(c); !strings.Contains(body, `value="40"`) {
		t.Errorf("progress fell when a layer moved from tmp to the store: %s", body)
	}
	// Every byte in: the last layers are unpacking, so the row says installing and its bar only
	// moves -- never 100 from bytes alone, and never a fraction held at its last percent.
	layers = append(layers, map[string]any{"id": "f", "compressed-size": 400 << 20, "created": started.Add(40 * time.Second).Format(time.RFC3339Nano)})
	raw, _ = json.Marshal(layers)
	must(t, os.WriteFile(r.app.pulls.layers, raw, 0o644))
	if body = r.page(c); !strings.Contains(body, ">Installing</span>") || !strings.Contains(body, "<progress></progress>") || strings.Contains(body, "<progress max=") {
		t.Errorf("with every byte in, the row still shows a fraction: %s", body)
	}
	// No record -- the host cleared it with the images in, and the app is starting: the row
	// says installing, and its bar only moves.
	must(t, os.Remove(filepath.Join(pullDir, "pull-home-assistant.json")))
	body = r.page(c)
	if !strings.Contains(body, ">Installing</span>") || !strings.Contains(body, "<progress></progress>") || strings.Contains(body, "<progress max=") {
		t.Errorf("without a pull record the row does not say installing with a moving bar: %s", body)
	}
	port.answer <- api.DirectiveOutcome{State: api.OutcomeFailed, Detail: "x"}
}

func TestGB(t *testing.T) {
	for n, want := range map[int64]string{621628919: "593 MB", 2486168064: "2.32 GB", 9981691: "10 MB", 4096: "4 kB"} {
		if got := gb(n); got != want {
			t.Errorf("gb(%d) = %q, want %q", n, got, want)
		}
	}
}
