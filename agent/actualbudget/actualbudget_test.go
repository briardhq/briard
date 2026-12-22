package actualbudget

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"briard.io/shared/manifest"
)

func budget() manifest.Manifest {
	return manifest.Manifest{Name: Name, Containers: []manifest.Container{{Name: Container, Primary: true, Port: 5006, HealthPath: "/health"}}}
}

// fake records every command and every write, and models `mv`, because the rename is a property
// under test: a caller that forgot it would leave a file at the .new path.
type fake struct {
	files map[string]string
	runs  []string
}

func (f *fake) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.runs = append(f.runs, strings.Join(append([]string{name}, args...), " "))
	if name == "mv" && len(args) == 3 && args[0] == "-f" {
		f.files[args[2]] = f.files[args[1]]
		delete(f.files, args[1])
	}
	return nil, nil
}

func (f *fake) WriteFile(path string, data []byte) error {
	f.files[path] = string(data)
	return nil
}

func (f *fake) ReadFile(path string) ([]byte, error) {
	if v, ok := f.files[path]; ok {
		return []byte(v), nil
	}
	return nil, os.ErrNotExist
}

// Prepare writes the settings at their final path -- OpenID and no other sign-in, and the data
// where the entry mounts it -- and a secret root alone reads, kept at the next converge.
func TestPrepareLeavesOpenIDTheOneSignInAndKeepsTheSecret(t *testing.T) {
	f := &fake{files: map[string]string{}}
	if err := Prepare(context.Background(), f, budget()); err != nil {
		t.Fatal(err)
	}
	var conf struct {
		LoginMethod         string   `json:"loginMethod"`
		AllowedLoginMethods []string `json:"allowedLoginMethods"`
		EnforceOpenID       bool     `json:"enforceOpenId"`
		DataDir             string   `json:"dataDir"`
	}
	if err := json.Unmarshal([]byte(f.files[ConfigPath]), &conf); err != nil {
		t.Fatalf("the settings are not JSON at %s: %v\n%v", ConfigPath, err, f.files)
	}
	if conf.LoginMethod != "openid" || !slices.Equal(conf.AllowedLoginMethods, []string{"openid"}) || !conf.EnforceOpenID || conf.DataDir != DataMount {
		t.Errorf("the settings are not OpenID's alone: %s", f.files[ConfigPath])
	}
	secret := f.files[SecretPath]
	if len(secret) != 64 || len(f.files) != 2 {
		t.Fatalf("the files are %v, want the settings and a secret of 32 bytes", f.files)
	}
	if !slices.Contains(f.runs, "chmod 0400 "+SecretPath+".new") {
		t.Errorf("the secret is readable by others: %v", f.runs)
	}
	if strings.Contains(f.files[ConfigPath], secret) {
		t.Error("the secret is in the settings, which anyone on the guest reads")
	}
	if err := Prepare(context.Background(), f, budget()); err != nil || f.files[SecretPath] != secret {
		t.Errorf("the next converge minted another secret (%v)", err)
	}
	if v := Volumes(budget(), budget().Containers[0]); len(v) != 1 || v[0] != ConfigPath+":"+ConfigMount+":ro" {
		t.Errorf("the settings are not bound read-only where Actual reads them: %v", v)
	}
}

func TestPrepareIgnoresOtherApps(t *testing.T) {
	f := &fake{files: map[string]string{}}
	other := manifest.Manifest{Name: "mealie", Containers: []manifest.Container{{Name: "app", Primary: true}}}
	if err := Prepare(context.Background(), f, other); err != nil || len(f.runs) != 0 {
		t.Fatalf("another app was prepared as Actual: %v %v", err, f.runs)
	}
	if v := Volumes(other, other.Containers[0]); v != nil {
		t.Errorf("another app is given Actual's settings: %v", v)
	}
}

var provider = Provider{
	Issuer: "https://briard.local/oidc/actual-budget", Authorize: "https://brave-elf.briard.casa/oidc/actual-budget/authorize",
	Token: "http://host.containers.internal/oidc/actual-budget/token", Userinfo: "http://host.containers.internal/oidc/actual-budget/userinfo",
	Client: Name, Secret: "the-boot's-secret", Server: "https://actual-budget.brave-elf.briard.casa",
}

// setup is an Actual that answers with status, and whose container prints out.
func setup(t *testing.T, status int, out string, fail error) (Accounts, *[]string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	t.Cleanup(srv.Close)
	var ran []string
	return Accounts{Base: srv.URL, In: func(_ context.Context, stdin string, args ...string) ([]byte, error) {
		ran = append(ran, stdin)
		if strings.Contains(strings.Join(args, " "), provider.Secret) {
			t.Error("the secret is on a command line")
		}
		return []byte(out), fail
	}}, &ran
}

// Ready writes the row Actual reads its provider from, the secret on stdin and never on the
// command line, and names Actual's owner, or the user of an Actual that has none yet.
func TestReadyWritesTheProviderAndNamesTheOwner(t *testing.T) {
	for _, tc := range []struct{ owner, want string }{{"", "kostas"}, {"renamed", "renamed"}} {
		a, ran := setup(t, http.StatusOK, `{"owner":"`+tc.owner+`"}`+"\n", nil)
		got, err := a.Ready(context.Background(), "kostas", provider)
		if err != nil || got != tc.want {
			t.Fatalf("with the owner %q: %q, %v; want %q", tc.owner, got, err, tc.want)
		}
		var row struct {
			Issuer       map[string]string `json:"issuer"`
			ClientID     string            `json:"client_id"`
			ClientSecret string            `json:"client_secret"`
			Server       string            `json:"server_hostname"`
			AuthMethod   string            `json:"authMethod"`
		}
		if len(*ran) != 1 || json.Unmarshal([]byte((*ran)[0]), &row) != nil {
			t.Fatalf("the container was given %q", *ran)
		}
		if row.Issuer["authorization_endpoint"] != provider.Authorize || row.Issuer["token_endpoint"] != provider.Token ||
			row.Issuer["userinfo_endpoint"] != provider.Userinfo || row.ClientID != Name || row.ClientSecret != provider.Secret ||
			row.Server != provider.Server || row.AuthMethod != "oauth2" {
			t.Errorf("Actual was told %s", (*ran)[0])
		}
	}
}

// An Actual that does not answer yet has no database to write, and its container is not asked. A
// container that refuses, or an answer that names no owner either way, is an error and never an
// Actual with no owner.
func TestReadyWaitsAndFailsAloud(t *testing.T) {
	a, ran := setup(t, http.StatusServiceUnavailable, `{"owner":""}`, nil)
	if _, err := a.Ready(context.Background(), "kostas", provider); !errors.Is(err, ErrStarting) || len(*ran) != 0 {
		t.Errorf("a starting Actual: %v, after %d commands in its container", err, len(*ran))
	}
	a, _ = setup(t, http.StatusOK, "", errors.New("no such table: api_keys"))
	if _, err := a.Ready(context.Background(), "kostas", provider); err == nil || !strings.Contains(err.Error(), "api_keys") {
		t.Errorf("a refusing container: %v", err)
	}
	for _, out := range []string{"", "{}", "null"} {
		a, _ = setup(t, http.StatusOK, out, nil)
		if got, err := a.Ready(context.Background(), "kostas", provider); err == nil {
			t.Errorf("the answer %q named %q", out, got)
		}
	}
}
