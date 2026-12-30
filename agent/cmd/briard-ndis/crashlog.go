package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"briard.io/agent/nic"
	"briard.io/shared/atomicfile"
)

// driverFile is WinpkFilter's driver, as a dump and Windows' own directory name it.
const driverFile = "ndisrd.sys"

// crashLog keeps the crashes of Windows that were this driver's, for the agent to tell the household
// of, and for this program to know when to leave the driver alone.
type crashLog struct {
	nic.NdisCrashes
	path    string        // nic.NdisCrashFile
	dir     string        // where Windows keeps its small dumps
	version func() string // the driver file's
	done    map[string]bool
}

// dumpSettles is how long a dump may be unreadable because Windows is still writing it.
const dumpSettles = 10 * time.Minute

// look reads the dumps that are new since the last look, and writes down the driver's.
func (c *crashLog) look(now time.Time) error {
	if c.done == nil {
		b, err := os.ReadFile(c.path)
		if err == nil {
			if bad := json.Unmarshal(b, &c.NdisCrashes); bad != nil {
				// Windows' own dumps are the evidence, so all of them are counted again: a machine that
				// crashes at every start must not go on because this file is damaged.
				log.Printf("%s: %v; counting Windows' dumps again", c.path, bad)
				c.NdisCrashes = nic.NdisCrashes{}
			}
		} else if errors.Is(err, fs.ErrNotExist) {
			c.Since, err = now, c.write(nic.NdisCrashes{Since: now})
		}
		if err != nil {
			return err
		}
		c.done = map[string]bool{}
		for _, x := range c.Crashes {
			c.done[x.Dump] = true
		}
	}
	es, err := os.ReadDir(c.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) { // Windows makes it with its first dump
		return err
	}
	for _, e := range es {
		path := filepath.Join(c.dir, e.Name())
		if c.done[path] || !strings.EqualFold(filepath.Ext(path), ".dmp") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if fi.ModTime().Before(c.Since) {
			c.done[path] = true
			continue
		}
		b, err := os.ReadFile(path)
		var x nic.NdisCrash
		var ours bool
		if err == nil {
			x.Code, x.Offset, ours, err = blames(b, driverFile)
		}
		if err != nil {
			if now.Sub(fi.ModTime()) > dumpSettles {
				c.done[path] = true
				log.Printf("%s: %v; it is not looked at again", path, err)
			}
			continue
		}
		if ours {
			x.At, x.Dump, x.Driver = fi.ModTime(), path, c.version()
			log.Printf("Windows crashed in %s %s, stop code %#x, at +%#x: %s", driverFile, x.Driver, x.Code, x.Offset, path)
			next := c.NdisCrashes
			next.Crashes = append(next.Crashes[:len(next.Crashes):len(next.Crashes)], x)
			if err := c.write(next); err != nil {
				return err
			}
			c.NdisCrashes = next
		}
		c.done[path] = true
	}
	return nil
}

func (c *crashLog) write(s nic.NdisCrashes) error {
	b, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	return atomicfile.Write(c.path, b, 0o600, 0o700)
}
