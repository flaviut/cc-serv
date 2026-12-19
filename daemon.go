package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

const busyRetryMinMS = 50
const busyRetryMaxMS = 100

type daemon struct {
	workers []*remoteWorker
	roots   []string
	scanner inputScanner
	hashes  fileHashes
	local   chan struct{}
}

func runDaemon(ctx context.Context, socket string, workers, roots []string, wakeHook string) error {
	var wake func(string)
	if wakeHook != "" {
		wake = func(url string) { runWakeHook(ctx, wakeHook, url) }
	}

	remotes := make([]*remoteWorker, 0, len(workers))
	for _, server := range workers {
		if err := checkURL(server); err != nil {
			return err
		}
		remotes = append(remotes, &remoteWorker{url: server, wake: wake})
	}
	for i, root := range roots {
		abs, err := filepath.Abs(root)
		if err != nil {
			return err
		}
		roots[i] = abs
	}
	jobs := runtime.NumCPU()
	d := &daemon{workers: remotes, roots: roots, local: make(chan struct{}, jobs),
		scanner: inputScanner{slots: make(chan struct{}, jobs)}}
	ln, closeSocket, err := listenUnix(socket)
	if err != nil {
		return fmt.Errorf("listen on launcher socket: %w", err)
	}
	defer closeSocket()
	srv := &http.Server{Handler: http.HandlerFunc(d.handle)}
	return serveHTTP(ctx, ln, srv)
}

func runWakeHook(ctx context.Context, hook, url string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, hook, url)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		slog.Warn("worker wake hook failed", "worker", url, "error", err)
	}
}

func (d *daemon) distribute(ctx context.Context, j job, body *snapshot) (result, error) {
	start := 0
	if len(d.workers) > 1 {
		start = rand.IntN(len(d.workers))
	}

	busy := false
	unavailable := errUnavailable
	for i := range d.workers {
		if err := ctx.Err(); err != nil {
			return result{}, err
		}
		server := d.workers[(start+i)%len(d.workers)]
		out, err := server.sendJob(ctx, j, body)
		switch {
		case errors.Is(err, errBusy):
			busy = true
		case errors.Is(err, errUnavailable):
			unavailable = err
		default:
			return out, err
		}
	}
	if busy {
		return result{}, errBusy
	}
	return result{}, unavailable
}

func (d *daemon) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || r.URL.Path != "/compile" {
		http.NotFound(w, r)
		return
	}
	var inv invocation
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJob)).Decode(&inv); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	out, err := d.compile(r.Context(), inv)
	out.Files = nil
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(packResult(out, err))
}

func (d *daemon) compile(ctx context.Context, inv invocation) (result, error) {
	if out, err := d.dispatch(ctx, inv); err == nil {
		return out, nil
	}

	// A native compile also handles inputs the remote scanner cannot stage.
	release := d.takeLocal(ctx, waitLocal)
	if release == nil {
		return result{}, ctx.Err()
	}
	defer release()
	return compileLocal(ctx, inv)
}

type localMode uint8

const (
	waitLocal localMode = iota
	ifLocalFree
)

func (d *daemon) takeLocal(ctx context.Context, mode localMode) func() {
	release := func() { <-d.local }
	if mode == ifLocalFree {
		select {
		case d.local <- struct{}{}:
			return release
		default:
			return nil
		}
	}
	select {
	case d.local <- struct{}{}:
		return release
	case <-ctx.Done():
		return nil
	}
}

