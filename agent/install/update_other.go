//go:build !windows

package install

const (
	artifactAgent  = "briard-agent"
	artifactTether = "briard-tether" // the Zigbee stick's server, its own project's release
	artifactQEMU   = "qemu-bundle.tar.zst"
)
