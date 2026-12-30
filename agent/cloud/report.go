package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"briard.io/shared/api"
)

// SendReport sends one failure report (api.Report) to the cloud at base and returns the reference it
// was filed under. Like SendWish it is one POST with no token and no state, and nothing is queued: a
// send that fails is the caller's to say.
//
// Only a person's press may reach it. internal/arch's TestOnlyThePressSendsAReport names every caller.
func SendReport(ctx context.Context, base string, r api.Report) (string, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+api.FailureReportPath, bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if ue := (*url.Error)(nil); errors.As(err, &ue) {
		return "", fmt.Errorf("could not reach %s (%w)", req.URL.Hostname(), ue.Err) // a person reads this
	}
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", failure("report", resp)
	}
	var got api.ReportReceipt
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&got); err != nil || got.Reference == "" {
		return "", fmt.Errorf("report: the answer carried no reference")
	}
	return got.Reference, nil
}
