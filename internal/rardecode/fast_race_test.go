//go:build race

package rardecode

// raceEnabled says the tests run under the race detector, where decoding
// takes ten times as long. The decoders start no goroutines, so the
// largest sets and most of the damaged copies are left out there.
const raceEnabled = true
