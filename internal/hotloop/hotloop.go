// Package hotloop describes the implementations of the agent's hot loops so
// that a command can time them on the machine it runs on: which there are,
// which one the agent picks there, and a function that runs each over a
// known number of bytes. bench/armcheck is that command.
package hotloop

// Probe is one implementation of one hot loop.
type Probe struct {
	// Loop names what is computed, the same for every implementation of
	// it: "yenc decode".
	Loop string
	// Kernel names the implementation: "neon", "portable".
	Kernel string
	// Selected says this is the implementation the agent uses on this
	// machine.
	Selected bool
	// Bytes is how many bytes of payload one call of Run handles, and
	// Note what the bytes are where that is not plain.
	Bytes int64
	Note  string
	// Run does the work once. It is not safe for concurrent use.
	Run func()
}
