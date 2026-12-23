//go:build !linux

package library

import (
	"errors"
	"os"
	"testing"
)

// noClone makes every copy move the bytes for the rest of the test, as on
// a file system that cannot clone.
func noClone(t *testing.T) {
	t.Helper()

	setHooks(t, func() {
		hooks.cloneNew = func(*os.File, *folder, string) error { return errors.ErrUnsupported }
	})
}
