//go:build race

package par2

// raceBuild is set when the race detector is on. Arithmetic compared with
// its reference on one goroutine gains nothing from the detector and runs
// many times slower under it, so those tests do a share of their rounds.
const raceBuild = true
