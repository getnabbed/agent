// Command benchgen generates one bench release: a seeded payload packed
// into a RAR set with a PAR2 set as posters do, encoded into articles for
// benchnntp, with its NZB and the expected output. See bench/README.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"

	"github.com/getnabbed/agent/bench/gen"
)

func main() { os.Exit(run()) }

func run() int {
	var (
		o     gen.Options
		kind  string
		size  string
		vol   string
		slice string
	)

	flag.StringVar(&o.Out, "out", "", "directory to write the release under")
	flag.StringVar(&o.Name, "name", "", "release name; the release is written to OUT/NAME")
	flag.StringVar(&kind, "kind", "clean", "clean, repair or obfuscated")
	flag.StringVar(&size, "size", "1GiB", "payload size, such as 1GiB, 500MiB or a number of bytes")
	flag.Uint64Var(&o.Seed, "seed", 1, "seed for the payload, message-ids, names and withheld articles")
	flag.StringVar(&vol, "volume-size", "100MiB", "RAR volume size")
	flag.IntVar(&o.ArticleBytes, "article-bytes", 716800, "payload bytes per article before encoding")
	flag.IntVar(&o.LineLength, "line", 128, "yEnc line length")
	flag.IntVar(&o.RecoveryPercent, "recovery", 8, "PAR2 redundancy in percent")
	flag.Float64Var(&o.DropPercent, "drop", 2, "percent of RAR articles a repair release lacks")
	flag.BoolVar(&o.ObfuscatePAR2, "obfuscate-par2", false, "obfuscated kind: give the PAR2 files hex names with no extension too")
	flag.BoolVar(&o.EscapeLeadingDot, "escape-leading-dot", false, "escape a dot that starts a line as =n instead of NNTP dot-stuffing it")
	flag.BoolVar(&o.Plain, "plain", false, "post the payload as one file with a PAR2 set and no RAR set")
	flag.StringVar(&slice, "slice-bytes", "", "PAR2 block size; by default the article size, or the multiple of it the format's limit needs")
	flag.IntVar(&o.Method, "method", 0, "RAR compression method, 0 to 5; above 0 the payload is mixed data that packs to about half")
	flag.BoolVar(&o.RAR4, "rar4", false, "write the RAR 4 format (rar -ma4); needs -rar to name a rar older than 7")
	flag.StringVar(&o.Dictionary, "dict", "", "RAR dictionary size for rar -md, such as 32m; empty for rar's default")
	flag.BoolVar(&o.SparseExpected, "sparse-expected", false, "leave a hole of the right size in place of each file in expected/, which halves a release on disk; expected.sha256 still has the checksums")
	flag.BoolVar(&o.KeepWork, "keep-work", false, "keep the RAR and PAR2 files in OUT/NAME/work")
	flag.BoolVar(&o.Force, "force", false, "replace an existing release")
	flag.StringVar(&o.RAR, "rar", gen.Builtin, "what makes the RAR set: builtin (the rig's own store-mode RAR 5 writer), external (the rar program on the PATH) or the path of a rar program")
	flag.StringVar(&o.PAR2, "par2", "", "what makes the PAR2 set: builtin (the rig's own encoder), external (par2cmdline on the PATH) or the path of a par2 program; by default builtin, or external when -rar names a program")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	o.Log = log
	o.Kind = gen.Kind(kind)

	var err error
	if o.Size, err = gen.ParseSize(size); err != nil {
		log.Error("bad -size", "err", err)
		return 2
	}

	if o.VolumeBytes, err = gen.ParseSize(vol); err != nil {
		log.Error("bad -volume-size", "err", err)
		return 2
	}

	if slice != "" {
		if o.SliceBytes, err = gen.ParseSize(slice); err != nil {
			log.Error("bad -slice-bytes", "err", err)
			return 2
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	m, err := gen.Generate(ctx, o)
	if err != nil {
		log.Error("generate failed", "err", err)
		return 1
	}

	fmt.Printf("%s: %d files, %d articles (%d withheld), nzb %s\n",
		m.Name, len(m.Posted.Files), m.Posted.Articles, m.Posted.Dropped, m.Posted.NZB)

	return 0
}
