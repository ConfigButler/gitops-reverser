// SPDX-License-Identifier: Apache-2.0

// depgraph-explorer draws the dependency graph of a GitOps repository as an interactive page: what
// each file feeds, which builds and deployers read it, and what gets applied, laid out in layers.
// It steps through the repository's recent commits and shows what each one changed, what that
// reaches, and where the walk settles because a re-render came out the same. It reads the
// repository and writes nothing to it.
//
// Usage:
//
//	depgraph-explorer [flags] [dir]
//
//	dir                    a directory inside the repository (default ".")
//	--commits N            how many commits to step through (default 20)
//	--ref REV              whose history: a branch, tag or hash (default HEAD)
//	--worktree             draw the files on disk instead, with no history
//	--self-url URL         a Git URL that addresses this repository, repeatable (default: the
//	                       URLs of its remotes); a Flux or Argo CD source with another URL
//	                       is external
//	--target NAME=PATH     a GitTarget reading the folder PATH, repeatable
//	--listen ADDR          where to serve the page (default 127.0.0.1:8484)
//	--out FILE             write the page to FILE and exit instead of serving it
//
// From a checkout of this repository: go run ./cmd/depgraph-explorer ~/src/my-gitops-repo
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	gogit "github.com/go-git/go-git/v6"

	"github.com/ConfigButler/gitops-reverser/internal/depgraph"
	"github.com/ConfigButler/gitops-reverser/internal/depgraph/explorer"
)

const (
	defaultCommits  = 20
	headerTimeout   = 10 * time.Second
	shutdownTimeout = 5 * time.Second
)

func main() {
	if err := runUntilSignal(); err != nil {
		fmt.Fprintln(os.Stderr, "depgraph-explorer:", err)
		os.Exit(1)
	}
}

func runUntilSignal() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, os.Args[1:], os.Stdout)
}

// listFlag is a flag that may be given more than once.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

type config struct {
	dir, ref, listen, out string
	commits               int
	worktree              bool
	selfURLs, targets     listFlag
}

func parse(args []string, stderr io.Writer) (config, error) {
	var c config
	fs := flag.NewFlagSet("depgraph-explorer", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.IntVar(&c.commits, "commits", defaultCommits, "how many commits to step through")
	fs.StringVar(&c.ref, "ref", "", "whose history: a branch, tag or hash (default HEAD)")
	fs.BoolVar(&c.worktree, "worktree", false, "draw the files on disk instead, with no history")
	fs.Var(&c.selfURLs, "self-url", "a Git URL that addresses this repository (repeatable)")
	fs.Var(&c.targets, "target", "NAME=PATH: a GitTarget reading the folder PATH (repeatable)")
	fs.StringVar(&c.listen, "listen", "127.0.0.1:8484", "where to serve the page")
	fs.StringVar(&c.out, "out", "", "write the page to this file and exit")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	switch fs.NArg() {
	case 0:
		c.dir = "."
	case 1:
		c.dir = fs.Arg(0)
	default:
		return c, errors.New("give one directory")
	}
	if c.commits < 0 {
		return c, errors.New("--commits must not be negative")
	}
	return c, nil
}

func (c config) graphOptions() (depgraph.Options, error) {
	var opts depgraph.Options
	if len(c.selfURLs) > 0 {
		opts.SelfURLs = c.selfURLs
	}
	for _, t := range c.targets {
		name, p, ok := strings.Cut(t, "=")
		if !ok || name == "" || p == "" {
			return opts, fmt.Errorf("--target %q: want NAME=PATH", t)
		}
		opts.Targets = append(opts.Targets, depgraph.Target{Name: name, Path: strings.Trim(p, "/")})
	}
	return opts, nil
}

// build draws the history of the repository at c.dir, or its files on disk with --worktree or
// when c.dir is in no repository.
func build(c config, log io.Writer) (explorer.Data, error) {
	opts, err := c.graphOptions()
	if err != nil {
		return explorer.Data{}, err
	}
	if !c.worktree {
		data, err := explorer.FromGit(c.dir, explorer.GitOptions{Ref: c.ref, Commits: c.commits, Graph: opts})
		if !errors.Is(err, gogit.ErrRepositoryNotExists) {
			return data, err
		}
		fmt.Fprintf(log, "%s is in no Git repository: drawing the files on disk\n", c.dir)
	}
	if opts.SelfURLs == nil {
		opts.SelfURLs = []string{}
	}
	return explorer.FromDir(c.dir, opts)
}

func run(ctx context.Context, args []string, log io.Writer) error {
	c, err := parse(args, log)
	if err != nil {
		return err
	}
	start := time.Now()
	data, err := build(c, log)
	if err != nil {
		return err
	}
	page, err := explorer.Page(data)
	if err != nil {
		return err
	}
	revisions := 0
	for _, g := range data.Graphs {
		revisions += len(g.States)
	}
	fmt.Fprintf(
		log,
		"drew %d revisions of %s in %s\n",
		revisions,
		data.Source,
		time.Since(start).Round(time.Millisecond),
	)
	if c.out != "" {
		err := os.WriteFile(c.out, page, 0o600) //nolint:gosec // the path is the user's own --out
		if err != nil {
			return err
		}
		fmt.Fprintf(log, "wrote %s\n", c.out)
		return nil
	}
	return serve(ctx, c.listen, page, log)
}

// handler answers GET / with the page, and anything else with 404.
func handler(page []byte) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page) //nolint:gosec // the page is ours; every value in its data is escaped where it is shown
	})
	return mux
}

// serve answers requests with the page until ctx ends.
func serve(ctx context.Context, addr string, page []byte, log io.Writer) error {
	srv := &http.Server{Addr: addr, Handler: handler(page), ReadHeaderTimeout: headerTimeout}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	fmt.Fprintf(log, "open http://%s/ (Ctrl+C to stop)\n", addr)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}
