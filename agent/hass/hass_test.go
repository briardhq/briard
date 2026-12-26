package hass

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"briard.io/shared/casa"
	"briard.io/shared/dashboard"
	"briard.io/shared/manifest"
	"briard.io/shared/routes"
)

const image = "ghcr.io/home-assistant/home-assistant@sha256:1111111111111111111111111111111111111111111111111111111111111111"

func ha() manifest.Manifest {
	return manifest.Manifest{
		Name:    Name,
		Version: "2026.7.1",
		Containers: []manifest.Container{{
			Name: "app", Image: image, Mounts: []manifest.Mount{{Tier: manifest.TierData, Dir: "app", Path: "/config"}},
			Primary: true, Port: 8123, HealthPath: "/manifest.json",
		}},
	}
}

// fake records every command and every write, and can be told to fail one command.
type fake struct {
	files map[string]string
	runs  [][]string
	fail  func(name string, args []string) error
	// extracted is what a `podman cp` out of the image yields. "" models the copy producing
	// nothing readable -- a directory, or a path that moved.
	extracted string
	// dirs are what a `podman cp` that yielded no file made: a directory, empty as far as the
	// code can tell, until `rm -rf` takes it.
	dirs map[string]bool
}

// withImage is a fake whose image hands over a plausible s6 run script.
func withImage() *fake {
	return &fake{extracted: "#!/usr/bin/with-contenv bashio\nexec python3 -m homeassistant\n"}
}

func (f *fake) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.runs = append(f.runs, append([]string{name}, args...))
	if f.fail != nil {
		if err := f.fail(name, args); err != nil {
			return []byte("boom"), err
		}
	}
	// `mv` is modelled, because atomic-rename is the property under test: a caller that
	// forgets it would leave the content at the .new path and this fake would show it.
	if name == "mv" && len(args) == 3 && args[0] == "-f" {
		if v, ok := f.files[args[1]]; ok {
			delete(f.files, args[1])
			f.files[args[2]] = v
		}
	}
	// `podman cp` is modelled too, because what it produced is checked: the extraction has
	// to come back as a readable, non-empty file or it is refused. extracted lets a test say
	// what the image handed over -- including nothing at all.
	if name == "podman" && len(args) == 3 && args[0] == "cp" {
		if f.extracted != "" {
			f.WriteFile(args[2], []byte(f.extracted))
		} else {
			if f.dirs == nil {
				f.dirs = map[string]bool{}
			}
			f.dirs[args[2]] = true
		}
	}
	if name == "rm" {
		for _, a := range args {
			delete(f.dirs, a)
		}
	}
	return nil, nil
}

func (f *fake) WriteFile(path string, data []byte) error {
	if f.files == nil {
		f.files = map[string]string{}
	}
	f.files[path] = string(data)
	return nil
}

func (f *fake) ReadFile(path string) ([]byte, error) {
	if v, ok := f.files[path]; ok {
		return []byte(v), nil
	}
	return nil, errors.New("no such file")
}

func (f *fake) Stat(p string) (fs.FileInfo, error) {
	if f.dirs[p] {
		return fileInfo{name: filepath.Base(p), mode: fs.ModeDir | 0o755}, nil
	}
	return statIn(f.files, p)
}

func (f *fake) ListDir(p string) ([]string, error) {
	if f.dirs[p] {
		return nil, nil
	}
	return listIn(f.files, p)
}

func (f *fake) ran(argv ...string) bool {
	for _, r := range f.runs {
		if len(r) != len(argv) {
			continue
		}
		same := true
		for i := range r {
			if r[i] != argv[i] {
				same = false
			}
		}
		if same {
			return true
		}
	}
	return false
}

