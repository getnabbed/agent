//go:build unix

package library

import (
	"syscall"
	"testing"
)

// pipeSubstitute is a named pipe put where a clone was made. Opening one
// for writing waits for a reader.
var pipeSubstitute = []substitute{{"a named pipe", func(t *testing.T, path, _ string) {
	t.Helper()

	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
}}}
