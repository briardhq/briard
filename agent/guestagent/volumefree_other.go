//go:build !linux

package guestagent

import "errors"

// fsFree refuses: the volume is mounted inside the guest, which is Linux, and any other system
// links this package only for the client half that talks to it.
func fsFree(string) (int64, error) {
	return 0, errors.New("read only inside the guest")
}
