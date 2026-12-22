package actualbudget

// Actual made ready for a sign-in by the provider, where one passes: at the dashboard's Open, at
// "On your phone" and at the provider's authorize.
//
// Actual keeps its sign-in methods as rows of its database's `auth` table, a provider's settings
// in its row, and reads them at every sign-in. So the dashboard writes the one row there, with
// Actual's own Node, whose node:sqlite needs nothing added to the image, and only when it
// differs: the provider's addresses change when the household's name gains or loses its
// certificate, and the client's secret with every boot.
//
// A fresh Actual has no row at all, and until it has one takes a password from whoever offers it
// first. So the first write also ends whatever was made before it: every other sign-in method,
// every session and every API key. Nothing of the household's is among them, since the household
// comes in through here.
//
// It rests on three things of Actual's own that an update could move: the `auth` row, the `users`
// table's owner, and the two tables cleared.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Exec runs a command in Actual's container, with stdin, and returns what it printed to stdout.
type Exec func(ctx context.Context, stdin string, args ...string) ([]byte, error)

// ErrStarting is an Actual that does not answer yet.
var ErrStarting = errors.New("Actual Budget is still starting; try again in a moment")

// Provider is what Actual is told of the provider. Authorize is the one address a browser loads;
// Token and Userinfo are asked by Actual itself. Server is Actual's own address, by which the
// provider's answer comes back to it.
type Provider struct {
	Issuer, Authorize, Token, Userinfo string
	Client, Secret                     string
	Server                             string
}

// row is the provider as Actual's row keeps it. The method is its "oauth2": given a provider's
// addresses one by one, Actual has no place for its key set, so it takes the user from userinfo,
// asked with the access token, and not from an ID token it could not check.
func (p Provider) row() ([]byte, error) {
	return json.Marshal(map[string]any{
		"issuer": map[string]string{
			"name": p.Issuer, "authorization_endpoint": p.Authorize,
			"token_endpoint": p.Token, "userinfo_endpoint": p.Userinfo,
		},
		"client_id": p.Client, "client_secret": p.Secret,
		"server_hostname": p.Server, "authMethod": "oauth2",
	})
}

// readyScript makes the row on stdin Actual's one sign-in method, and prints its owner's
// username, "" for an Actual nobody has signed in to.
const readyScript = `
import { readFileSync } from "node:fs";
import { DatabaseSync } from "node:sqlite";
const want = readFileSync(0, "utf8");
const db = new DatabaseSync("` + DataMount + `/server-files/account.sqlite");
db.exec("PRAGMA busy_timeout = 5000");
db.exec("BEGIN IMMEDIATE");
const rows = db.prepare("SELECT method, extra_data, active FROM auth").all();
const row = rows.find(r => r.method === "openid");
if (!row) {
  db.exec("DELETE FROM sessions");
  db.exec("DELETE FROM api_keys");
}
if (rows.length !== 1 || !row || row.extra_data !== want || row.active !== 1) {
  db.exec("DELETE FROM auth");
  db.prepare("INSERT INTO auth (method, display_name, extra_data, active) VALUES ('openid', 'OpenID', ?, 1)").run(want);
}
db.exec("COMMIT");
const owner = db.prepare("SELECT user_name FROM users WHERE owner = 1 AND user_name <> ''").get();
console.log(JSON.stringify({ owner: owner ? owner.user_name : "" }));
`

// Accounts is Actual as the dashboard reaches it: Base its address on this guest, In a command
// in its container.
type Accounts struct {
	Base string
	In   Exec
}

// Ready makes Actual ready for a sign-in by the provider and returns its owner's username, or
// username, the user's own, when it has no owner yet: the first sign-in makes them it.
func (a Accounts) Ready(ctx context.Context, username string, p Provider) (string, error) {
	// Asked first: Actual makes its database before it answers, and the script would make an empty
	// one in its place.
	if err := a.answers(ctx); err != nil {
		return "", ErrStarting
	}
	row, err := p.row()
	if err != nil {
		return "", err
	}
	out, err := a.In(ctx, string(row), "node", "--input-type=module", "-e", readyScript)
	if err != nil {
		return "", fmt.Errorf("write Actual Budget's sign-in: %w", err)
	}
	var got struct {
		Owner *string `json:"owner"`
	}
	if err := json.Unmarshal(out, &got); err != nil || got.Owner == nil {
		return "", fmt.Errorf("read Actual Budget's owner: its answer was %q", out)
	}
	if *got.Owner == "" {
		return username, nil
	}
	return *got.Owner, nil
}

// answers says Actual's server is up.
func (a Accounts) answers(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.Base+"/account/needs-bootstrap", nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("answered %s", resp.Status)
	}
	return nil
}