// TestPrepareMaterialisesTheChannel: after one Prepare the node holds everything the container
// will bind — a token, the mint, our wrapper, and the image's own run extracted out of the
// digest the manifest pins.
func TestPrepareMaterialisesTheChannel(t *testing.T) {
	f := withImage()
	if err := Prepare(context.Background(), f, ha(), 1883, 6052); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	for _, p := range []string{TokenPath, scriptPath, planterPath, notifierPath, wrapperPath, implPath} {
		if _, ok := f.files[p]; !ok {
			t.Fatalf("%s was not written (files: %v)", p, f.files)
		}
		// Every write lands through a rename, so nothing may be left at the staging name —
		// truncating a live bind-mount source in place is what this avoids.
		if _, ok := f.files[p+".new"]; ok {
			t.Fatalf("%s was left at its staging name; the rename did not happen", p)
		}
	}
	if !f.ran("podman", "cp", extractCtr+":"+s6Run, originalPath+".new") {
		t.Fatalf("the image's own run was not extracted; ran: %v", f.runs)
	}
	if !f.ran("podman", "create", "--name", extractCtr, image) {
		t.Fatalf("extraction did not stage the manifest's pinned image; ran: %v", f.runs)
	}
	// Created and removed, never started: nothing from the image executes here.
	if f.ran("podman", "start", extractCtr) {
		t.Fatalf("the extraction container was started")
	}
	if !f.ran("podman", "rm", "-f", extractCtr) {
		t.Fatalf("the extraction container was not removed; ran: %v", f.runs)
	}
	if !f.ran("chmod", "700", Dir) {
		t.Fatalf("%s was not made private; ran: %v", Dir, f.runs)
	}
	if !f.ran("chmod", "0600", TokenPath+".new") {
		t.Fatalf("the token was not written 0600; ran: %v", f.runs)
	}
	if !f.ran("chmod", "0755", wrapperPath+".new") {
		t.Fatalf("the wrapper was not made executable; ran: %v", f.runs)
	}
}

// TestPrepareIsOnlyForHomeAssistant: the knowledge in this package is keyed on the catalog name,
// so every other app must come out of Prepare untouched — no directory, no podman, nothing.
func TestPrepareIsOnlyForHomeAssistant(t *testing.T) {
	m := ha()
	m.Name = "sample-app"
	f := &fake{}
	if err := Prepare(context.Background(), f, m, 1883, 6052); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if len(f.runs) != 0 || len(f.files) != 0 {
		t.Fatalf("an app that is not %s was touched: runs=%v files=%v", Name, f.runs, f.files)
	}
	if v := Volumes(m, m.Containers[0]); v != nil {
		t.Fatalf("Volumes for %q = %v, want none", m.Name, v)
	}
}

// TestTokenIsEnsuredNotRotated: converge runs on every install and every promotion. A value that
// changed under a container already running would break every consumer until something restarted
// Home Assistant, so a token that is already there survives. Rotation comes from tmpfs — a guest
// reboot clears /run, and nothing is running then either.
func TestTokenIsEnsuredNotRotated(t *testing.T) {
	f := withImage()
	ctx := context.Background()
	if err := Prepare(ctx, f, ha(), 1883, 6052); err != nil {
		t.Fatalf("first Prepare: %v", err)
	}
	first := f.files[TokenPath]
	if err := Prepare(ctx, f, ha(), 1883, 6052); err != nil {
		t.Fatalf("second Prepare: %v", err)
	}
	if f.files[TokenPath] != first {
		t.Fatalf("the token rotated under a running container: %q -> %q", first, f.files[TokenPath])
	}
}

// TestShortTokenIsReplaced: a truncated or empty file is not a token we wrote, and minting the
// empty string as a credential is the failure worth being explicit about. (The mint refuses it
// too — this is the node-side half of the same guard.)
func TestShortTokenIsReplaced(t *testing.T) {
	f := withImage()
	f.files = map[string]string{TokenPath: "\n"}
	if err := Prepare(context.Background(), f, ha(), 1883, 6052); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := strings.TrimSpace(f.files[TokenPath]); len(got) != 2*tokenBytes {
		t.Fatalf("token = %q (%d chars), want %d hex chars", got, len(got), 2*tokenBytes)
	}
}

