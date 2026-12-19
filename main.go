package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

const defaultCacheSize = 4 << 30
const requestHeaderTimeout = 10 * time.Second
const maxHeaderBytes = 64 << 10

func (j job) timing(role, phase string, start time.Time, err error) {
	outcome := "ok"
	switch {
	case errors.Is(err, errScanBudget):
		outcome = "budget"
	case errors.Is(err, errPreprocess):
		outcome = "preprocess"
	case err != nil:
		outcome = "error"
	}

	slog.Info("cc-serv timing", "role", role, "phase", phase, "output", j.Outputs[0],
		"elapsed_us", time.Since(start).Microseconds(), "outcome", outcome)
}

type stringsFlag []string

func (s *stringsFlag) String() string { return strings.Join(*s, ",") }
func (s *stringsFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	code, err := run(ctx, os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "cc-serv:", err)
		code = 1
	}
	os.Exit(code)
}

func run(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 {
		return 1, errors.New("usage: cc-serv daemon|worker|<compiler> [arguments]")
	}

	switch args[0] {
	case "daemon":
		fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
		socket := fs.String("socket", socketPath(), "launcher socket")
		wakeHook := fs.String("wake-hook", "", "executable to run with an unreachable worker's URL")
		var workers, roots stringsFlag
		fs.Var(&workers, "worker", "worker URL (repeatable; random starting worker)")
		fs.Var(&roots, "root", "additional snapshot directory (repeatable)")
		if err := fs.Parse(args[1:]); err != nil {
			return 1, err
		}
		if len(workers) == 0 {
			for _, url := range strings.Split(os.Getenv("CC_SERV_WORKERS"), ",") {
				if url = strings.TrimSpace(url); url != "" {
					workers = append(workers, url)
				}
			}
		}
		return 0, runDaemon(ctx, *socket, workers, roots, *wakeHook)

	case "worker":
		fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
		addr := fs.String("listen", "127.0.0.1:8484", "HTTP listen address")
		jobs := fs.Int("jobs", runtime.NumCPU(), "compile slots")
		cacheRoot, err := os.UserCacheDir()
		if err != nil {
			return 1, err
		}
		cacheDir := fs.String("cache", filepath.Join(cacheRoot, "cc-serv"), "file cache directory (one worker per directory)")
		cacheSize := fs.Int64("cache-size", defaultCacheSize, "file cache limit in bytes (0 disables storage)")
		if err := fs.Parse(args[1:]); err != nil {
			return 1, err
		}
		if *jobs <= 0 {
			return 1, errors.New("at least one compile slot is required")
		}
		cache, err := newCache(*cacheDir, *cacheSize)
		if err != nil {
			return 1, err
		}
		defer cache.close()
		return 0, runServer(ctx, *addr, *jobs, cache)

	default:
		return launch(ctx, args)
	}
}

func envDefault(key, fallback string) string {
	if s := os.Getenv(key); s != "" {
		return s
	}
	return fallback
}

func socketPath() string {
	dir := envDefault("XDG_RUNTIME_DIR", fmt.Sprintf("/run/user/%d", os.Getuid()))
	return envDefault("CC_SERV_SOCKET", filepath.Join(dir, "cc-serv.sock"))
}

func serveHTTP(ctx context.Context, ln net.Listener, srv *http.Server) error {
	srv.ReadHeaderTimeout = requestHeaderTimeout
	srv.MaxHeaderBytes = maxHeaderBytes
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(ctx, func() { srv.Close() })()

	// Closed connections have finished their handlers, including temp cleanup.
	var connections sync.WaitGroup
	srv.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			connections.Add(1)
		case http.StateClosed, http.StateHijacked:
			connections.Done()
		}
	}
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	err := srv.Serve(ln)
	cancel()
	connections.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
