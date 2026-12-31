package nic

import (
	"context"
	"errors"
)

// briard-ndis is Windows' alone (ndis.go).

func ndisHost() bool                       { return false }
func ndisCard(string) (string, bool, bool) { return "", false, false }
func swallowed(string) bool                { return false }
func hasIP(string) bool                    { return false }
func convergeNdis(context.Context, Spec) error {
	return errors.New("nic: briard-ndis is Windows' alone")
}
func convergedNdis(Spec) bool { return false }
