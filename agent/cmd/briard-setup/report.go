package main

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"briard.io/agent/reportcard"
	"briard.io/shared/api"
)

// The report of an install that failed (api.Report): the same text the agent makes of its own
// failures, over what the install printed. It is written to a file beside the log, which the failure
// page opens in Notepad and its Send reads as it stands when it is pressed: what the person sees
// there, their own changes included, is what is sent. Closing the window sends nothing.

// releaseID finds the release being installed in what the install printed.
var releaseID = regexp.MustCompile(`\bv\d+\.\d{8}\.[0-9a-f]{7}\b`)

var columns = regexp.MustCompile(` {2,}`)

// newReport is the failed install as a report, over everything it printed. stage is the step the
// window showed last, "" for none.
func newReport(why, stage, output string, red reportcard.Redactor) api.Report {
	r := api.Report{Kind: "install", Step: strings.TrimSuffix(stage, " ..."), Release: releaseID.FindString(output), OS: reportcard.OSName()}
	head := append([]reportcard.Field{
		{Name: "what", Value: "The install did not finish"},
		{Name: "why", Value: why},
		{Name: "step", Value: r.Step},
		{Name: "when", Value: time.Now().Format(time.RFC3339)},
		{Name: "briard", Value: r.Release},
	}, reportcard.MachineFields(filepath.Dir(os.TempDir()))...)
	r.Text = reportcard.FailureText(head, []reportcard.Section{{Name: "the installer", Text: output, Max: 150_000}}, red)
	return r
}

// glance is what the failure page folds away of a report: its header, whose columns the window's
// letters would not line up, and its last lines.
func glance(text string) string {
	head, logs, _ := strings.Cut(text, "\n\n")
	head = columns.ReplaceAllString(head, " ")
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	if len(lines) > detailLines {
		lines = append([]string{"..."}, lines[len(lines)-detailLines:]...)
	}
	return head + "\n\n" + strings.Join(lines, "\n")
}

// readReport is the report's file at the moment of the press.
func readReport(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	text := strings.ToValidUTF8(strings.TrimPrefix(string(b), "\ufeff"), "?")
	switch {
	case strings.TrimSpace(text) == "":
		return "", fmt.Errorf("%s is empty", path)
	case len(text) > api.ReportTextMax:
		return "", fmt.Errorf("%s is too long to send", path)
	}
	return text, nil
}

// reportURL is where a report goes: the cloud the agent speaks to, which install.ps1 takes from the
// same variable.
func reportURL() string { return cmp.Or(os.Getenv("BRIARD_CASA_URL"), "https://api.briard.io") }
