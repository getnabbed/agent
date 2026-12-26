//go:build !linux

package main

func machine() string { return "" }

func deviceOf(string) (major, minor uint32, ok bool) { return 0, 0, false }

func freeBytes(string) int64 { return 0 }
