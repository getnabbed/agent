//go:build !arm64 && !arm && !amd64

package main

func cpucacheCore() string { return "" }

// features is empty where the agent chooses no kernels by them.
func features() []string { return nil }
