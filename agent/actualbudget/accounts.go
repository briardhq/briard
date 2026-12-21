package actualbudget

// Actual made ready for the reverse proxy's sign-in, as the dashboard does it at every check.
//
// Three things make Actual ready, each checked every time and done only when missing, so the
// check costs three small requests when nothing is wrong:
//
//   - The password: made the first time (Actual's bootstrap, which is open to whoever calls it
//     first; nothing but this check and the gate reaches Actual's address). Kept in KeyPath
//     before Actual is given it, so a check cut short between the two finds it and gives it again.
//   - The header sign-in listed as Actual's way in. Actual's page tries the header by itself only
//     when the server lists `header` among its sign-in methods, and the server lists only the rows
//     of its own `auth` table, where nothing writes one (Actual's bug,
//     https://github.com/actualbudget/actual/issues/4488). Without it the page shows a password
//     form, which takes any text behind the reverse proxy. So the row is written, with Actual's
//     own Node, and the password row set inactive; the password row keeps the hash the header is
//     checked against.
//   - The password still taken. The check keeps one session of Actual's (SessionPath) and asks
//     whether it stands, which makes nothing. A session gone (Actual drops them all when its
//     password changes, and an undo or a restore takes back the ones made since) is a sign-in by
//     header, which makes one. A refused password -- changed inside Actual, or a kept file the
//     household deleted -- is set again to the one kept, with Actual's own reset run in its
//     container. A sign-in made at every check would leave a session behind at every check, and
//     Actual's sessions never expire.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"briard.io/shared/atomicfile"
)

// Exec runs a command in Actual's container, with stdin, and returns what it printed.
type Exec func(ctx context.Context, stdin string, args ...string) ([]byte, error)

// ErrStarting is an Actual that does not answer yet.
var ErrStarting = errors.New("Actual Budget is still starting; try again in a moment")

// Accounts is Actual as the dashboard reaches it: Base its address on this guest, In a command
// in its container. Key and Session are KeyPath and SessionPath, but for a test.
type Accounts struct {
	Base         string
	In           Exec
	Key, Session string
}

// headerRowScript lists the header sign-in as Actual's one way in: its row in Actual's `auth` table,
// active, and every other row inactive. Run with Actual's own Node, whose node:sqlite needs
// nothing added to the image; Actual's server reads the table at every request, so it takes
// effect at once.
const headerRowScript = `
const { DatabaseSync } = await import("node:sqlite");
const db = new DatabaseSync("` + DataMount + `/server-files/account.sqlite");
db.exec("PRAGMA busy_timeout = 5000");
db.exec("BEGIN IMMEDIATE");
db.exec("INSERT OR IGNORE INTO auth (method, display_name, extra_data, active) VALUES ('header', 'Header', NULL, 1)");
db.exec("UPDATE auth SET active = CASE method WHEN 'header' THEN 1 ELSE 0 END");
db.exec("COMMIT");
`

// resetScript is Actual's own --reset-password, with the new password twice on stdin. The script asks
// for it at a terminal, one key per read, and none is there: this gives stdin the raw mode it
// asks for as a no-op and hands its prompt the bytes one at a time.
const resetScript = `
import { readFileSync } from "node:fs";
const input = readFileSync(0);
let pos = 0;
const stdin = process.stdin;
stdin.setRawMode = () => stdin;
stdin.resume = () => stdin;
stdin.pause = () => stdin;
const on = stdin.on.bind(stdin);
stdin.on = (ev, fn) => {
  if (ev === "data") {
    on(ev, fn);
    const feed = () => {
      if (pos < input.length && stdin.listeners("data").includes(fn)) {
        fn(input.subarray(pos, ++pos));
        setImmediate(feed);
      }
    };
    setImmediate(feed);
    return stdin;
  }
  if (ev === "end") return stdin;
  return on(ev, fn);
};
process.env.ACTUAL_DATA_DIR = "` + DataMount + `";
process.chdir("/app");
process.argv = [process.argv[0], "/app/bin/actual-server.js", "--reset-password"];
await import("/app/bin/actual-server.js");
`

