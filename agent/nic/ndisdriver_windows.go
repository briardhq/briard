package nic

import (
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

// ndisDriverName is WinpkFilter's driver in the service manager.
const ndisDriverName = "ndisrd"

// NdisDriverInstalled reports whether WinpkFilter's driver is on this machine, whoever brought it. An
// answer it could not get is an error, never a no: on a no, an install takes the driver for its own.
func NdisDriverInstalled() (bool, error) {
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false, fmt.Errorf("the service manager: %w", err)
	}
	defer windows.CloseServiceHandle(m)
	s, err := windows.OpenService(m, windows.StringToUTF16Ptr(ndisDriverName), windows.SERVICE_QUERY_STATUS)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("asking for the %s driver: %w", ndisDriverName, err)
	}
	windows.CloseServiceHandle(s)
	return true, nil
}

// NdisDriverTaken reports whether a program is using WinpkFilter's driver on dev: the mode it set
// there, which the driver drops when the program ends. Two at once take the card from each other. No
// driver, or no answer from it, is no.
func NdisDriverTaken(dev string) bool {
	guid, _, ok := ndisCard(dev)
	if !ok {
		return false
	}
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(`\\.\NDISRD`), windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	ask := func(call uint32, b []byte) error {
		var got uint32
		return windows.DeviceIoControl(h, NdisCall(call), &b[0], uint32(len(b)), &b[0], uint32(len(b)), &got, nil)
	}
	list := make([]byte, NdisListSize)
	if ask(NdisListCards, list) != nil {
		return false
	}
	card, _ := NdisCardIn(list, guid)
	if card == 0 {
		return false
	}
	mode := make([]byte, 12)
	binary.LittleEndian.PutUint64(mode, card)
	return ask(NdisGetMode, mode) == nil && binary.LittleEndian.Uint32(mode[8:]) != 0
}
