package hotloop

import (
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

// Every instruction in the arm64 assembly is one a Raspberry Pi 4 has.
func TestARMAssemblyKeepsToTheBaseline(t *testing.T) {
	allowed := map[string]bool{}
	for _, m := range armBaseline {
		allowed[m] = true
	}

	files := 0

	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, "_arm64.s") {
			return err
		}

		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		files++
		macros := map[string]bool{}

		for n, line := range strings.Split(string(raw), "\n") {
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
					t.Errorf("%s:%d: %s is not in the baseline every arm64 processor has", path, n+1, word)
				case strings.HasPrefix(name, "VPMULL") && !strings.Contains(stmt, ".B8") && !strings.Contains(stmt, ".B16"):
					t.Errorf("%s:%d: %s on 64-bit lanes needs the PMULL feature, which a Raspberry Pi 4 lacks", path, n+1, stmt)
				}
			}
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if files < 6 {
		t.Fatalf("got %d arm64 assembly files, want the six there were when this was written, or more", files)
	}
}
