package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
)

type preparedCPP struct {
	job     job
	source  string
	depfile string
	stderr  []byte
}

type gccProbe struct {
	compiler string
	env      string
	gcc      bool
}

var gccProbes sync.Map

func isGCC(ctx context.Context, j job) bool {
	// A mutable wrapper can change compilers without changing its own file.
	resolved, err := filepath.EvalSymlinks(j.Compiler)
	immutable := err == nil && within("/nix/store", resolved)
	var probe gccProbe
	if immutable {
		probe.compiler, probe.env = j.Compiler, strings.Join(j.Env, "\x00")
		if entry, ok := gccProbes.Load(resolved); ok {
			cached := entry.(gccProbe)
			if cached.compiler == probe.compiler && cached.env == probe.env {
				return cached.gcc
			}
		}
	}

	version := exec.CommandContext(ctx, j.Compiler, "--version")
	version.Env = append(slices.Clone(j.Env), "LC_ALL=C")
	data, err := version.Output()
	if err != nil {
		return false
	}
	probe.gcc = strings.Contains(string(data), "Free Software Foundation")
	if immutable {
		gccProbes.Store(resolved, probe)
	}
	return probe.gcc
}

func preprocess(ctx context.Context, j job) (preparedCPP, error) {
	var p preparedCPP
	args := j.options
	if args.cppBlock != "" {
		return p, fmt.Errorf("unsupported preprocessing option %s", args.cppBlock)
	}
	var extension string
	switch filepath.Ext(args.source) {
	case ".c":
		extension = ".i"
	case ".cc", ".cpp", ".cxx", ".C", ".c++", ".CPP":
		extension = ".ii"
	default:
		return p, fmt.Errorf("unsupported preprocessing input %s", args.source)
	}

	if !isGCC(ctx, j) {
		return p, errors.New("directives-only preprocessing requires GCC")
	}
	dir, err := os.MkdirTemp(j.Dir, ".cc-serv-cpp-*")
	if err != nil {
		return p, err
	}
	p.source = filepath.Join(dir, "source"+extension)

	// Preprocessing may only write its temporary source and dependency file.
	command := []string{"--unshare-all", "--die-with-parent", "--ro-bind", "/", "/", "--dev", "/dev",
		"--proc", "/proc", "--bind", dir, dir, "--chdir", j.Dir, "--", j.Compiler, "-E", "-fdirectives-only"}
	command = append(command, args.cppFlags...)
	// Plain -E skips PCHs that the original compile could load.
	command = append(command, "-fpch-preprocess", args.source, "-o", p.source)
	if j.depfile != "" {
		p.depfile = filepath.Join(dir, "source.d")
		command = append(command, args.depFlags...)
		command = append(command, "-MF", p.depfile)
	}
	cmd := exec.CommandContext(ctx, "bwrap", command...)
	cmd.Env = j.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	out, err := runCompiler(ctx, cmd)
	if err != nil || out.Code != 0 {
		os.RemoveAll(dir)
		if err != nil {
			return p, fmt.Errorf("preprocess %s: %w%s", args.source, err, out.Stderr)
		}
		return p, fmt.Errorf("preprocess %s: %s", args.source, out.Stderr)
	}

	if err := rejectPCH(p.source); err != nil {
		os.RemoveAll(dir)
		return p, err
	}
	p.stderr = out.Stderr
	p.job = j
	p.job.options = nil
	p.job.Outputs = []string{absPath(j.Dir, args.object)}
	p.job.Args = append([]string{"-c", "-fpreprocessed", "-fdirectives-only"}, args.cppFlags...)
	p.job.Args = append(p.job.Args, p.source, "-o", args.object)
	return p, nil
}

func rejectPCH(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	r := bufio.NewReader(file)
	for start := true; ; {
		line, err := r.ReadSlice('\n')
		if start && bytes.HasPrefix(line, []byte("#pragma GCC pch_preprocess ")) {
			return errors.New("preprocessing used a precompiled header")
		}
		switch err {
		case nil:
			start = true
		case bufio.ErrBufferFull:
			start = false
		case io.EOF:
			return nil
		default:
			return err
		}
	}
}
