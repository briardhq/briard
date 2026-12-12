// Package outbox is the guest's spool of what it has to tell the host: one file per message in
// one directory on the state disk, so a message outlives a reboot of the guest and a host that is
// away. Any process in the guest may put one, with no server to reach. The guest agent rings the
// host when one arrives (Watch), the host takes them (Take), and it acknowledges what it handled
// on its next take: a message whose take was lost on the way is taken again, never lost.
//
// The ring carries nothing. The messages come back as the take's reply, so the host takes them
// at its own pace and as many as one take holds, and the channel's reader never has anything to
// buffer.
package outbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"time"

	"briard.io/shared/notify"
)

// Dir is the spool: on the state disk, which is the guest's own and outlives its reboots.
const Dir = "/var/lib/briard-outbox"

// KindAlert is an alert for the host to deliver as it is: the payload is a notify.Alert.
const KindAlert = "alert"

// KindDeadmanEpisode is a stretch the guest spent without the host agent, over: the payload is a
// deadman.LastEpisode, which the host turns into the household's alert.
const KindDeadmanEpisode = "deadman.episode"

// The reports of the runs the host starts in the guest's background, each once it is over: a
// guestagent.BackupReport, a hass.DBReport, a guestagent.FilesTickReport.
const (
	KindBackupReport    = "data.backup.report"
	KindRecorderReport  = "app.home-assistant.dbcheck.report"
	KindFilesTickReport = "files.tick.report"
)

// MaxTake is the most messages one take hands over; the rest wait for the next.
const MaxTake = 16

// Message is one message as a take hands it over. ID names it for the acknowledgement.
type Message struct {
	ID      string          `json:"id"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

// stored is a message's file.
type stored struct {
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

// Put spools one message, durably: the file is synced before the rename makes it a message, and
// the directory after it, so a message that Put returned for survives a power cut. Its name
// orders it after every message put before it.
func Put(dir, kind string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	b, err := json.Marshal(stored{Kind: kind, Payload: raw})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("outbox: %w", err)
	}
	name := fmt.Sprintf("%020d-%08x.json", time.Now().UnixNano(), rand.Uint32())
	// The dot keeps a file being written out of every take, and its rename is the one event
	// Watch rings on.
	f, err := os.CreateTemp(dir, "."+name+".*")
	if err != nil {
		return fmt.Errorf("outbox: %w", err)
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("outbox: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("outbox: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("outbox: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("outbox: %w", err)
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("outbox: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("outbox: %w", err)
	}
	return nil
}

// Raise spools an alert for the host to deliver.
func Raise(a notify.Alert) error { return Put(Dir, KindAlert, a) }

// Take removes the messages the host has handled (done, from its last take), then hands over
// the oldest that remain, at most MaxTake. A file that does not parse is no message: it is
// logged and removed, since no take could ever hand it over.
func Take(dir string, done []string) ([]Message, error) {
	for _, id := range done {
		if !isID(id) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("outbox: %w", err)
		}
	}
	entries, err := os.ReadDir(dir) // sorted by name: oldest first
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("outbox: %w", err)
	}
	var out []Message
	for _, e := range entries {
		if len(out) == MaxTake {
			break
		}
		if !e.Type().IsRegular() || !isID(e.Name()) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("outbox: %w", err)
		}
		var s stored
		if err := json.Unmarshal(b, &s); err != nil {
			log.Printf("outbox: %s does not parse; removed: %v", e.Name(), err)
			os.Remove(p)
			continue
		}
		out = append(out, Message{ID: e.Name(), Kind: s.Kind, Payload: s.Payload})
	}
	return out, nil
}

// isID says whether a name is a message's: never one being written, and never a path.
func isID(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".json") && filepath.Base(name) == name
}
