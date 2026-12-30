package main

import (
	"errors"
	"strings"
	"unicode/utf16"
)

// Windows leaves a small dump of each crash (C:\Windows\Minidump) once it has started again. This
// reads the little of it that says whose crash it was, by the blue screen's own rule for "What
// failed": the driver one of the stop code's four parameters points into. That is less than a
// debugger's walk of the stack, and is meant to be: this driver is on the stack of whatever the
// network card's own driver does, and being there is no fault.

// The dump's layout: the 64-bit crash header, then the small dump's own.
const (
	dumpMagic   = "PAGEDU64"
	dumpCode    = 0x38 // the stop code, 4 bytes, and its parameters from 0x40, 8 bytes each
	dumpKind    = 0xf98
	kindSmall   = 4
	smallHead   = 0x2000
	driversAt   = smallHead + 0x30 // where the drivers' list is, and its count
	driverSize  = 0x90             // of an entry: where its name is, and the kernel's own record
	driverBase  = 0x38
	driverBytes = 0x48
)

var errNotADump = errors.New("not a small memory dump, or not all of it")

// blames says whether a dump holds driver (a file's name) to blame, with the stop code and the
// offset in the driver.
func blames(b []byte, driver string) (code uint32, offset uint64, yes bool, err error) {
	defer func() { // every offset below comes from the file
		if recover() != nil {
			err = errNotADump
		}
	}()
	if len(b) < smallHead || string(b[:8]) != dumpMagic || le.Uint32(b[dumpKind:]) != kindSmall {
		return 0, 0, false, errNotADump
	}
	code = le.Uint32(b[dumpCode:])
	list, count := int(le.Uint32(b[driversAt:])), int(le.Uint32(b[driversAt+4:]))
	for i := range count {
		d := b[list+i*driverSize:][:driverSize]
		// A bare file name in some dumps and a full path in others, on one Windows.
		name := dumpString(b, int(le.Uint32(d)))
		if !strings.EqualFold(name[strings.LastIndexByte(name, '\\')+1:], driver) {
			continue
		}
		base, size := le.Uint64(d[driverBase:]), uint64(le.Uint32(d[driverBytes:]))
		for p := range 4 {
			if a := le.Uint64(b[dumpCode+8+8*p:]); a >= base && a-base < size {
				return code, a - base, true, nil
			}
		}
	}
	return code, 0, false, nil
}

// dumpString is a length in characters and then that many, UTF-16.
func dumpString(b []byte, at int) string {
	n := int(le.Uint32(b[at:]))
	b = b[at+4:][:2*n]
	u := make([]uint16, n)
	for i := range u {
		u[i] = le.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}
