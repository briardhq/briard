package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
	"unicode/utf16"

	"briard.io/agent/nic"
)

const driverStart = 0xfffff8054b4e0000

// driverName is what the dump calls the driver.
var driverName = `NDISRD.sys`

// dump is a small memory dump as Windows lays one out, with two drivers and these four parameters.
func dump(params ...uint64) []byte {
	b := make([]byte, 0x3000)
	copy(b, dumpMagic)
	le.PutUint32(b[dumpKind:], kindSmall)
	le.PutUint32(b[dumpCode:], 0xd1)
	for i, p := range params {
		le.PutUint64(b[dumpCode+8+8*i:], p)
	}
	le.PutUint32(b[driversAt:], 0x2800)
	le.PutUint32(b[driversAt+4:], 2)
	for i, d := range []struct {
		name string
		base uint64
	}{{"ntoskrnl.exe", 0xfffff805b6600000}, {driverName, driverStart}} {
		e, name := b[0x2800+i*driverSize:], 0x2c00+0x40*i
		le.PutUint32(e, uint32(name))
		le.PutUint64(e[driverBase:], d.base)
		le.PutUint32(e[driverBytes:], 0x10000)
		le.PutUint32(b[name:], uint32(len(d.name)))
		for j, u := range utf16.Encode([]rune(d.name)) {
			le.PutUint16(b[name+4+2*j:], u)
		}
	}
	return b
}

func TestADumpSaysWhoseCrashItWas(t *testing.T) {
	for name, c := range map[string]struct {
		dump   []byte
		offset uint64
		ours   bool
		err    error
	}{
		"in the driver":        {dump(0x640, 2, 1, driverStart+0x2725), 0x2725, true, nil},
		"on its first byte":    {dump(driverStart, 2, 1, 0), 0, true, nil},
		"just past it":         {dump(0, 0, 0, driverStart+0x10000), 0, false, nil},
		"in Windows itself":    {dump(0, 0, 0, 0xfffff805b6601234), 0, false, nil},
		"half written":         {dump(0, 0, 0, driverStart)[:0x2900], 0, false, errNotADump},
		"empty":                {nil, 0, false, errNotADump},
		"zeroes, still copied": {make([]byte, 0x3000), 0, false, errNotADump},
	} {
		code, offset, ours, err := blames(c.dump, driverFile)
		if ours != c.ours || offset != c.offset || err != c.err || err == nil && code != 0xd1 {
			t.Errorf("%s: %#x +%#x %v %v", name, code, offset, ours, err)
		}
	}
}

func TestADumpMayNameADriverByItsPath(t *testing.T) {
	defer func(was string) { driverName = was }(driverName)
	for name, want := range map[string]bool{`\SystemRoot\system32\DRIVERS\ndisrd.sys`: true, `\Dir\notndisrd.sys`: false, `ndisrd.sys\x`: false} {
		driverName = name
		if _, _, ours, err := blames(dump(0, driverStart+1), driverFile); ours != want || err != nil {
			t.Errorf("%s: %v %v", name, ours, err)
		}
	}
}

func TestTheDriversCrashesAreKeptAndStandItDown(t *testing.T) {
	dir := t.TempDir()
	at := time.Now().Truncate(time.Second)
	open := func() *crashLog {
		return &crashLog{path: filepath.Join(dir, "state", "crashes.json"), dir: filepath.Join(dir, "Minidump"),
			version: func() string { return "3.6.2.1" }}
	}
	put := func(name string, b []byte, when time.Time) {
		t.Helper()
		p := filepath.Join(dir, "Minidump", name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	c := open()
	look := func(now time.Time, crashes int, down bool) {
		t.Helper()
		if err := c.look(now); err != nil {
			t.Fatal(err)
		}
		if len(c.Crashes) != crashes || c.StoodDown(time.Time{}) != down {
			t.Fatalf("%d crashes, stood down %v", len(c.Crashes), c.StoodDown(time.Time{}))
		}
	}
	look(at, 0, false) // no directory: Windows never crashed
	if err := os.Mkdir(filepath.Join(dir, "Minidump"), 0o700); err != nil {
		t.Fatal(err)
	}
	ours, theirs := dump(0, 0, 0, driverStart+0x10), dump(0, 0, 0, 1)
	put("before.dmp", ours, at.Add(-time.Hour)) // another program's use of the driver, before Briard
	put("theirs.dmp", theirs, at.Add(time.Minute))
	put("one.dmp", ours, at.Add(time.Minute))
	put("two.dmp", ours[:0x2100], at.Add(2*time.Minute)) // Windows is still writing it
	look(at.Add(2*time.Minute), 1, false)
	look(at.Add(2*time.Minute), 1, false)
	put("two.dmp", ours, at.Add(2*time.Minute))
	c = open() // another start
	look(at.Add(3*time.Minute), 2, true)
	if x := c.Crashes[1]; x.Code != 0xd1 || x.Offset != 0x10 || x.Driver != "3.6.2.1" || filepath.Base(x.Dump) != "two.dmp" || !x.At.Equal(at.Add(2*time.Minute)) {
		t.Errorf("kept %+v", x)
	}
	// Asked for again, it starts from none.
	if retry := at.Add(5 * time.Minute); c.StoodDown(retry) {
		t.Error("stood down on the crashes before the retry")
	}
	put("three.dmp", ours, at.Add(6*time.Minute))
	look(at.Add(6*time.Minute), 3, true)
	if c.StoodDown(at.Add(5 * time.Minute)) {
		t.Error("stood down after one crash since the retry")
	}
	// Damaged, the file is made again from every dump Windows has, the one from before Briard too.
	if err := os.WriteFile(c.path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	c = open()
	look(at.Add(7*time.Minute), 4, true)
	if nic.NdisCrashLimit != 2 {
		t.Error("this test counts to two")
	}
}