// TestPrepareFailsLoudly: the alternative to an error is a rendered unit naming a bind source that
// does not exist. Measured: the runtime creates the missing source as a root-owned directory, then
// refuses to start the container onto a file, and the path stays poisoned for the next Prepare (a
// file has to go where a directory now sits). A failed converge is strictly better than one that
// half-succeeds and cannot recover.
func TestPrepareFailsLoudly(t *testing.T) {
	f := &fake{fail: func(name string, args []string) error {
		if name == "podman" && len(args) > 0 && args[0] == "cp" {
			return errors.New("exit status 125")
		}
		return nil
	}}
	err := Prepare(context.Background(), f, ha(), 1883, 6052)
	if err == nil {
		t.Fatal("a failed extraction was swallowed")
	}
	if !strings.Contains(err.Error(), s6Run) {
		t.Fatalf("the error does not say what could not be extracted: %v", err)
	}
}

// TestVolumesAreTheImageSpecificBinds: the half of Home Assistant's binds that is Home Assistant
// knowledge -- the s6 wrapper over a path only this image has, and the node's alert copy for the
// integration's Repairs mirror. The app directory at /briard is the product's general shape and
// agent/apps writes it, so it must not appear here. Every source is outside /config, so HA's
// restore wipe (which clears the config directory wholesale) never sees them.
func TestVolumesAreTheImageSpecificBinds(t *testing.T) {
	got := Volumes(ha(), ha().Containers[0])
	want := []string{
		"/run/briard/home-assistant/run:/etc/services.d/home-assistant/run:ro",
		"/run/briard/alerts:/briard-alerts:ro",
	}
	for _, v := range got {
		if strings.HasSuffix(v, ":"+mountPoint+":ro") {
			t.Errorf("the service directory mount is still written here: %q -- it belongs to agent/apps", v)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("Volumes = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Volumes[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	for _, v := range got {
		if strings.HasPrefix(v, "/config") || strings.Contains(v, ":/config") {
			t.Fatalf("%q puts a bind source or target under /config, which HA's restore wipes", v)
		}
	}
}

// TestWrapperHandsOverToTheImagesOwnScript: the wrapper must exec the extracted original, never a
// copy of Home Assistant's launch line written by us: a copy drifts the day upstream moves the s6
// furniture, on every node at once.
func TestWrapperHandsOverToTheImagesOwnScript(t *testing.T) {
	if !strings.Contains(wrapperSource, "exec "+mountPoint+"/run.original") {
		t.Fatalf("the wrapper does not hand over to the extracted original:\n%s", wrapperSource)
	}
	if strings.Contains(wrapperSource, "python3 -m homeassistant") {
		t.Fatalf("the wrapper launches Home Assistant itself instead of relaying:\n%s", wrapperSource)
	}
	// The mint can never fail the app.
	if !strings.Contains(wrapperSource, "|| true") {
		t.Fatalf("the mint is not fenced; a token failure would stop HA from starting:\n%s", wrapperSource)
	}
	// The paths the wrapper uses are the ones the binds actually deliver.
	for _, p := range []string{mountPoint + "/ensure-token.py", mountPoint + "/token", alertsMount + "/" + filepath.Base(dashboard.AppsPath)} {
		if !strings.Contains(wrapperSource, p) {
			t.Fatalf("the wrapper does not use %s:\n%s", p, wrapperSource)
		}
	}
}

// TestMintAsksForAdminAndPrunes: the two properties of the mint that are not obvious from
// reading it run. Admin is what makes the token able to act — measured, reading config entries
// does not need it, but `/api/services/...` returns 401 without it — and a system user is only
// admin through that group. The prune is what revokes a token resurrected by a backup restore.
func TestMintAsksForAdminAndPrunes(t *testing.T) {
	for _, want := range []string{"GROUP_ID_ADMIN", "async_remove_refresh_token", "TOKEN_TYPE_SYSTEM"} {
		if !strings.Contains(scriptSource, want) {
			t.Fatalf("the mint does not use %s", want)
		}
	}
	// hass.async_stop() is a no-op on a HomeAssistant that was never started, so it flushes
	// nothing; the final-write event is what the delayed store save is waiting for. Without it the
	// auth store is never written.
	if !strings.Contains(scriptSource, "EVENT_HOMEASSISTANT_FINAL_WRITE") {
		t.Fatal("the mint does not flush the auth store; nothing would be persisted")
	}
	// The bootstrap is borrowed, not copied, and this assertion keeps it so. An upgrade mints under
	// the old image (the readiness baseline) and under the new one, and the setup HA needs before
	// its auth store loads differs between them: from 2026 the load requires a
	// device_registry.async_setup that earlier releases lack, so a hand-written copy raises
	// AttributeError on one end of the range and RuntimeError on the other. Passing our mint as the
	// callback of HA's own `scripts/auth.run_command` makes the version-sensitive part someone
	// else's to maintain and leaves this file no version branch at all.
	if !strings.Contains(scriptSource, "ha_auth.run_command(") {
		t.Fatal("the mint no longer borrows HA's own bootstrap; a copy of it drifts per release")
	}
	// Checked on the imports, not on prose: the script's docstring names the symbols a copy would
	// use, so a substring search over the whole file would match its own explanation.
	for _, copied := range []string{
		"from homeassistant.auth import auth_manager_from_config",
		"from homeassistant.helpers import device_registry",
		"from homeassistant.core import HomeAssistant",
	} {
		if strings.Contains(scriptSource, copied) {
			t.Fatalf("the mint still imports %q, so it is rebuilding the bootstrap by hand", copied)
		}
	}
}

// TestExtractionRefusesWhatIsNotAScript: `podman cp` copies a directory as happily as a file, and
// a native s6-rc service is a directory holding a `run`, so a layout change that turned this path
// into a directory would otherwise mount a directory over Home Assistant's run script: the same
// unstartable container a missing bind source produces. Anything not read back as a non-empty file
// is refused.
func TestExtractionRefusesWhatIsNotAScript(t *testing.T) {
	for _, tc := range []struct{ name, extracted string }{
		{"nothing readable", ""},
		{"an empty file", ""},
	} {
		f := &fake{extracted: tc.extracted}
		err := Prepare(context.Background(), f, ha(), 1883, 6052)
		if err == nil {
			t.Fatalf("%s: extraction was accepted", tc.name)
		}
		if _, ok := f.files[originalPath]; ok {
			t.Fatalf("%s: a bad extraction was installed anyway", tc.name)
		}
	}
}

// TestExtractionFailureNamesTheLayout is the whole of this package's breadth, and it is diagnostic,
// never adaptive: the bind path is fixed when the unit is rendered, before this code can look at
// anything, and an upstream layout change is meant to fail a blessed image in catalog CI, not be
// papered over on a household's node. The search makes that CI failure name the layout the image
// actually has (including the native s6-rc tree a migration off the legacy one would use) instead
// of an errno.
func TestExtractionFailureNamesTheLayout(t *testing.T) {
	f := &fake{}
	// The image answers the layout probe but not the script itself: the shape of an s6 service that
	// moved.
	f.fail = func(name string, args []string) error {
		if name == "podman" && len(args) == 3 && args[0] == "cp" && strings.HasSuffix(args[1], s6Run) {
			return errors.New("exit status 125")
		}
		return nil
	}
	err := Prepare(context.Background(), f, ha(), 1883, 6052)
	if err == nil {
		t.Fatal("a failed extraction was accepted")
	}
	for _, root := range serviceRoots {
		if !strings.Contains(err.Error(), root) {
			t.Fatalf("the error does not report %s, so a layout change reads as an errno: %v", root, err)
		}
	}
	// And it must have looked rather than guessed.
	if !f.ran("podman", "cp", extractCtr+":/etc/s6-overlay/s6-rc.d", Dir+"/layout") {
		t.Fatalf("the native s6-rc tree was never probed; ran: %v", f.runs)
	}
}

// TestPrepareMaterialisesTheIntegration — briard's own integration is delivered the same way the
// mint is, and the broker's port is substituted rather than hardcoded: it belongs to the other
// app, so it arrives from the registry, and this checks that it lands.
func TestPrepareMaterialisesTheIntegration(t *testing.T) {
	f := withImage()
	if err := Prepare(context.Background(), f, ha(), 1883, 6052); err != nil {
		t.Fatal(err)
	}
	src, ok := f.files[implPath]
	if !ok {
		t.Fatalf("the implementation was not materialised; the stub would find nothing to import")
	}
	if strings.Contains(src, mqttPortToken) {
		t.Error("the integration kept its placeholder; it would dial a port that is not a number")
	}
	if !strings.Contains(src, "BROKER_PORT = 1883") {
		t.Error("the broker's port did not reach the integration")
	}
	if strings.Contains(src, esphomePortToken) || !strings.Contains(src, "ESPHOME_PORT = 6052") {
		t.Error("ESPHome's dashboard's port did not reach the integration")
	}
	// The Repairs mirror's two facts arrive the same way: where the alert copy is inside the
	// container (the bind Volumes writes) and the dashboard its issues link to.
	if !strings.Contains(src, `ALERTS_PATH = "/briard-alerts/alerts.json"`) || !strings.Contains(src, `DASHBOARD_URL = "http://briard.local/"`) {
		t.Error("the alert copy's path or the dashboard's address did not reach the integration")
	}
	// And where the external URL is read, inside the app directory's bind.
	if !strings.Contains(src, `EXTERNAL_URL_PATH = "/briard/external-url"`) {
		t.Error("the external URL's path did not reach the integration")
	}
	// An issue's words are translation keys read from beside the stub, so the stub carries them.
	if tr := f.files[stubDir+"/translations/en.json"]; !strings.Contains(tr, `"alert"`) || !strings.Contains(tr, "{title}") || !strings.Contains(tr, "{body}") {
		t.Errorf("the issue translation was not staged with the alert's placeholders: %q", tr)
	}
	// Briard's mark, for the integration page and the Repairs issues: PNGs, as Home Assistant's
	// brands server reads them from beside the package.
	for _, p := range []string{stubDir + "/brand/icon.png", stubDir + "/brand/icon@2x.png"} {
		if !strings.HasPrefix(f.files[p], "\x89PNG") {
			t.Errorf("%s was not staged as a PNG", p)
		}
	}
	// The integration page's one link (its help button, the manifest's documentation) opens this
	// home's dashboard, at the same name the installer prints.
	if want := `"documentation": "http://` + routes.BareFlockHostName + `/"`; !strings.Contains(stubManifest, want) {
		t.Errorf("the manifest does not link the dashboard; want %s in:\n%s", want, stubManifest)
	}
	// The alert copy's directory is a bind source: it must exist before the container starts.
	if !f.ran("mkdir", "-p", "/run/briard/alerts") {
		t.Errorf("the alert copy's directory was not created; ran: %v", f.runs)
	}
	// The stub is what lands in /config, so it has to be staged for the planter to copy — both
	// files, because a package without its manifest is an integration HA refuses to load.
	for _, p := range []string{stubDir + "/__init__.py", stubDir + "/manifest.json"} {
		if _, ok := f.files[p]; !ok {
			t.Errorf("%s was not staged; the planter would copy a missing file", p)
		}
	}
	// The stub and the implementation agree on the path, and nothing else checks it: the stub
	// carries it as a literal (a permanent ABI that outlives the briard that wrote it), so a change
	// on this side that did not reach it would silently stop resolving.
	if !strings.Contains(stubSource, mountPoint+"/integration") {
		t.Errorf("the stub does not look for the implementation where Prepare mounts it")
	}
	// The wrapper must actually run the planter, or none of the above reaches /config.
	if w := f.files[wrapperPath]; !strings.Contains(w, "plant.py") {
		t.Errorf("the wrapper does not run the planter:\n%s", w)
	}
	// The planter puts Home Assistant's server back on the port the reverse proxy forwards to,
	// the manifest's. An unsubstituted token is a syntax error, and then nothing is planted.
	if p := f.files[planterPath]; !strings.Contains(p, "\nHTTP_PORT = 8123\n") || strings.Contains(p, httpPortToken) {
		t.Errorf("the planter does not carry the app's port:\n%s", p)
	}
}

// TestPrepareRefusesAnIntegrationThatLostItsPlaceholder — the token is the contract between the Go
// side and the embedded file. Without this check a file that stopped carrying it would be
// installed verbatim and fail forever, silently, on every Home Assistant start in the fleet — the
// same reasoning mosquitto's bind address is checked under.
func TestPrepareRefusesAnIntegrationThatLostItsPlaceholder(t *testing.T) {
	saved := implSource
	t.Cleanup(func() { implSource = saved })
	implSource = "BROKER_PORT = 1883\n"
	if err := writeIntegration(context.Background(), withImage(), 1883, 6052); err == nil {
		t.Fatal("an integration with no placeholder was installed; the port would be whatever it says")
	}
}

// TestStubDelegatesAndSurvivesAnAbsentImplementation — the stub is the one artifact that outlives
// the briard that wrote it: a household's backup carries it, and restoring that backup onto a
// Home Assistant with no briard brings this exact file back. So it must do one thing and not fail
// when the implementation is not mounted: an integration that raises would be a red error in a
// house briard does not even manage.
func TestStubDelegatesAndSurvivesAnAbsentImplementation(t *testing.T) {
	if !strings.Contains(stubSource, "except ImportError:") {
		t.Error("the stub does not survive an absent implementation")
	}
	if !strings.Contains(stubSource, "return await impl.async_setup(hass, config)") {
		t.Error("the stub does not delegate async_setup")
	}
	// Off the loop: Home Assistant flags an import made on its event loop at every start,
	// and refuses some blocking calls from custom integrations outright.
	if strings.Contains(stubSource, "impl = importlib.import_module(") || !strings.Contains(stubSource, "async_add_import_executor_job") {
		t.Error("the stub imports the implementation on the event loop")
	}
	// One job only. Anything else here is a second thing an old stub could get wrong.
	if strings.Count(stubSource, "async def ") != 1 {
		t.Errorf("the stub defines more than async_setup:\n%s", stubSource)
	}
	if !strings.Contains(stubManifest, `"domain": "briard"`) {
		t.Errorf("the stub's manifest does not claim the briard domain:\n%s", stubManifest)
	}
	// No config_flow: a YAML-only integration has no card and no disable switch, which is right
	// for plumbing and is what keeps briard out of the household's decisions.
	if strings.Contains(stubManifest, "config_flow") {
		t.Errorf("the stub declares a config flow; it would be UI-visible and deletable:\n%s", stubManifest)
	}
	// HA's loader blocks a custom integration with no `version` from loading, with an error and no
	// other symptom.
	if !strings.Contains(stubManifest, `"version"`) {
		t.Errorf("the stub's manifest has no version; HA blocks it from loading:\n%s", stubManifest)
	}
}

// TestWrapperIsAWellFormedScript — the cheapest guard on the file we mount over Home Assistant's
// own `run`. Without a shebang every other Go test still passes, and s6 answers `unable to spawn
// ./run (waiting 60 seconds): Exec format error` and retries forever, so HA never starts. Asserted
// on the embedded source, not on what Prepare wrote: the defect is in the file as shipped, and on
// a node it is too late to be a unit test.
func TestWrapperIsAWellFormedScript(t *testing.T) {
	if !strings.HasPrefix(wrapperSource, "#!") {
		t.Fatalf("the wrapper has no shebang; s6 cannot spawn it at all:\n%.80s", wrapperSource)
	}
	// It must end by handing over to the image's own run, at the path the container sees (the mount
	// point, not the node's). Anything after the exec is dead code; anything instead of it is
	// briard authoring HA's bootstrap rather than relaying it.
	handover := "exec " + mountPoint + "/run.original"
	if !strings.HasSuffix(strings.TrimSpace(wrapperSource), handover) {
		t.Errorf("the wrapper does not end with %q; it would not hand over", handover)
	}
	// And it must run the planter, or briard's integration never reaches /config and nothing
	// inside Home Assistant runs at all.
	if !strings.Contains(wrapperSource, mountPoint+"/plant.py") {
		t.Error("the wrapper does not run the planter")
	}
	// The notifier is first, and the order is the property: the two steps after it write into
	// /config, so a rollback point taken after them already contains briard's own edits. Asserted
	// by position, not presence.
	ni := strings.Index(wrapperSource, mountPoint+"/notify.py")
	if ni < 0 {
		t.Fatal("the wrapper does not tell the agent the app is starting")
	}
	for _, later := range []string{mountPoint + "/ensure-token.py", mountPoint + "/plant.py"} {
		if i := strings.Index(wrapperSource, later); i < ni {
			t.Errorf("%s runs before the notifier; the member would contain our own writes", later)
		}
	}
	// Every step is unfailable (`|| true`): the wrapper may never cost a household its Home
	// Assistant. The notifier is the likeliest of the three to fail, since it alone depends on
	// something outside the container answering.
	for _, line := range strings.Split(wrapperSource, "\n") {
		if strings.HasPrefix(line, "python3 ") && !strings.HasSuffix(strings.TrimSpace(line), "|| true") {
			t.Errorf("a wrapper step can fail the app: %q", line)
		}
	}
}

// Every placeholder is required, each on its own: a file that lost any one of them would be
// installed carrying the token where a value belongs.
func TestPrepareRefusesAnIntegrationMissingAnyPlaceholder(t *testing.T) {
	saved := implSource
	t.Cleanup(func() { implSource = saved })
	for _, tok := range []string{mqttPortToken, esphomePortToken, alertsPathToken, dashboardURLToken, externalURLPathToken} {
		implSource = strings.Replace(saved, tok, "x", 1)
		if err := writeIntegration(context.Background(), withImage(), 1883, 6052); err == nil || !strings.Contains(err.Error(), tok) {
			t.Errorf("an integration without %s: err = %v, want a refusal naming it", tok, err)
		}
	}
}

// The external URL is named only for a registered casa name the household's network resolves and a
// certificate is held for: anything short of that leaves the file empty, and Home Assistant untouched.
func TestExternalURLOnlyForAResolvingName(t *testing.T) {
	reg := dashboard.Casa{State: casa.ClaimRegistered, Name: "brave-elf.briard.casa", Resolves: dashboard.CasaResolves, CertUntil: time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)}
	if got := ExternalURL(reg); got != "https://home-assistant.brave-elf.briard.casa" {
		t.Errorf("resolving name = %q", got)
	}
	cases := map[string]func(c *dashboard.Casa){
		"not checked yet":    func(c *dashboard.Casa) { c.Resolves = "" },
		"blocked":            func(c *dashboard.Casa) { c.Resolves = dashboard.CasaBlocked },
		"no certificate yet": func(c *dashboard.Casa) { c.CertUntil = time.Time{} },
		"pending":            func(c *dashboard.Casa) { c.State = casa.ClaimPending },
		"nothing claimed":    func(c *dashboard.Casa) { c.State = "" },
		"not a casa name":    func(c *dashboard.Casa) { c.Name = "brave-elf.example.org" },
		"not the apex":       func(c *dashboard.Casa) { c.Name = "x.brave-elf.briard.casa" },
		"the bare zone only": func(c *dashboard.Casa) { c.Name = "." + casa.Zone },
	}
	for name, mutate := range cases {
		c := reg
		mutate(&c)
		if got := ExternalURL(c); got != "" {
			t.Errorf("%s: ExternalURL = %q, want empty", name, got)
		}
	}
}

// The config directory is the data mount at /config, whatever else is mounted and in whatever
// order: its backups mounted inside it are not it, and /config from any tier but the data's is
// not a directory the History holds.
func TestConfigDirIsTheDataMountAtConfig(t *testing.T) {
	m := ha()
	m.Containers[0].Mounts = []manifest.Mount{
		{Tier: manifest.TierUnversioned, Dir: "backups", Path: "/config/backups"},
		{Tier: manifest.TierData, Dir: "config", Path: "/config"},
	}
	if c, dir, ok := ConfigDir(m); !ok || dir != "config" || c.Name != "app" {
		t.Errorf("ConfigDir = %q, %q, %t; want app's config", c.Name, dir, ok)
	}
	m.Containers[0].Mounts = []manifest.Mount{{Tier: manifest.TierCache, Dir: "config", Path: "/config"}}
	if _, dir, ok := ConfigDir(m); ok {
		t.Errorf("ConfigDir found %q in the cache", dir)
	}
}
