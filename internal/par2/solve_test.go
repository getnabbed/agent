package par2

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
)

// solveReference is the elimination the package started with, on words
// with the scalar tables: the reference for solve. It inverts the matrix of the lost slices' constants raised to the
// recovery exponents, A[p][m] = c_cols[m] ^ e_p. It picks k independent rows
// among rows and returns the inverse with the rows it used, in order.
// Elimination is Gauss–Jordan in place: once column p is reduced it holds
// the inverse's column p, so the matrix needs no identity beside it.
func solveReference(ctx context.Context, g *field, cols []int, rows []RecoverySlice) ([][]uint16, []RecoverySlice, error) {
	k := len(cols)

	a := make([][]uint16, len(rows))
	for p, r := range rows {
		a[p] = make([]uint16, k)
		for m, c := range cols {
			a[p][m] = g.coefficient(c, r.Exponent)
		}
	}

	order := slices.Clone(rows)

	var t mulTable

	for p := range k {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}

		piv := -1
		for r := p; r < len(a); r++ {
			if a[r][p] != 0 {
				piv = r
				break
			}
		}

		if piv < 0 {
			return nil, nil, fmt.Errorf("%w: %d damaged slices, %d recovery slices tried", ErrSingular, k, len(rows))
		}

		a[p], a[piv] = a[piv], a[p]
		order[p], order[piv] = order[piv], order[p]

		inv := g.inv(a[p][p])
		a[p][p] = 1
		refTable(g, inv, &t)

		for i, w := range a[p] {
			a[p][i] = t.lo[w&0xff] ^ t.hi[w>>8]
		}

		for r := range a {
			f := a[r][p]
			if r == p || f == 0 {
				continue
			}

			a[r][p] = 0
			refTable(g, f, &t)
			refMulAdd(a[r], a[p], &t)
		}
	}

	return a[:k], order[:k], nil
}

// solve picks the same rows and returns the same inverse as the reference,
// for small and large matrices, with spare and dependent rows, on every
// kernel and with several workers.
func TestSolveMatchesReference(t *testing.T) {
	g := gf()

	eachKernel(t, func(t *testing.T, k *kernel) {
		rng := rand.New(rand.NewPCG(51, 52))

		for round := range rounds(40) {
			n := 1 + rng.IntN(40)
			if round%10 == 9 && !raceBuild {
				n = 300
			}

			cols := rng.Perm(maxInputSlices)[:n]
			slices.Sort(cols)

			var rows []RecoverySlice

			for _, e := range rng.Perm(3000)[:n+rng.IntN(8)] {
				rows = append(rows, RecoverySlice{Exponent: uint32(e)})

				// Now and then a row that depends on the one before.
				if rng.IntN(6) == 0 {
					rows = append(rows, RecoverySlice{Exponent: uint32(e) + gfOrder})
				}
			}

			wantInv, wantRows, wantErr := solveReference(context.Background(), g, cols, rows)
			gotInv, gotRows, gotErr := solve(context.Background(), g, k, 1+round%4, cols, rows)

			if (wantErr == nil) != (gotErr == nil) || errors.Is(wantErr, ErrSingular) != errors.Is(gotErr, ErrSingular) {
				t.Fatalf("round %d: got %v, want %v", round, gotErr, wantErr)
			}

			if !reflect.DeepEqual(gotInv, wantInv) || !reflect.DeepEqual(gotRows, wantRows) {
				t.Fatalf("round %d (%d columns, %d rows): got an inverse or row choice differing from the reference", round, n, len(rows))
			}
		}
	})
}

func BenchmarkSolve(b *testing.B) {
	g := gf()

	for _, n := range []int{100, 1000} {
		cols := make([]int, n)
		rows := make([]RecoverySlice, n+spareRows)

		for i := range cols {
			cols[i] = 7 * i
		}

		for i := range rows {
			rows[i].Exponent = uint32(i)
		}

		b.Run(fmt.Sprintf("reference/%d", n), func(b *testing.B) {
			for b.Loop() {
				if _, _, err := solveReference(context.Background(), g, cols, rows); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run(fmt.Sprintf("%s/%d", active.name, n), func(b *testing.B) {
			for b.Loop() {
				if _, _, err := solve(context.Background(), g, active, defaultWorkers(), cols, rows); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