// dispatch picks a free local slot or a worker, retrying while all workers
// are busy.
func (d *daemon) dispatch(ctx context.Context, inv invocation) (result, error) {
	if len(d.workers) == 0 {
		return result{}, errUnavailable
	}

	// Give each host equal first-choice odds without waiting on a local slot.
	if rand.IntN(len(d.workers)+1) == 0 {
		if out, ran, err := d.tryLocal(ctx, inv); ran {
			return out, err
		}
	}

	remote := inv
	remote.Env = compilerEnv(inv.Env)
	j, err := planJob(ctx, remote, d.roots)
	if err != nil {
		return result{}, err
	}

	start := time.Now()
	entries, err := scanSnapshot(ctx, j, &d.scanner, &d.hashes)
	j.timing("daemon", "scan", start, err)
	if errors.Is(err, errScanBudget) {
		fmt.Fprintln(os.Stderr, "cc-serv includes:", err)
	}

	remoteJob := j
	var p preparedCPP
	if errors.Is(err, errPreprocess) {
		start = time.Now()
		p, err = d.prepLocal(ctx, j)
		j.timing("daemon", "preprocess", start, err)
		if err != nil {
			return result{}, err
		}
		defer os.RemoveAll(filepath.Dir(p.source))
		remoteJob = p.job
		entries, err = snapshotEntries(ctx, remoteJob, []string{p.source}, nil)
	}
	if err != nil {
		return result{}, err
	}
	start = time.Now()
	body, err := newSnapshot(entries)
	j.timing("daemon", "manifest", start, err)
	if err != nil {
		return result{}, err
	}

	for {
		out, err := d.distribute(ctx, remoteJob, body)
		if errors.Is(err, errBusy) {
			if out, ran, err := d.tryLocal(ctx, inv); ran {
				return out, err
			}
			delay := busyRetryMinMS + rand.IntN(busyRetryMaxMS-busyRetryMinMS+1)
			select {
			case <-ctx.Done():
				return result{}, ctx.Err()
			case <-time.After(time.Duration(delay) * time.Millisecond):
			}
			continue
		}
		if err != nil || out.Code != 0 {
			return out, err
		}
		if p.source != "" && out.Files != nil {
			out.Stderr = append(p.stderr, out.Stderr...)
			if p.depfile != "" {
				deps, err := os.ReadFile(p.depfile)
				if err != nil {
					return out, err
				}
				out.Files[j.depfile] = deps
			}
		}
		return out, saveOutputs(j, out)
	}
}

func (d *daemon) tryLocal(ctx context.Context, inv invocation) (result, bool, error) {
	release := d.takeLocal(ctx, ifLocalFree)
	if release == nil {
		return result{}, false, nil
	}
	defer release()
	out, err := compileLocal(ctx, inv)
	return out, true, err
}

func (d *daemon) prepLocal(ctx context.Context, j job) (preparedCPP, error) {
	release := d.takeLocal(ctx, waitLocal)
	if release == nil {
		return preparedCPP{}, ctx.Err()
	}
	defer release()
	return preprocess(ctx, j)
}

func compileLocal(ctx context.Context, inv invocation) (result, error) {
	if !filepath.IsAbs(inv.Dir) || len(inv.Args) == 0 || !filepath.IsAbs(inv.Args[0]) {
		return result{}, errors.New("invalid compiler invocation")
	}
	cmd := exec.CommandContext(ctx, inv.Args[0], inv.Args[1:]...)
	cmd.Dir, cmd.Env = inv.Dir, inv.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	return runCompiler(ctx, cmd)
}

func compilerEnv(entries []string) []string {
	var env []string
	for _, entry := range entries {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "PATH", "HOME", "LANG", "LC_ALL", "LC_CTYPE", "CPATH", "C_INCLUDE_PATH", "CPLUS_INCLUDE_PATH", "OBJC_INCLUDE_PATH", "SOURCE_DATE_EPOCH", "GCC_EXEC_PREFIX", "COMPILER_PATH", "SDKROOT", "NIX_CFLAGS_COMPILE", "NIX_CFLAGS_COMPILE_BEFORE", "NIX_ENFORCE_PURITY", "NIX_HARDENING_ENABLE":
			env = append(env, entry)
		default:
			if strings.HasPrefix(key, "NIX_CC_WRAPPER_TARGET_") {
				env = append(env, entry)
			}
		}
	}
	return env
}

func saveOutputs(j job, out result) error {
	for path, data := range out.Files {
		if !slices.Contains(j.Outputs, path) {
			return fmt.Errorf("unexpected compiler output %q", path)
		}
		tmp, err := os.CreateTemp(filepath.Dir(path), ".cc-serv-*")
		if err != nil {
			return err
		}
		name := tmp.Name()
		_, writeErr := tmp.Write(data)
		modeErr := tmp.Chmod(0644)
		closeErr := tmp.Close()
		if err := errors.Join(writeErr, modeErr, closeErr); err != nil {
			os.Remove(name)
			return err
		}
		if err := os.Rename(name, path); err != nil {
			os.Remove(name)
			return err
		}
	}
	if out.Code == 0 {
		for _, path := range j.Outputs {
			if _, ok := out.Files[path]; !ok {
				return fmt.Errorf("compiler did not produce %s", path)
			}
		}
	}
	return nil
}
