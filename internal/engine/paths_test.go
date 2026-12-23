package engine

import (
	"strings"
	"testing"

	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

func TestPathsSayNothingForAnOrdinaryDownload(t *testing.T) {
	var (
		p Paths
		n Notes
	)

	p.Note(&n, nil)

	if got := n.Drain(); len(got) != 0 {
		t.Fatalf("got %d notes for a download that took no fast path, want none", len(got))
	}

	var none *Paths

	none.Used("yenc", "avx2")
	none.GaveUp("write-once", "x")
	none.Note(&n, nil)

	if got := n.Drain(); len(got) != 0 {
		t.Fatalf("got %d notes from a nil collector, want none", len(got))
	}
}

func TestPathsNoteNamesWhatWasUsedAndGivenUp(t *testing.T) {
	var (
		p Paths
		n Notes
	)

	p.Used("yenc", "avx2")
	p.Used("pipelining", "depth 8")
	p.Used("yenc", "avx2")
	p.Note(&n, nil)

	got := n.Drain()
	if len(got) != 1 || got[0].GetCode() != CodeFastPaths || got[0].GetSeverity() != pb.Severity_SEVERITY_INFO {
		t.Fatalf("got notes %v, want one fast.paths at info", got)
	}

	if a := got[0].GetAttrs(); a["used"] != "yenc,pipelining" || a["detail.yenc"] != "avx2" || a["detail.pipelining"] != "depth 8" || a["gave_up"] != "" {
		t.Fatalf("got attrs %v", a)
	}

	if got[0].GetMessage() != "fast paths used: yenc (avx2), pipelining (depth 8)" {
		t.Fatalf("got message %q", got[0].GetMessage())
	}

	p.GaveUp("write-once", "the set is compressed")
	p.Note(&n, nil)

	// Not taking a path is no fault; a path that failed is a warning.
	if got = n.Drain(); len(got) != 1 || got[0].GetSeverity() != pb.Severity_SEVERITY_INFO {
		t.Fatalf("got notes %v, want one at info", got)
	}

	p.Failed("yenc", "kernel avx2 failed its self-test")
	p.Note(&n, nil)

	got = n.Drain()
	if len(got) != 1 || got[0].GetSeverity() != pb.Severity_SEVERITY_WARNING {
		t.Fatalf("got notes %v, want one warning", got)
	}

	a := got[0].GetAttrs()
	if a["gave_up"] != "write-once,yenc" || !strings.Contains(a["reasons"], "write-once: the set is compressed") ||
		!strings.Contains(a["reasons"], "yenc: kernel avx2 failed its self-test") || a["used"] != "yenc,pipelining" {
		t.Fatalf("got attrs %v", a)
	}

	if !strings.Contains(got[0].GetMessage(), "gave up write-once: the set is compressed") {
		t.Fatalf("got message %q", got[0].GetMessage())
	}
}

// Every path at once, each with a detail, still fits a note: used,
// gave_up and reasons are kept whatever else is dropped.
func TestPathsNoteKeepsTheSummaryWithinTheLimits(t *testing.T) {
	var (
		p Paths
		n Notes
	)

	for _, name := range []string{"yenc", "par2", "pipelining", "hash-while-writing", "write-once", "early-extract", "rar-fast", "import", "stop-early"} {
		p.Used(name, "detail of "+name)
		p.GaveUp(name, strings.Repeat("because ", 10))
	}

	p.Note(&n, nil)

	got := n.Drain()
	if len(got) != 1 {
		t.Fatalf("got %d notes, want 1", len(got))
	}

	a := got[0].GetAttrs()
	if len(a) > maxNoteAttrs || a["used"] == "" || a["gave_up"] == "" || a["reasons"] == "" {
		t.Fatalf("got %d attrs %v, want at most %d with used, gave_up and reasons", len(a), a, maxNoteAttrs)
	}

	if len(got[0].GetMessage()) > maxNoteMessage {
		t.Fatalf("got a message of %d bytes", len(got[0].GetMessage()))
	}
}
