// `briard uninstall`: take briard off this machine and leave the host the way its installer
// found it.
//
// The install is the spec: everything here undoes one thing the installer or the agent made, and
// nothing else; each OS's arm (uninstall_linux.go, uninstall_windows.go) lists what that is there.
// The pet -- this node's state directory, the data volume and the identity it is keyed to -- is
// kept unless the operator asks for it to go, and kept whole, not the data file alone: the volume
// is keyed to this node's identity and its address and name are records beside it, so a data.img
// without them is a file nothing can open, while the whole dir is exactly what a reinstall
// resumes, as the cattle/pet reinstall does (install-macvtap). Deleting it is the one destructive
// act here, gated on the explicit flag the CLI asks for, never implied.
//
// Order is the safety. The node goes down first, exactly as `briard stop` does it (Stop): the act
// in flight aborted and named, the guest powered off cleanly -- or, with no agent answering, the
// agent's unit and the guest stopped from here. Then the units and the tether briard installed,
// and one that will not go ends the uninstall there: nothing is deleted from under a guest that is
// still running. The install tree goes last, because it holds this very binary, so an uninstall
// that stopped half way can be run again.
package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Uninstall removes briard from this machine; deleteData also removes its pet state, the data
// volume included. It returns the first thing it could not do, having said what it did.
func (cfg Config) Uninstall(ctx context.Context, deleteData bool, logf func(string, ...any)) error {
	if err := cfg.Stop(ctx, logf); err != nil {
		return fmt.Errorf("stopping briard: %w -- nothing was removed; fix that and run this again", err)
	}
	if err := cfg.removeServices(ctx, logf); err != nil {
		return fmt.Errorf("%w -- nothing else was removed; fix that and run this again", err)
	}
	if err := tetherAt(prefixDir, cfg.layout().Base).remove(ctx, logf); err != nil {
		return fmt.Errorf("%w -- nothing else was removed; fix that and run this again", err)
	}
	logf("stopped and removed briard's system services")

	var errs []error
	if err := cfg.removeNetwork(ctx, logf); err != nil {
		errs = append(errs, err)
	} else {
		logf("removed briard's network devices")
	}
	if _, err := putHostsLines(hostsPath(), nil); err != nil {
		errs = append(errs, fmt.Errorf("taking briard's names out of the hosts file: %w", err))
	}
	// Absolute and not a root: this is a recursive delete of a path read out of a config.
	dir := cfg.stateDir()
	del := deleteData && filepath.IsAbs(dir) && filepath.Dir(dir) != dir
	if del {
		errs = append(errs, cfg.removeDisks(logf))
	}
	errs = append(errs, cfg.removeFiles(del, logf))
	if del {
		logf("deleted %s: this machine's data volume and identity", dir)
	} else if dir != "" {
		// config.env stays with the data: it says where the disks are, and an install that finds
		// it is an install over this node, which makes no disk (fillEarly).
		kept := dir
		if !strings.HasPrefix(dir, prefixDir+string(filepath.Separator)) {
			kept = dir + " " + prefixDir
		}
		logf("kept %s, with %s: your data, this machine's identity and where its disks are. "+
			"Installing again picks them up; "+deleteHint, dir, defaultConfigFile, kept)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	logf("briard is uninstalled")
	return nil
}

// removeDisks deletes the disks config.env names, wherever they are, with the data disk's LUKS
// header backup beside it: a disk need not be under the state directory the uninstall deletes.
// The paths are the ones this node ran on, read out of its own config, so a config that names
// none deletes nothing.
func (cfg Config) removeDisks(logf func(string, ...any)) error {
	var errs []error
	for _, p := range []string{cfg.DataDisk, cfg.StateDisk} {
		if !filepath.IsAbs(p) {
			continue
		}
		gone := []string{p}
		if p == cfg.DataDisk {
			gone = append(gone, filepath.Join(filepath.Dir(p), luksHeaderName))
		}
		for _, q := range gone {
			if err := os.Remove(q); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			} else if err == nil {
				logf("deleted %s", q)
			}
		}
		// A folder `briard storage move` put the disk in goes too, once nothing is left in it:
		// a remove of a folder that holds anything fails, and is not an error here. The state
		// directory is the uninstall's own to remove.
		if d := filepath.Dir(p); !sameDir(d, cfg.stateDir()) && os.Remove(d) == nil {
			logf("deleted %s", d)
		}
	}
	return errors.Join(errs...)
}
