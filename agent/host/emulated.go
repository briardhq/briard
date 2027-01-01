package host

import "briard.io/shared/notify"

// A Windows PC whose guest runs emulated: everything works, several times slower, and nothing else
// says so. Two alerts, because the household can mend one of them and only we can look into the
// other: Windows does not run its hypervisor, which after the restart an install asks for is almost
// always virtualization turned off in the firmware, or it does and qemu could not use it.
//
// Nothing predicts it at the install: what Windows says there of the firmware and of the processor
// is wrong on some machines, and turning virtualization on takes a restart either way.

const (
	virtualizationAlertKey = "virtualization"
	emulatedAlertKey       = "emulated"

	// virtualizationPage is Microsoft's own, in the reader's language: how to get to the firmware's
	// settings from Windows, and each maker's page for the setting.
	virtualizationPage = "https://support.microsoft.com/windows/experience/enable-virtualization-on-windows"
)

// emulatedAlerts is what is asserted: off says that Windows has its hypervisor platform and does not
// run the hypervisor.
func emulatedAlerts(emulated, off bool) []notify.Alert {
	const title = "Briard is running slowly"
	virtualization := notify.Alert{Key: virtualizationAlertKey, Kind: notify.Resolved,
		Title: "Briard runs at full speed again", Body: "Windows can use this PC's virtualization."}
	other := notify.Alert{Key: emulatedAlertKey, Kind: notify.Resolved,
		Title: "Briard runs at full speed again", Body: "Briard can use this PC's virtualization."}
	switch {
	case emulated && off:
		virtualization = notify.Alert{Key: virtualizationAlertKey, Kind: notify.Open, Severity: notify.Warning, Title: title,
			Body: "Windows cannot use this PC's virtualization. It is most likely turned off in the PC's firmware (BIOS) settings. " +
				"How to turn it on: " + virtualizationPage}
	case emulated:
		other = notify.Alert{Key: emulatedAlertKey, Kind: notify.Open, Severity: notify.Warning, Title: title,
			Body: "Briard cannot use this PC's virtualization, and its apps are several times slower than they should be."}
	}
	return []notify.Alert{virtualization, other}
}