// Ready makes Actual ready for the reverse proxy's sign-in, as the package says. One call at a
// time: the caller holds a second check while the first runs.
func (a Accounts) Ready(ctx context.Context) error {
	// Run to the end even when the reverse proxy stops waiting: a password made and not yet given,
	// or given and not yet checked, is left for the next check to find, never half-set.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	m := api{base: a.Base, client: &http.Client{Timeout: 10 * time.Second}}
	var boot struct {
		Data struct {
			Bootstrapped bool `json:"bootstrapped"`
		} `json:"data"`
	}
	if err := m.do(ctx, http.MethodGet, "/account/needs-bootstrap", nil, nil, &boot); err != nil {
		return ErrStarting
	}
	password, kept, err := a.password()
	if err != nil {
		return err
	}
	if !boot.Data.Bootstrapped {
		if err := m.do(ctx, http.MethodPost, "/account/bootstrap", nil, map[string]string{"password": password}, nil); err != nil {
			return fmt.Errorf("give Actual Budget its password: %w", err)
		}
	}
	var methods struct {
		Methods []struct {
			Method string `json:"method"`
			Active int    `json:"active"`
		} `json:"methods"`
	}
	if err := m.do(ctx, http.MethodGet, "/account/login-methods", nil, nil, &methods); err != nil {
		return fmt.Errorf("read Actual Budget's sign-in methods: %w", err)
	}
	listed := false
	for _, x := range methods.Methods {
		if x.Active == 1 {
			listed = x.Method == "header"
			if !listed {
				break
			}
		}
	}
	if !listed {
		if out, err := a.In(ctx, "", "node", "--input-type=module", "-e", headerRowScript); err != nil {
			return fmt.Errorf("list the header sign-in in Actual Budget: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	// A password made at this check, for an Actual that already had one, is not the one it has.
	if boot.Data.Bootstrapped && !kept {
		return a.reset(ctx, m, password)
	}
	if a.stands(ctx, m) {
		return nil
	}
	switch err := a.signIn(ctx, m, password); {
	case err == nil:
		return nil
	case errors.Is(err, errRefused):
		return a.reset(ctx, m, password)
	default:
		return err
	}
}

// password is the kept password, or a new one kept before anything is given it (kept false).
func (a Accounts) password() (password string, kept bool, err error) {
	raw, err := os.ReadFile(a.Key)
	switch {
	case err == nil && strings.TrimSpace(string(raw)) != "":
		return strings.TrimSpace(string(raw)), true, nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return "", false, fmt.Errorf("read Actual Budget's password: %w", err)
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", false, fmt.Errorf("make Actual Budget's password: %w", err)
	}
	password = hex.EncodeToString(buf)
	// On the replicated volume, the one copy: durable before Actual is given it.
	if err := atomicfile.Write(a.Key, []byte(password), 0o600, 0o755); err != nil {
		return "", false, fmt.Errorf("keep Actual Budget's password: %w", err)
	}
	return password, false, nil
}

// stands says the kept session is still one of Actual's.
func (a Accounts) stands(ctx context.Context, m api) bool {
	raw, err := os.ReadFile(a.Session)
	if err != nil || strings.TrimSpace(string(raw)) == "" {
		return false
	}
	return m.do(ctx, http.MethodGet, "/account/validate", http.Header{"X-Actual-Token": {strings.TrimSpace(string(raw))}}, nil, nil) == nil
}

// errRefused is the password refused at a sign-in by header.
var errRefused = errors.New("Actual Budget refused its password")

// signIn signs in by header with the password, as the reverse proxy does, and keeps the session.
func (a Accounts) signIn(ctx context.Context, m api, password string) error {
	var res struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	err := m.do(ctx, http.MethodPost, "/account/login", http.Header{PasswordHeader: {password}}, map[string]string{"loginMethod": "header"}, &res)
	var st status
	switch {
	case errors.As(err, &st) && st.reason == "invalid-password":
		return errRefused
	case err != nil:
		return fmt.Errorf("sign in to Actual Budget by header: %w", err)
	case res.Data.Token == "":
		return fmt.Errorf("sign in to Actual Budget by header: no session in its answer")
	}
	if err := atomicfile.Write(a.Session, []byte(res.Data.Token), 0o600, 0o755); err != nil {
		return fmt.Errorf("keep a session of Actual Budget's: %w", err)
	}
	return nil
}

// reset sets Actual's password to the kept one with Actual's own script, then signs in by it.
// Actual drops every session as it does; each browser signs in again by header.
func (a Accounts) reset(ctx context.Context, m api, password string) error {
	if out, err := a.In(ctx, password+"\r"+password+"\r", "node", "--input-type=module", "-e", resetScript); err != nil {
		return fmt.Errorf("set Actual Budget's password again: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := a.signIn(ctx, m, password); err != nil {
		return fmt.Errorf("after setting its password again: %w", err)
	}
	return nil
}

// status is an answer from Actual's API that is not a success: its HTTP status, and the reason
// it gives. Actual answers some refusals 200 with an error status in the body.
type status struct {
	method, path string
	code         int
	reason       string
}

func (e status) Error() string {
	if e.reason != "" {
		return fmt.Sprintf("%s %s answered %d (%s)", e.method, e.path, e.code, e.reason)
	}
	return fmt.Sprintf("%s %s answered %d", e.method, e.path, e.code)
}

// api is Actual's server on its in-guest address.
type api struct {
	base   string
	client *http.Client
}

// do sends one request, its body as JSON, and decodes a successful answer into out: a 2xx whose
// body does not say `"status": "error"`. Anything else is a status error.
func (m api) do(ctx context.Context, method, path string, header http.Header, body, out any) error {
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, m.base+path, r)
	if err != nil {
		return err
	}
	for k, v := range header {
		req.Header[http.CanonicalHeaderKey(k)] = v
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var said struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(raw, &said)
	if resp.StatusCode/100 != 2 || said.Status == "error" {
		return status{method, path, resp.StatusCode, said.Reason}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}
