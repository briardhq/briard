package reportcard

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// memoryStatusEx is MEMORYSTATUSEX, which x/sys/windows does not define.
type memoryStatusEx struct {
	Length, MemoryLoad                                 uint32
	TotalPhys, AvailPhys, TotalPageFile, AvailPageFile uint64
	TotalVirtual, AvailVirtual, AvailExtendedVirtual   uint64
}

var procGlobalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// MemTotalMB is the machine's RAM as the OS reports it (TotalPhys), in MB; 0 when it cannot be read.
func MemTotalMB() int {
	m := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0
	}
	return int(m.TotalPhys >> 20)
}

// MemAvailableMB is what the machine could give a new use, in MB; 0 when it cannot be read. The
// lesser of two readings, because the VM's memory is committed when it is given: free physical
// memory (AvailPhys), and what is left to commit (AvailPageFile, the commit limit less what is
// committed). The host agent grows its guest only while this stays above the host's floor.
func MemAvailableMB() int {
	m := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&m))); r == 0 {
		return 0
	}
	return int(min(m.AvailPhys, m.AvailPageFile) >> 20)
}
