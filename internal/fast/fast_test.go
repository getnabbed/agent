package fast

import (
	"slices"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	cases := []struct {
		in   []string
		want Set
	}{
		{nil, None},
		{[]string{"none"}, None},
		{[]string{"all"}, All},
		{[]string{"yenc", "Pipelining"}, YEnc | Pipelining},
		{[]string{" write-once ", ""}, WriteOnce},
		{[]string{"none", "import"}, Import},
		{[]string{"all", "none"}, All},
	}

	for _, c := range cases {
		got, err := Parse(c.in)
		if err != nil || got != c.want {
			t.Fatalf("Parse(%q) = %v, %v, want %v", c.in, got, err, c.want)
		}
	}
}

func TestParseUnknownListsTheValidNames(t *testing.T) {
	_, err := Parse([]string{"yenc", "warp"})
	if err == nil {
		t.Fatal("Parse accepted an unknown name")
	}

	for _, name := range append(Names(), "all", "none", `"warp"`) {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("error %q does not name %s", err, name)
		}
	}
}

func TestEveryPathHasOneName(t *testing.T) {
	var seen Set

	for _, name := range Names() {
		s, err := Parse([]string{name})
		if err != nil || s == None || s&(s-1) != 0 || seen&s != 0 {
			t.Fatalf("Parse(%q) = %b, %v, want one path not yet seen", name, s, err)
		}

		seen |= s

		if got := s.Names(); !slices.Equal(got, []string{name}) {
			t.Fatalf("Names of %q = %q", name, got)
		}
	}

	if seen != All {
		t.Fatalf("named paths = %b, want All = %b", seen, All)
	}
}

func TestString(t *testing.T) {
	if got := None.String(); got != "none" {
		t.Fatalf("None = %q", got)
	}

	if got := All.String(); got != "all" {
		t.Fatalf("All = %q", got)
	}

	if got := (Pipelining | YEnc).String(); got != "yenc,pipelining" {
		t.Fatalf("got %q, want the names in listing order", got)
	}

	back, err := Parse(Split((RARFast | Import | StopEarly).String()))
	if err != nil || back != RARFast|Import|StopEarly {
		t.Fatalf("String did not round-trip: %v, %v", back, err)
	}
}

func TestSplit(t *testing.T) {
	if got := Split(" yenc, par2\tpipelining,,"); !slices.Equal(got, []string{"yenc", "par2", "pipelining"}) {
		t.Fatalf("got %q", got)
	}
}

func TestWriteOnceNeedsHashing(t *testing.T) {
	got, implied := WriteOnce.Resolve()
	if got != WriteOnce|HashWhileWriting || implied != HashWhileWriting {
		t.Fatalf("Resolve = %v, implied %v", got, implied)
	}

	if got, implied := (WriteOnce | HashWhileWriting | YEnc).Resolve(); got != WriteOnce|HashWhileWriting|YEnc || implied != None {
		t.Fatalf("Resolve = %v, implied %v, want nothing added", got, implied)
	}

	if got, implied := All.Resolve(); got != All || implied != None {
		t.Fatalf("Resolve(All) = %v, implied %v", got, implied)
	}
}
