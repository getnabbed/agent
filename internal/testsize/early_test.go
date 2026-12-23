package testsize

import "testing"

// early is what a package-level initialiser gets: the panic, recovered.
var early = func() (r any) {
	defer func() { r = recover() }()

	return Reduced()
}()

// Asked from a package-level initialiser, Reduced panics rather than say
// no before the coverage mode is known.
func TestReducedRefusesToAnswerEarly(t *testing.T) {
	if _, ok := early.(string); !ok {
		t.Fatalf("got %v from Reduced in a package-level initialiser, want a panic", early)
	}
}
