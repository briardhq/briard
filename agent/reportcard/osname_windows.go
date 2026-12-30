package reportcard

import (
	"fmt"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// OSName is the machine's system in one line, as a failure report names it: the edition, the
// feature update and the full build, which is what a Windows fault is looked up by.
func OSName() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "Windows"
	}
	defer k.Close()
	str := func(name string) string { s, _, _ := k.GetStringValue(name); return s }
	ubr, _, _ := k.GetIntegerValue("UBR")
	return osName(str("ProductName"), str("DisplayVersion"), str("CurrentBuildNumber"), ubr)
}

// windows11Build is the first build of Windows 11, whose ProductName still says Windows 10.
const windows11Build = "22000"

func osName(product, display, build string, ubr uint64) string {
	if product == "" {
		product = "Windows"
	}
	if len(build) == len(windows11Build) && build >= windows11Build {
		product = strings.Replace(product, "Windows 10", "Windows 11", 1)
	}
	if display != "" {
		product += " " + display
	}
	if build != "" {
		product += fmt.Sprintf(", build %s.%d", build, ubr)
	}
	return product
}
