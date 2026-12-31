package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"briard.io/agent/nic"
	"briard.io/shared/api"
	"briard.io/shared/atomicfile"
	"briard.io/shared/notify"
)

// What the household is told of briard-ndis: that Windows crashed in the driver it uses, that the
// driver is off after too many of those, and that the program itself does not answer. With either of
// the last two the guest is cut off from the network, and its own health, asked inside it, is fine.

const (
	driverAlertKey = "network-driver"
	ndisAlertKey   = "network-program"

	ndisLookEvery = 30 * time.Second
	// ndisMisses is how many looks in a row briard-ndis may leave unanswered: it ends itself when it
	// is stuck, and is started again with the guest, both well within this.
	ndisMisses = 4
)

// driverState is what the driver has done to this machine, and whether it is off for it, out of the
// two files under Briard's directory.
func driverState(dir string) (nic.NdisCrashes, bool, error) {
	var c nic.NdisCrashes
	var s nic.NdisSpec
	for name, v := range map[string]any{nic.NdisCrashFile: &c, nic.NdisSpecFile: &s} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			err = json.Unmarshal(b, v)
		}
		if err != nil {
			return nic.NdisCrashes{}, false, fmt.Errorf("%s: %w", name, err)
		}
	}
	return c, c.StoodDown(s.Retry), nil
}

// driverOff is driverState for the readers that only need the answer: not off when it cannot be read.
func (cfg Config) driverOff() bool {
	if cfg.net == nil || !cfg.net.Ndis {
		return false
	}
	_, off, err := driverState(prefixDir)
	return err == nil && off
}

// watchNdis tells the household of briard-ndis for the life of the agent. It keeps no memory of what
// was told: the alert store does.
func (cfg Config) watchNdis(ctx context.Context, n notify.Notifier, logf func(string, ...any)) {
	t := time.NewTicker(ndisLookEvery)
	defer t.Stop()
	missed, said := 0, ""
	for {
		if nic.Ndis() {
			c, off, err := driverState(prefixDir)
			if err == nil {
				tellCrashes(ctx, n, cfg.Node, c, off, logf)
			} else if s := err.Error(); s != said {
				said = s
				logf("network: %s", s)
			}
			if err := askNdis(ctx, ndisPath(nic.NdisAlive)); err == nil {
				missed = 0
			} else if missed++; missed == ndisMisses {
				logf("network: %s does not answer: %v", nic.NdisName, err)
			}
			if missed == 0 || missed >= ndisMisses {
				fireAlert(ctx, n, logf, ndisAlert(cfg.Node, missed > 0))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// tellCrashes raises one alert for each crash the household has not been told of; the last one says
// that the driver is off, when it is.
func tellCrashes(ctx context.Context, n notify.Notifier, node string, c nic.NdisCrashes, off bool, logf func(string, ...any)) {
	var told time.Time
	if s, ok := n.(*alertStore); ok {
		if r, ok := s.latest(driverAlertKey); ok {
			told = r.At
		}
	}
	if !off {
		fireAlert(ctx, n, logf, notify.Alert{Key: driverAlertKey, Kind: notify.Resolved,
			Title: "Briard: the network driver is on again",
			Body:  fmt.Sprintf("machine %s uses the network driver again, and your apps can be reached.", node)})
	}
	for i, x := range c.Crashes {
		what := fmt.Sprintf("Windows crashed on machine %s in the network driver Briard uses (WinpkFilter %s, stop code %#x at +%#x), "+
			"and restarted. Windows' own record of it is %s, written %s.", node, x.Driver, x.Code, x.Offset, x.Dump, x.At.Local().Format(time.DateTime))
		switch {
		case off && i == len(c.Crashes)-1:
			fireAlert(ctx, n, logf, notify.Alert{Key: driverAlertKey, Kind: notify.Open, Severity: notify.Critical,
				Title: "Briard: the network driver is turned off",
				Body: what + " It has crashed too often, so Briard has turned it off, and your apps cannot be reached " +
					"until you turn it on again from Briard's icon beside the clock."})
		case x.At.After(told):
			fireAlert(ctx, n, logf, notify.Alert{Key: driverAlertKey, Kind: notify.Event, Severity: notify.Warning,
				Title: "Briard: Windows crashed in the network driver",
				Body:  what + " If it crashes again, Briard turns it off."})
		}
	}
}

func ndisAlert(node string, silent bool) notify.Alert {
	if !silent {
		return notify.Alert{Key: ndisAlertKey, Kind: notify.Resolved,
			Title: "Briard: the network program answers again",
			Body:  fmt.Sprintf("machine %s's apps can be reached again.", node)}
	}
	return notify.Alert{Key: ndisAlertKey, Kind: notify.Open, Severity: notify.Critical,
		Title: "Briard: the network program has stopped",
		Body: fmt.Sprintf("%s, which connects your apps to the network on machine %s, does not answer, so they cannot be reached. "+
			"Restart Windows.", nic.NdisName, node)}
}

// askNdis asks briard-ndis whether it is there, which it answers in a word.
func askNdis(ctx context.Context, sock string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", sock)
	if err != nil {
		return err
	}
	defer c.Close()
	d, _ := ctx.Deadline()
	_ = c.SetReadDeadline(d)
	b, err := io.ReadAll(io.LimitReader(c, 16))
	if err == nil && string(b) != nic.NdisIsAlive {
		err = fmt.Errorf("it said %q", b)
	}
	return err
}

// ndisSpecMu is held from the reading of briard-ndis' file to its writing: the agent writes what is
// to be served, a person's press writes Retry.
var ndisSpecMu sync.Mutex

// applyDriverRetry turns the driver on again after its crashes turned it off: from now on, only new
// ones count.
func (cfg Config) applyDriverRetry(ctx context.Context, d api.Directive, n notify.Notifier, logf func(string, ...any)) api.DirectiveOutcome {
	fail := func(err error) api.DirectiveOutcome {
		return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeFailed, Detail: err.Error()}
	}
	if !cfg.driverOff() {
		return fail(errors.New("the network driver is not turned off"))
	}
	if err := retryDriver(ndisPath(nic.NdisSpecFile), time.Now()); err != nil {
		return fail(fmt.Errorf("could not turn the network driver on: %w", err))
	}
	logf("network: the driver is turned on again, as asked")
	tellCrashes(ctx, n, cfg.Node, nic.NdisCrashes{}, false, logf)
	return api.DirectiveOutcome{ID: d.ID, State: api.OutcomeDone, Detail: "the network driver is on again"}
}

func retryDriver(path string, now time.Time) error {
	ndisSpecMu.Lock()
	defer ndisSpecMu.Unlock()
	var s nic.NdisSpec
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	if err != nil {
		return err
	}
	s.Retry = now
	if b, err = json.MarshalIndent(s, "", "  "); err == nil {
		err = atomicfile.Write(path, b, 0o600, 0o700)
	}
	return err
}
