package host

import (
	"context"
	"os"
)

// updateLog is what the last update runs said, in the file their script writes.
func updateLog(context.Context) string {
	b, err := os.ReadFile(logDir + `\briard-update.log`)
	if err != nil {
		return err.Error()
	}
	return string(b)
}
