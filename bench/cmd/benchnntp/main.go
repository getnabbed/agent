// Command benchnntp serves every bench release under a directory over
// NNTP, for the agent and the programs it is compared with. See
// bench/README.md.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/getnabbed/agent/bench/gen"
	"github.com/getnabbed/agent/bench/nntpd"
)

func main() {
	var (
		cfg     nntpd.Config
		addr    string
		tlsAddr string
		certOut string
		meta    string
		stats   time.Duration
	)

	flag.StringVar(&cfg.Dir, "dir", "", "directory holding the releases")
	flag.StringVar(&addr, "addr", "127.0.0.1:1190", "plain NNTP listen address")
	flag.StringVar(&tlsAddr, "tls-addr", "", "NNTP over TLS listen address, with a self-signed certificate; empty for none")
	flag.StringVar(&certOut, "tls-cert-out", "", "write the self-signed certificate (PEM) here so clients can trust it")
	flag.StringVar(&cfg.User, "user", "bench", "user name clients must give; empty accepts anyone")
	flag.StringVar(&cfg.Pass, "pass", "bench", "password clients must give")
	flag.IntVar(&cfg.MaxConns, "max-conns", 50, "connections allowed at once; 0 for no limit")
	flag.DurationVar(&cfg.RTT, "rtt", 0, "delay each reply by this long after its command arrived, imitating a distant server")
	flag.Var(&rateFlag{&cfg.Rate}, "rate", "cap what is sent, over all connections together, at this many bytes per second, such as 117.5MB for a gigabit link; 0 for no cap")
	flag.StringVar(&meta, "meta-addr", "", "serve each release's NZB and checksums over HTTP here, for a client on another machine (benchpi fetch); empty for none")
	flag.DurationVar(&stats, "stats", 0, "log counters this often while they change; 0 for never")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg.Log = log

	if cfg.Dir == "" {
		log.Error("-dir is required")
		os.Exit(2)
	}

	srv, err := nntpd.New(cfg)
	if err != nil {
		log.Error("cannot start", "err", err)
		os.Exit(1)
	}

	errs := make(chan error, 3)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Error("listen", "addr", addr, "err", err)
		os.Exit(1)
	}

	go func() { errs <- srv.Serve(ln) }()

	log.Info("serving nntp", "addr", nntpd.DescribeAddr(ln), "articles", srv.Articles(), "max_conns", cfg.MaxConns, "rtt", cfg.RTT, "rate", cfg.Rate)

	if tlsAddr != "" {
		tcfg, pemBytes, err := nntpd.SelfSigned()
		if err != nil {
			log.Error("tls setup", "err", err)
			os.Exit(1)
		}

		if certOut != "" {
			if err := os.WriteFile(certOut, pemBytes, 0o644); err != nil {
				log.Error("write certificate", "err", err)
				os.Exit(1)
			}
		}

		tln, err := tls.Listen("tcp", tlsAddr, tcfg)
		if err != nil {
			log.Error("listen", "addr", tlsAddr, "err", err)
			os.Exit(1)
		}

		go func() { errs <- srv.Serve(tln) }()

		log.Info("serving nntp over tls", "addr", nntpd.DescribeAddr(tln))
	}

	if meta != "" {
		mln, err := net.Listen("tcp", meta)
		if err != nil {
			log.Error("listen", "addr", meta, "err", err)
			os.Exit(1)
		}

		hs := &http.Server{Handler: nntpd.MetaHandler(cfg.Dir), ReadHeaderTimeout: 10 * time.Second}
		go func() { errs <- hs.Serve(mln) }()

		log.Info("serving release descriptions over http", "addr", nntpd.DescribeAddr(mln))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if stats > 0 {
		go logStats(ctx, srv, stats, log)
	}

	select {
	case <-ctx.Done():
	case err := <-errs:
		if err != nil {
			log.Error("serve", "err", err)
		}
	}

	_ = srv.Close()

	st := srv.Stats()
	log.Info("stopped", "conns", st.Conns, "commands", st.Commands, "articles", st.Articles, "missing", st.Missing, "bytes", st.Bytes)
}

func logStats(ctx context.Context, srv *nntpd.Server, every time.Duration, log *slog.Logger) {
	t := time.NewTicker(every)
	defer t.Stop()

	var last nntpd.Stats

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			st := srv.Stats()
			if st != last {
				log.Info("stats", "conns", st.Conns, "commands", st.Commands, "articles", st.Articles, "missing", st.Missing, "bytes", st.Bytes)
			}

			last = st
		}
	}
}

// rateFlag parses -rate: bytes per second as a number or a size such as
// 117.5MB.
type rateFlag struct{ v *int64 }

func (f *rateFlag) String() string {
	if f.v == nil {
		return "0"
	}

	return strconv.FormatInt(*f.v, 10)
}

func (f *rateFlag) Set(s string) error {
	if s == "0" || s == "" {
		*f.v = 0
		return nil
	}

	v, err := gen.ParseSize(s)
	if err != nil {
		return err
	}

	*f.v = v

	return nil
}
