//go:build !linux

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "benchlimit: needs Linux control groups")
	os.Exit(2)
}
