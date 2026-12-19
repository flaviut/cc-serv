package main

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const maxCompilerOutput = 128 << 20
const maxSnapshotLinks = 40

type compiler struct {
	cache *contentCache
	bwrap string
}

func (c *compiler) compileJob(ctx context.Context, j job, body io.Reader, request fileRequest, slots chan struct{}) (result, error) {
	id, err := compilerID(ctx, j.Compiler, j.Env)
	if err != nil {
		return result{}, err
	}
	if id != j.Toolchain {
		return result{}, errToolchain
	}
	dir, err := os.MkdirTemp("", "cc-serv-*")
	if err != nil {
		return result{}, err
	}
	defer os.RemoveAll(dir)
	if !filepath.IsAbs(dir) {
		cwd, err := os.Getwd()
		if err != nil {
			return result{}, err
		}
		// Do not clean away a ".." after a symlink.
		dir = cwd + "/" + dir
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return result{}, err
	}
	start := time.Now()
	unpacked, err := c.cache.unpackSnapshot(ctx, dir, j, body, request)
	j.timing("worker", "unpack", start, err)
	if err != nil {
		return result{}, fmt.Errorf("unpack snapshot: %w", err)
	}
	defer c.cache.unpin(unpacked.pinned)

	// Keep absolute source paths intact for diagnostics, __FILE__, and depfiles.
	args := []string{"--unshare-all", "--die-with-parent", "--new-session", "--tmpfs", "/"}
	for _, root := range systemRoots {
		if _, err := os.Stat(root); err == nil {
			args = append(args, "--ro-bind", root, root)
		}
	}
	args = append(args, "--dev", "/dev", "--proc", "/proc", "--dir", "/tmp")
	for _, root := range j.Roots {
		path, err := resolveSnapshot(dir, root)
		if err != nil {
			return result{}, fmt.Errorf("invalid snapshot root %s: %w", root, err)
		}
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() {
			return result{}, fmt.Errorf("snapshot root is not a directory: %s", root)
		}
		args = append(args, "--bind", path, root)
	}
	for _, bind := range unpacked.binds {
		args = append(args, "--ro-bind", bind.src, bind.dst)
	}
	args = append(args, "--chdir", j.Dir, "--", j.Compiler)
	args = append(args, j.Args...)
	cmd := exec.CommandContext(ctx, c.bwrap, args...)
	cmd.Env = append(append([]string{}, j.Env...), "TMPDIR=/tmp")
	start = time.Now()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		j.timing("worker", "slot_wait", start, ctx.Err())
		return result{}, ctx.Err()
	}

	j.timing("worker", "slot_wait", start, nil)
	out, err := runCompiler(ctx, cmd)
	<-slots
	if err != nil {
		return out, err
	}

	out.Files = make(map[string][]byte)
	var total int64
	for _, output := range j.Outputs {
		resolved, err := resolveSnapshot(dir, output)
		if errors.Is(err, os.ErrNotExist) && out.Code != 0 {
			continue
		}
		if err != nil {
			return result{}, fmt.Errorf("read compiler output: %w", err)
		}
		info, err := os.Lstat(resolved)
		if err != nil {
			return result{}, err
		}
		total += info.Size()
		if !info.Mode().IsRegular() || total > maxCompilerOutput {
			return result{}, errors.New("invalid compiler output or outputs exceed 128 MiB")
		}
		data, err := os.ReadFile(resolved)
		if err != nil {
			return result{}, err
		}
		out.Files[output] = data
	}
	return out, nil
}

// resolveSnapshot follows links inside dir, never against the host root.
func resolveSnapshot(dir, rest string) (string, error) {
	path := dir
	links := 0
	for rest != "" {
		part, tail, more := strings.Cut(rest, "/")
		rest = tail
		switch part {
		case "", ".":
			continue
		case "..":
			if path == dir {
				return "", errors.New("path escapes snapshot")
			}
			path = filepath.Dir(path)
			continue
		}

		next := filepath.Join(path, part)
		info, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if more && !info.IsDir() {
				return "", syscall.ENOTDIR
			}
			path = next
			continue
		}

		links++
		if links > maxSnapshotLinks {
			return "", syscall.ELOOP
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		if filepath.IsAbs(target) {
			path = dir
		}
		rest = target
		if more {
			rest += "/" + tail
		}
	}
	return path, nil
}

type worker struct {
	compiler *compiler
	pending  chan struct{}
	slots    chan struct{}
}

func (s *worker) handle(w http.ResponseWriter, r *http.Request) {
	if token := os.Getenv("CC_SERV_TOKEN"); token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != "POST" || r.URL.Path != "/compile" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("X-CC-Protocol") != protocolVersion {
		http.Error(w, "client protocol does not match worker", http.StatusBadRequest)
		return
	}
	select {
	case s.pending <- struct{}{}:
		defer func() { <-s.pending }()
	default:
		http.Error(w, "worker busy", http.StatusTooManyRequests)
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.EnableFullDuplex(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var size uint32
	if err := binary.Read(r.Body, binary.BigEndian, &size); err != nil {
		http.Error(w, "invalid compile job", http.StatusBadRequest)
		return
	}
	if size > maxJob {
		http.Error(w, "compile command exceeds 1 MiB", http.StatusBadRequest)
		return
	}
	meta := make([]byte, size)
	_, err := io.ReadFull(r.Body, meta)
	var j job
	if err != nil || json.Unmarshal(meta, &j) != nil || validateJob(j) != nil {
		http.Error(w, "invalid compile job", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	request := func(files []string) error {
		if err := enc.Encode(transferReply{Missing: files}); err != nil {
			return err
		}
		return controller.Flush()
	}
	out, err := s.compiler.compileJob(r.Context(), j, r.Body, request, s.slots)
	reply := packResult(out, err)
	enc.Encode(transferReply{Result: &reply})
}

func runServer(ctx context.Context, addr string, jobs int, cache *contentCache) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if (ip == nil || !ip.IsLoopback()) && os.Getenv("CC_SERV_TOKEN") == "" {
		return errors.New("non-loopback listeners require CC_SERV_TOKEN")
	}
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return errors.New("worker requires bubblewrap (bwrap)")
	}
	// Overlap staging and output transfer without starving local compilers.
	s := &worker{
		compiler: &compiler{cache: cache, bwrap: bwrap},
		pending:  make(chan struct{}, jobs+max(1, jobs/4)),
		slots:    make(chan struct{}, jobs),
	}
	srv := &http.Server{Handler: http.HandlerFunc(s.handle)}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return serveHTTP(ctx, ln, srv)
}
