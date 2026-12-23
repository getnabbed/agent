//go:build !darwin

package library

import (
	"os"
	"testing"
)

// cloneForTest returns the clone call tests make their clones with: a
// stand-in here, where the platform has none.
func cloneForTest(*testing.T, string) func(in *os.File, d *folder, name string) error {
	return fakeClone
}
