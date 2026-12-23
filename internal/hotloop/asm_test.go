package hotloop

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// armBaseline is every instruction the agent's arm64 assembly may use:
// ARMv8.0-A's integer set and Advanced SIMD, which every 64-bit ARM
// processor has. A Raspberry Pi 4 has nothing more: no AES, no SHA, no
// 64-bit polynomial multiplication, no atomics, no dot product, no SVE.
// qemu's cortex-a72 has the first three, so running there proves less
// than it seems; this list is the check that needs no hardware.
//
// Add an instruction here only if it is in that baseline. WORD, which can
// encode anything, stays out.
var armBaseline = strings.Fields(`
	ADD ADDW AND ANDW B BEQ BICW BLO BNE CBNZ CBZ CMP EORW FMOVD FMOVQ LDP LDPW LSR
	MOVBU MOVD MOVHU MOVW MOVWU MUL ORNW PRFM RET RORW STPW SUB SUBS TEXT
	VADD VADDV VAND VBIT VCMEQ VDUP VEOR VEXT VLD1 VLD1R VLD2 VMOV VMOVI VORN VORR
	VPMULL VPMULL2 VSHL VSHRN VST1 VST2 VSUB VTBL VTRN1 VTRN2 VUADDLV VUSHR VUSRA
	VUZP1 VUZP2 VZIP1`)

var (
	asmDefine = regexp.MustCompile(`^#define\s+(\w+)(\([^)]*\))?`)
	asmLabel  = regexp.MustCompile(`^\w+:`)
)

// outsideBaseline returns, for the arm64 assembly source src of the file
// called path, one line for each instruction a Raspberry Pi 4 lacks.
func outsideBaseline(path, src string) []string {
	allowed := map[string]bool{}
	for _, m := range armBaseline {
		allowed[m] = true
	}

	var (
		found  []string
		macros = map[string]bool{}
	)

	for n, line := range strings.Split(src, "\n") {
		line, _, _ = strings.Cut(line, "//")
		line = strings.TrimSuffix(strings.TrimSpace(line), `\`)

		if m := asmDefine.FindStringSubmatch(line); m != nil {
			macros[m[1]] = true
			line = line[len(m[0]):]
		} else if strings.HasPrefix(line, "#") {
			continue
		}

		for _, stmt := range strings.Split(line, ";") {
			stmt = strings.TrimSpace(asmLabel.ReplaceAllString(strings.TrimSpace(stmt), ""))
			if stmt == "" {
				continue
			}

			word := strings.FieldsFunc(stmt, func(r rune) bool { return r == ' ' || r == '\t' || r == '(' })[0]
			name, _, _ := strings.Cut(word, ".") // VLD1.P, MOVD.W

			switch {
			case macros[name]:
			case !allowed[name]:
				found = append(found, fmt.Sprintf("%s:%d: %s is not in the baseline every arm64 processor has", path, n+1, word))
			case strings.HasPrefix(name, "VPMULL") && !strings.Contains(stmt, ".B8") && !strings.Contains(stmt, ".B16"):
				found = append(found, fmt.Sprintf("%s:%d: %s on 64-bit lanes needs the PMULL feature, which a Raspberry Pi 4 lacks", path, n+1, stmt))
			}
		}
	}

	return found
}

// moduleRoot returns the directory that holds go.mod, found from the
// test's own directory upwards.
func moduleRoot(t *testing.T) string {
	t.Helper()

	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("found no go.mod above the test's directory")
		}

		dir = parent
	}
}

// Every instruction in the arm64 assembly is one a Raspberry Pi 4 has.
//
// The test finds the assembly itself, wherever in the module it is, and
// names what it read: it knows of no package and of no number of files. A
// module with no arm64 assembly has nothing to check and passes;
// TestBaselineCheckFindsWhatIsOutside is what shows that the check sees.
func TestARMAssemblyKeepsToTheBaseline(t *testing.T) {
	root := moduleRoot(t)

	var files []string

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		// Not what the go tool builds: hidden directories, testdata and
		// vendored modules.
		if name := d.Name(); d.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor") {
				return filepath.SkipDir
			}

			return nil
		}

		if !strings.HasSuffix(path, "_arm64.s") {
			return nil
		}

		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}

		files = append(files, filepath.ToSlash(rel))

		for _, line := range outsideBaseline(filepath.ToSlash(rel), string(raw)) {
			t.Error(line)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(files) == 0 {
		t.Log("the module has no arm64 assembly: nothing to check")
		return
	}

	t.Logf("checked %d arm64 assembly files: %s", len(files), strings.Join(files, ", "))
}

// The check reads assembly as the assembler does: it passes what is in the
// baseline, in every form the agent's files use, and reports each
// instruction that is not, by file and line.
func TestBaselineCheckFindsWhatIsOutside(t *testing.T) {
	const inside = `#include "textflag.h"

#define ROUND(a, b) \
	EORW	a, b; \
	RORW	$7, b

// func kernel(dst, src *byte, n int)
TEXT ·kernel(SB), NOSPLIT, $0-24
	MOVD	dst+0(FP), R0
	VLD1.P	32(R1), [V0.B16, V1.B16]
	VPMULL	V0.B8, V1.B8, V2.H8 // AESE in a comment
	VPMULL2	V0.B16, V1.B16, V3.H8
	ROUND(R2, R3)
loop:
	SUBS	$1, R4; BNE	loop
	MOVD.W	R5, -8(RSP)
	RET
`

	if got := outsideBaseline("in.s", inside); len(got) != 0 {
		t.Fatalf("got %q for assembly inside the baseline, want nothing", got)
	}

	const outside = `TEXT ·kernel(SB), NOSPLIT, $0-24
	AESE	V0.B16, V1.B16
	VPMULL	V0.D1, V1.D1, V2.Q1
	MOVD	R0, R1; SHA256H	V0.S4, V1, V2
	WORD	$0x4e284800
#define CRC(a) CRC32CX a, R1
	LDADDALD	R0, (R1), R2
	RET
`

	got := outsideBaseline("out.s", outside)

	want := []string{"out.s:2: AESE ", "out.s:3: VPMULL", "out.s:4: SHA256H ", "out.s:5: WORD ", "out.s:6: CRC32CX ", "out.s:7: LDADDALD "}
	if len(got) != len(want) {
		t.Fatalf("got %d findings %q, want %d", len(got), got, len(want))
	}

	for i, w := range want {
		if !strings.HasPrefix(got[i], w) {
			t.Fatalf("got finding %q, want it to start with %q", got[i], w)
		}
	}
}
