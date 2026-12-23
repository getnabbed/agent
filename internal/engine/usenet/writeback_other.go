//go:build !linux

package usenet

import "os"

// canWriteBehind says startWriteback does something on this system.
const canWriteBehind = false

// startWriteback does nothing here: the systems this builds for have no
// way to start writing a file's pages without waiting for them.
func startWriteback(*os.File) {}
