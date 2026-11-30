package reportcard

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

// MemTotalMB is the machine's RAM as the OS reports it (MemTotal, below the DIMMs' size), in MB; 0
// when it cannot be read. The host agent sizes its guest's growth ceiling from the same number the
// report card grades.
func MemTotalMB() int { return meminfoMB("MemTotal:") }

// MemAvailableMB is what the machine could give a new use without swapping (MemAvailable: free
// memory and the cache the kernel would drop for it), in MB; 0 when it cannot be read. The host
// agent grows its guest only while this stays above the host's floor.
func MemAvailableMB() int { return meminfoMB("MemAvailable:") }

// meminfoMB is one line of /proc/meminfo, in MB; 0 when it cannot be read.
func meminfoMB(key string) int {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, key) {
			continue
		}
		fields := strings.Fields(line) // MemTotal:  16384000 kB
		if len(fields) >= 2 {
			if kb, err := strconv.Atoi(fields[1]); err == nil {
				return kb / 1024
			}
		}
	}
	_ = sc.Err()
	return 0
}
