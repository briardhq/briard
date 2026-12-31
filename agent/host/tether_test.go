package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"briard.io/agent/nic"
)

// tetherRig is a machine with a tether to install: its install verb puts the shipped binary where
// its OS service would run it from, and what was asked of it is recorded in order.
type tetherRig struct {
	tetherInstall
	asked []string
	fail  error // what the next verb answers
}

func newTetherRig(t *testing.T) *tetherRig {
	d := t.TempDir()
	r := &tetherRig{tetherInstall: tetherInstall{
		shipped: filepath.Join(d, "agent", tetherExe), note: filepath.Join(d, "agent", "tether.installed"),
		installed: filepath.Join(d, "installed", tetherExe), config: filepath.Join(d, "etc", "tether", "config.json"),
	}}
	r.verb = func(_ context.Context, verb string) error {
		r.asked = append(r.asked, verb)
		if r.fail != nil {
			return r.fail
		}
		if verb == "uninstall" {
			return os.Remove(r.installed)
		}
		b, err := os.ReadFile(r.shipped)
		if err != nil {
			return err
		}
		return os.WriteFile(r.installed, b, 0o755)
	}
	r.restart = func(context.Context, func(string, ...any)) error {
		r.asked = append(r.asked, "restart")
		return nil
	}
	for _, p := range []string{r.shipped, r.installed} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func (r *tetherRig) put(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func hashed(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

var testKeys = map[string]any{"interface": "briard-priv0", "allow": nil, "advertise_address": "10.0.0.129"}

const testKeysFile = "{\n  \"advertise_address\": \"10.0.0.129\",\n  \"interface\": \"briard-priv0\"\n}\n"

// When a start of the agent installs tether, restarts it, or keeps its hands off: every pairing of
// the note, what is on the machine and the config it runs on.
func TestTetherConverges(t *testing.T) {
	const old = "an older config\n"
	for _, c := range []struct {
		name   string
		note   string // "" for none
		there  bool
		config string // "" for none
		asked  string
		noted  string
		kept   bool // the config is not the agent's to write
	}{
		{"a new node", "", false, "", "install", hashed("v2"), false},
		{"installed by somebody else", "", true, old, "", "", true},
		{"the one installed last", hashed("v2"), true, testKeysFile, "", hashed("v2"), false},
		{"its config changed", hashed("v2"), true, old, "restart", hashed("v2"), false},
		{"another release's", hashed("v1"), true, testKeysFile, "install", hashed("v2"), false},
		{"another release's, and its config changed", hashed("v1"), true, old, "install restart", hashed("v2"), false},
		{"removed since", hashed("v2"), false, "", "", hashed("v2"), true},
		{"removed since, and another release", hashed("v1"), false, "", "", hashed("v1"), true},
		{"cut short before the binary", tetherInstalling, false, "", "install", hashed("v2"), false},
		{"cut short after it", tetherInstalling, true, testKeysFile, "install restart", hashed("v2"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newTetherRig(t)
			r.put(t, r.shipped, "v2")
			if c.note != "" {
				r.put(t, r.note, c.note+"\n")
			}
			if c.there {
				r.put(t, r.installed, "whatever is there")
			}
			if c.config != "" {
				r.put(t, r.config, c.config)
			}
			if err := r.converge(context.Background(), testKeys, quiet); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(r.asked, " "); got != c.asked {
				t.Errorf("asked %q, want %q", got, c.asked)
			}
			note, _ := os.ReadFile(r.note)
			if got := strings.TrimSpace(string(note)); got != c.noted {
				t.Errorf("noted %q, want %q", got, c.noted)
			}
			want := testKeysFile
			if c.kept {
				want = c.config
			}
			if got, _ := os.ReadFile(r.config); string(got) != want {
				t.Errorf("config = %q, want %q", got, want)
			}
			// Whatever a start did, the next one has nothing left to do.
			r.asked = nil
			if err := r.converge(context.Background(), testKeys, quiet); err != nil || r.asked != nil {
				t.Errorf("a second start asked %q (%v), want nothing", r.asked, err)
			}
		})
	}
}

// An install that fails is tried again at the next start, and one with no tether to install is no
// failure: a local artifact dir carries none.
func TestTetherInstallIsRetried(t *testing.T) {
	r := newTetherRig(t)
	if err := r.converge(context.Background(), testKeys, quiet); err != nil || r.asked != nil {
		t.Fatalf("with none shipped: asked %q, %v", r.asked, err)
	}
	r.put(t, r.shipped, "v2")
	r.fail = errors.New("no systemctl")
	if err := r.converge(context.Background(), testKeys, quiet); err == nil {
		t.Fatal("a failed install was not reported")
	}
	r.fail, r.asked = nil, nil
	if err := r.converge(context.Background(), testKeys, quiet); err != nil || strings.Join(r.asked, " ") != "install" {
		t.Fatalf("the next start asked %q, %v; want the install again", r.asked, err)
	}
}

// The config is shared with the household: the agent's keys are set, and taken out where they do
// not apply, beside whatever else the file says.
func TestTetherConfigKeepsTheHouseholdsKeys(t *testing.T) {
	r := newTetherRig(t)
	r.put(t, r.config, `{"device": "/dev/serial/by-id/usb-one", "interface": "br0", "allow": ["10.0.0.0/24"], "baud": 115200}`)
	if changed, err := r.writeConfig(testKeys); err != nil || !changed {
		t.Fatalf("changed %v, %v", changed, err)
	}
	b, err := os.ReadFile(r.config)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"device": "/dev/serial/by-id/usb-one", "baud": 115200.0,
		"interface": "briard-priv0", "advertise_address": "10.0.0.129"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("config = %v, want %v", got, want)
	}
	// A file that says what it should is somebody's own words, and stays them.
	theirs := `{"allow":["10.0.0.0/24"],"interface":"br0","device":"/dev/ttyACM0"}`
	r.put(t, r.config, theirs)
	changed, err := r.writeConfig(map[string]any{"interface": "br0", "allow": []string{"10.0.0.0/24"}})
	if b, _ := os.ReadFile(r.config); err != nil || changed || string(b) != theirs {
		t.Errorf("rewritten as %q (changed %v, %v), want it left as %q", b, changed, err, theirs)
	}
}

// Who tether serves, by how the VM is reached: a link of its own is the whole restriction, and on a
// bridge, where the LAN arrives too, only the system subnet is let in.
func TestTetherKeys(t *testing.T) {
	base := Config{WitnessTap: "briard-priv0", SystemCIDR: "10.83.7.1/24", SystemHostCIDR: "10.83.7.129/32"}
	bridge := base.applySubstrate(nic.Selection{Bridge: true})
	bridge.net = &nic.Spec{Parent: "br0", Bridge: true}
	ndis := base.applySubstrate(nic.Selection{Ndis: true})
	ndis.net = &nic.Spec{Parent: "Wi-Fi", Ndis: true}
	unnumbered := base
	unnumbered.SystemHostCIDR = ""
	noLink := base
	noLink.WitnessTap = ""
	for _, c := range []struct {
		name string
		cfg  Config
		want map[string]any
	}{
		{"a private link", base, map[string]any{"interface": "briard-priv0", "allow": nil, "advertise_address": "10.83.7.129"}},
		{"a bridge", bridge, map[string]any{"interface": "br0", "allow": []string{"10.83.7.0/24"}, "advertise_address": "10.83.7.129"}},
		{"briard-ndis", ndis, map[string]any{"interface": nil, "allow": nil, "listen": "10.83.7.129:6638", "advertise_address": "10.83.7.129"}},
		{"no address yet", unnumbered, nil},
		{"no network of ours", noLink, nil},
	} {
		if got := c.cfg.tetherKeys(); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A reinstall of briard brings back a tether somebody removed, and does not take one that is there
// for the household's.
func TestTetherForgetsOnlyTheRemovedOne(t *testing.T) {
	for _, there := range []bool{true, false} {
		r := newTetherRig(t)
		r.put(t, r.note, hashed("v2")+"\n")
		if there {
			r.put(t, r.installed, "v2")
		}
		if err := r.forget(); err != nil {
			t.Fatal(err)
		}
		if exists(r.note) != there {
			t.Errorf("with tether there=%v the note is there=%v", there, exists(r.note))
		}
	}
}

// The uninstall takes tether's config with it, and leaves one briard did not install as it is.
func TestTetherRemovesOnlyItsOwn(t *testing.T) {
	r := newTetherRig(t)
	r.put(t, r.installed, "theirs")
	r.put(t, r.config, "{}")
	if err := r.remove(context.Background(), quiet); err != nil || r.asked != nil || !exists(r.config) {
		t.Errorf("the household's: asked %q, %v, config there %v", r.asked, err, exists(r.config))
	}
	r.put(t, r.note, hashed("v2")+"\n")
	r.fail = errors.New("it will not stop")
	if err := r.remove(context.Background(), quiet); err == nil || !exists(r.note) {
		t.Errorf("a failed uninstall: %v, note there %v; want the error and the note, to run again", err, exists(r.note))
	}
	r.fail, r.asked = nil, nil
	if err := r.remove(context.Background(), quiet); err != nil || strings.Join(r.asked, " ") != "uninstall" {
		t.Errorf("briard's own: asked %q, %v", r.asked, err)
	}
	for _, p := range []string{r.installed, filepath.Dir(r.config), r.note} {
		if exists(p) {
			t.Errorf("%s is still there", p)
		}
	}
}
