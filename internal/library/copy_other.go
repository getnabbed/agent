//go:build !linux && !darwin

package library

import "os"

// kernelRungs is empty here: the read and write loop does every copy.
//
// On Windows that is deliberate. CopyFileEx takes paths, and a copy by path
// could be redirected by swapping a folder for a junction while it runs.
// The loop writes through the open folder instead (see place_windows.go).
var kernelRungs []rung

// cloneNew is nil here: no clone is made under a new name.
var cloneNew func(in *os.File, d *folder, name string) error

// touch is for clones made by cloneNew.
func touch(*os.File) {}
