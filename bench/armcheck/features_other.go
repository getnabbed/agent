//go:build !arm64 && !arm && !amd64

package main

func cpucacheCore() string { return "" }

// features is empty where the agent chooses no kernels by them.
func features() []string { return nil }

// likePi4 is empty: the comparison is for the arm64 build.
func likePi4() string { return "" }
