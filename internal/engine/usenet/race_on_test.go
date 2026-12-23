//go:build race

package usenet

// raceEnabled reports whether the race detector is on. sync.Pool drops
// items at random under it.
const raceEnabled = true
