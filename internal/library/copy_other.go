//go:build !linux && !darwin

package library

import (
	"errors"
	"os"
)

// kernelRungs is empty here: the read and write loop does every copy.
//
// On Windows that is deliberate. CopyFileEx takes paths, and a copy by path
// could be redirected by swapping a folder for a junction while it runs.
// The loop writes through the open folder instead (see place_windows.go).
var kernelRungs []rung

// cloneNew is not available here.
func cloneNew(*os.File, *folder, string) error { return errors.ErrUnsupported }

// touch is for clones made by cloneNew.
func touch(*os.File) {}

// prepareFiles does nothing here.
func prepareFiles(*copyState) {}
