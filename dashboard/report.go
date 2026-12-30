package main

// The Report dialog: what this machine recorded of something that failed, for the household to read
// and to send to Briard's developers if they choose. The Report button stands wherever the failure
// is told: the alert that needs attention, its row under Activity, the card of the app it happened
// to. Pressing it only reads. The host keeps the record and does the sending, and only this
// dialog's Send asks for that, naming the text it showed by its hash, so that what goes is what was
// there to read; the host refuses a record that is another text by now.

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"regexp"
	"time"

	"briard.io/shared/api"
)

// reportPath is where the dialogs are served, a record's id after it.
const reportPath = "/report/"

// reportID is the form of the host's ids; anything else is no record.
var reportID = regexp.MustCompile(`^[0-9a-f]{6}$`)

// reportView is the dialog. Error is why the record could not be read, or with a Text why it was not
// sent, which leaves the Copy.
type reportView struct {
	ID    string
	Title string
	When  string
	Text  string
	Hash  string
	Sent  string // the reference it was sent under
	Error string
	// Contact is the address typed, kept over a send that failed.
	Contact string
}

// report is the dialog opening (GET) and its Send (POST).
func (a *app) report(w http.ResponseWriter, r *http.Request, id string) {
	if !reportID.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	// The host waits for a record whose logs are still being read, up to 45 seconds.
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	v := reportView{ID: id}
	o, err := a.port.Submit(ctx, api.Directive{Kind: api.DirectiveReportShow, Payload: id})
	var got api.ReportView
	if err = outcomeError(o, err); err == nil {
		err = json.Unmarshal([]byte(o.Detail), &got)
	}
	if err != nil {
		log.Printf("dashboard: report %s: %v", id, err)
		v.Error = err.Error()
	} else {
		v.Title, v.When, v.Text, v.Hash, v.Sent = got.Title, got.At.In(zone()).Format("2 Jan 15:04"), got.Text, got.Hash, got.Sent
	}
	if r.Method == http.MethodPost && err == nil && v.Sent == "" {
		a.sendReport(ctx, r, &v)
	}
	tmpl := "report-page"
	if r.Header.Get("HX-Request") == "true" {
		tmpl = "report-dialog"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := page.ExecuteTemplate(w, tmpl, v); err != nil {
		log.Printf("dashboard: render %s: %v", tmpl, err)
	}
}

// sendReport is the Send: the hash is the one the page it was pressed on carried, never the one just
// read.
func (a *app) sendReport(ctx context.Context, r *http.Request, v *reportView) {
	v.Contact = r.PostFormValue("contact")
	p, _ := json.Marshal(api.ReportSend{ID: v.ID, Hash: r.PostFormValue("hash"), Contact: v.Contact})
	o, err := a.port.Submit(ctx, api.Directive{Kind: api.DirectiveReportSend, Payload: string(p)})
	if err := outcomeError(o, err); err != nil {
		log.Printf("dashboard: send report %s: %v", v.ID, err)
		v.Error = err.Error()
		return
	}
	v.Sent = o.Detail
}

// outcomeError is a directive's failure to be asked or to be done, in one.
func outcomeError(o api.DirectiveOutcome, err error) error {
	if err == nil && o.State != api.OutcomeDone {
		return errors.New(o.Detail)
	}
	return err
}
