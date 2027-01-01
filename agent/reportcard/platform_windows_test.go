package reportcard

// platformRefusals are the Windows host's hard requirements, each refused with its fix.
var platformRefusals = []refusal{
	{"not an administrator", func(f *HostFacts) { f.Elevated = false }, "admin", "administrator"},
	{"no hypervisor platform", func(f *HostFacts) { f.Hypervisor = false }, "hypervisor", "Windows Hypervisor Platform"},
	{"a bridge and no TAP driver", func(f *HostFacts) { f.Bridged, f.TAP = true, false }, "tap", "uninstall"},
	{"the driver in use", func(f *HostFacts) { f.DriverTaken = true }, "driver", "uninstall that program"},
}
