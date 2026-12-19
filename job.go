package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
)

var toolchains sync.Map

func planJob(ctx context.Context, inv invocation, extra []string) (job, error) {
	if !filepath.IsAbs(inv.Dir) || len(inv.Args) < 2 {
		return job{}, errors.New("invalid compiler invocation")
	}
	compiler := inv.Args[0]
	if !filepath.IsAbs(compiler) {
		return job{}, errors.New("compiler path must be absolute")
	}
	opts, err := parseOptions(inv.Args[1:])
	if err != nil {
		return job{}, err
	}
	j := job{Dir: filepath.Clean(inv.Dir), Compiler: compiler, Args: inv.Args[1:], Env: inv.Env, options: opts}
	j.Roots = append(j.Roots, extra...)
	build, source := cmakeRoots(j.Dir)
	j.Roots = append(j.Roots, build)
	if source != "" {
		j.Roots = append(j.Roots, source)
	}

	j.Roots = append(j.Roots, inputRoot(j.Dir, opts.source))
	for _, path := range opts.roots {
		j.Roots = append(j.Roots, inputRoot(j.Dir, path))
	}
	object := absPath(j.Dir, opts.object)
	j.Outputs = append(j.Outputs, object)
	if opts.deps {
		j.depfile = strings.TrimSuffix(object, filepath.Ext(object)) + ".d"
		if opts.depfile != "" {
			j.depfile = absPath(j.Dir, opts.depfile)
		}
		j.Outputs = append(j.Outputs, j.depfile)
	}
	for _, entry := range j.Env {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "CPATH", "C_INCLUDE_PATH", "CPLUS_INCLUDE_PATH", "OBJC_INCLUDE_PATH":
			for _, dir := range filepath.SplitList(value) {
				j.Roots = append(j.Roots, inputRoot(j.Dir, dir))
			}
		}
	}
	j.Roots = compactRoots(j.Roots)
	for _, path := range append([]string{j.Dir}, j.Outputs...) {
		if !covered(j.Roots, path) {
			return job{}, fmt.Errorf("path outside snapshot: %s (add daemon -root)", path)
		}
	}
	id, err := compilerID(ctx, j.Compiler, j.Env)
	j.Toolchain = id
	return j, err
}

type compileOptions struct {
	source, object, depfile, language string
	roots, forced, pchs, defines      []string
	scanFlags, cppFlags, depFlags     []string
	pchFlags                          []string // Flags forwarded to the Clang PCH probe.
	cppBlock                          string   // Option allowed for scanning but not for preprocessing.
	deps                              bool
}

type optionForm uint8

const (
	noValue optionForm = iota
	separateValue
	joinedValue
	equalsValue
)

func parseOptions(args []string) (*compileOptions, error) {
	p := &compileOptions{}
	var compile, depTarget bool
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if err := checkJobArg(arg); err != nil {
			return nil, err
		}
		switch {
		case prefixed(arg, "-MJ", "-Wp,", "-fpreprocessed", "-fdirectives-only", "-fplugin",
			"-fpch", "-finput-charset", "-fworking-directory", "-fms-"):
			return nil, fmt.Errorf("unsupported compiler option %s", arg)
		case arg == "-c":
			compile = true
			continue
		case arg == "-MD", arg == "-MMD", arg == "-MP":
			p.deps = p.deps || arg != "-MP"
			p.depFlags = append(p.depFlags, arg)
			continue
		case arg == "-Xclang":
			flag, value, next, err := parseXclang(args, i)
			if err != nil {
				return nil, err
			}
			i = next
			p.addXclang(flag, value)
			continue
		case !strings.HasPrefix(arg, "-"):
			if arg == "" || p.source != "" {
				return nil, fmt.Errorf("expected a single source: %s", arg)
			}
			p.source = arg
			continue
		}

		flag, value, form := valueOption(arg)
		if form == noValue {
			if err := p.addFlag(arg); err != nil {
				return nil, err
			}
			continue
		}
		if form == separateValue {
			i++
			if i == len(args) || args[i] == "" {
				return nil, fmt.Errorf("missing argument after %s", arg)
			}
			value = args[i]
			// The driver expands response files before it reads option operands.
			if strings.HasPrefix(value, "@") {
				return nil, errors.New("response files are not supported")
			}
			switch flag {
			case "-D", "-U", "-MT", "-MQ", "-x", "-Xassembler", "-target", "--target", "-arch":
				if err := checkJobArg(value); err != nil {
					return nil, err
				}
			}
		}
		if flag == "--sysroot" && value == "" {
			return nil, fmt.Errorf("missing argument after %s", arg)
		}

		switch flag {
		case "-o", "-MF":
			if value == "-" {
				return nil, errors.New("standard input/output compilation is not supported")
			}
			if flag == "-o" {
				p.object = value
			} else {
				p.depfile = value
			}
		case "-MT", "-MQ":
			depTarget = true
			p.depFlags = append(p.depFlags, flag, value)
		default:
			if err := p.addValue(arg, flag, value, form); err != nil {
				return nil, err
			}
		}
	}
	if !compile || p.source == "" || p.object == "" {
		return nil, errors.New("expected a single-file compile with -c and -o")
	}
	if p.deps && !depTarget {
		p.depFlags = append(p.depFlags, "-MQ", p.object)
	}
	return p, nil
}

func checkJobArg(arg string) error {
	switch {
	case strings.HasPrefix(arg, "@"):
		return errors.New("response files are not supported")
	case arg == "-march=native", arg == "-mcpu=native", arg == "-mtune=native":
		return errors.New("native CPU flags depend on the worker; select an explicit CPU target")
	case prefixed(arg, "-fmodule", "-fprebuilt-module", "-save-temps", "-gsplit-dwarf",
		"--coverage", "-fprofile", "-fstack-usage", "-ftime-trace", "-fdump-", "-fdiagnostics-file"):
		return fmt.Errorf("unsupported compiler option %s", arg)
	}
	return nil
}

func parseXclang(args []string, i int) (string, string, int, error) {
	if i+1 >= len(args) || args[i+1] == "" {
		return "", "", i, errors.New("missing argument after -Xclang")
	}
	flag := args[i+1]
	if strings.HasPrefix(flag, "@") {
		return "", "", i, errors.New("response files are not supported")
	}
	if flag != "-include-pch" && flag != "-include" {
		return "", "", i, fmt.Errorf("unsupported compiler option -Xclang %s", flag)
	}
	if i+3 >= len(args) || args[i+2] != "-Xclang" || args[i+3] == "" {
		return "", "", i, fmt.Errorf("missing argument after -Xclang %s", flag)
	}
	value := args[i+3]
	if strings.HasPrefix(value, "@") {
		return "", "", i, errors.New("response files are not supported")
	}
	if value == "-" {
		return "", "", i, errors.New("standard input/output compilation is not supported")
	}
	return flag, value, i + 3, nil
}

func (p *compileOptions) addXclang(flag, value string) {
	p.roots = append(p.roots, value)
	p.blockCPP("-Xclang")
	if flag == "-include-pch" {
		p.pchs = append(p.pchs, value)
		p.pchFlags = append(p.pchFlags, "-Xclang", "-include-pch", "-Xclang", value)
		return
	}
	p.forced = append(p.forced, value)
}

func valueOption(arg string) (string, string, optionForm) {
	flag, value, equal := strings.Cut(arg, "=")
	switch flag {
	case "--sysroot", "--target", "-resource-dir", "--gcc-toolchain", "--gcc-install-dir":
		if equal {
			return flag, value, equalsValue
		}
		return flag, "", separateValue
	}
	switch arg {
	case "-target", "-arch", "-Xassembler", "-include-pch":
		return arg, "", separateValue
	}
	for _, flag := range []string{"-include", "-imacros", "-isystem", "-idirafter", "-iquote", "-isysroot", "-iprefix", "-iwithprefixbefore", "-iwithprefix", "-I", "-D", "-U", "-B", "-MF", "-MT", "-MQ", "-o", "-x"} {
		if value, ok := strings.CutPrefix(arg, flag); ok {
			if value == "" {
				return flag, "", separateValue
			}
			return flag, value, joinedValue
		}
	}
	return "", "", noValue
}

func (p *compileOptions) addValue(arg, flag, value string, form optionForm) error {
	args := []string{flag, value}
	if form == equalsValue {
		args = []string{arg}
	}
	switch flag {
	case "-D":
		p.defines = append(p.defines, value)
		p.cppFlags = append(p.cppFlags, args...)
		p.pchFlags = append(p.pchFlags, args...)
		return nil
	case "-U":
		p.cppFlags = append(p.cppFlags, args...)
		p.pchFlags = append(p.pchFlags, args...)
		return nil
	case "-x":
		if p.source != "" {
			return fmt.Errorf("language option after source: %s", arg)
		}
		p.language = value
		p.blockCPP(arg)
		return nil
	case "-Xassembler":
		p.blockCPP(arg)
		return nil
	case "-include-pch":
		if value == "-" {
			return errors.New("standard input/output compilation is not supported")
		}
		p.roots = append(p.roots, value)
		p.pchs = append(p.pchs, value)
		p.pchFlags = append(p.pchFlags, args...)
		p.blockCPP(arg)
		return nil
	case "-I", "-B", "--sysroot", "-include", "-imacros", "-isystem", "-idirafter", "-iquote", "-isysroot":
		if value == "-" {
			return errors.New("standard input/output compilation is not supported")
		}
		p.roots = append(p.roots, value)
		if form == joinedValue && flag != "-I" && flag != "-B" {
			p.blockCPP(arg)
		} else {
			p.cppFlags = append(p.cppFlags, args...)
		}
		if flag == "-include" || flag == "-imacros" {
			p.forced = append(p.forced, value)
			return nil
		}
	case "-iprefix", "-iwithprefixbefore", "-iwithprefix", "-resource-dir", "--gcc-toolchain", "--gcc-install-dir":
		if value != "" {
			p.roots = append(p.roots, value)
		}
		p.blockCPP(arg)
	default:
		p.blockCPP(arg)
	}
	p.scanFlags = append(p.scanFlags, args...)
	p.pchFlags = append(p.pchFlags, args...)
	return nil
}

func (p *compileOptions) addFlag(arg string) error {
	switch {
	case arg == "-nostdinc", arg == "-nostdinc++", arg == "-ftrigraphs", arg == "-fno-trigraphs", arg == "-pthread",
		prefixed(arg, "-m", "-std="):
		p.scanFlags = append(p.scanFlags, arg)
		p.cppFlags = append(p.cppFlags, arg)
		p.pchFlags = append(p.pchFlags, arg)
	case arg == "-nobuiltininc", arg == "-nostdlibinc", arg == "-trigraphs", arg == "-pedantic", arg == "-pedantic-errors",
		prefixed(arg, "-stdlib="):
		p.scanFlags = append(p.scanFlags, arg)
		p.blockCPP(arg)
		if arg != "-pedantic" && arg != "-pedantic-errors" {
			p.pchFlags = append(p.pchFlags, arg)
		}
	case arg == "-pipe", prefixed(arg, "-ffile-prefix-map"):
		p.blockCPP(arg)
		if arg != "-pipe" {
			p.pchFlags = append(p.pchFlags, arg)
		}
	case prefixed(arg, "-W", "-O", "-g", "-f"):
		p.cppFlags = append(p.cppFlags, arg)
		if !strings.HasPrefix(arg, "-W") {
			p.pchFlags = append(p.pchFlags, arg)
		}
	default:
		return fmt.Errorf("unsupported compiler option %s", arg)
	}
	return nil
}

func (p *compileOptions) blockCPP(arg string) {
	if p.cppBlock == "" {
		p.cppBlock = arg
	}
}

func cmakeRoots(dir string) (string, string) {
	for parent := dir; ; parent = filepath.Dir(parent) {
		if source, ok := cmakeSource(filepath.Join(parent, "CMakeCache.txt")); ok {
			return parent, source
		}
		if filepath.Dir(parent) == parent {
			return dir, ""
		}
	}
}

const maxCMakeEntries = 1024

type cmakeEntry struct {
	stamp  syscall.Stat_t
	source string
	found  bool
}

var cmakeCache struct {
	sync.Mutex
	entries map[string]cmakeEntry
}

func cmakeSource(path string) (string, bool) {
	var stamp syscall.Stat_t
	if err := syscall.Stat(path, &stamp); err != nil {
		return "", false
	}
	stamp.Atim = syscall.Timespec{}
	cmakeCache.Lock()
	entry, ok := cmakeCache.entries[path]
	cmakeCache.Unlock()
	if ok && entry.stamp == stamp {
		return entry.source, entry.found
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	entry = cmakeEntry{stamp: stamp}
	for _, line := range strings.Split(string(data), "\n") {
		if source, ok := strings.CutPrefix(line, "CMAKE_HOME_DIRECTORY:INTERNAL="); ok {
			entry.source, entry.found = strings.Clone(source), true
			break
		}
	}
	cmakeCache.Lock()
	if cmakeCache.entries == nil || len(cmakeCache.entries) >= maxCMakeEntries {
		cmakeCache.entries = make(map[string]cmakeEntry)
	}
	cmakeCache.entries[path] = entry
	cmakeCache.Unlock()
	return entry.source, entry.found
}

func absPath(dir, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(dir, path)
}

func inputRoot(dir, path string) string {
	path = absPath(dir, path)
	st, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if !st.IsDir() {
		return filepath.Dir(path)
	}
	return path
}

var systemRoots = []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc", "/nix/store", "/run/current-system"}

func within(root, path string) bool {
	return path == root || strings.HasPrefix(path, root+"/")
}

func covered(roots []string, path string) bool {
	for _, root := range roots {
		if within(root, path) {
			return true
		}
	}
	return false
}

func compactRoots(roots []string) []string {
	for i, root := range roots {
		if root != "" {
			roots[i] = filepath.Clean(root)
		}
	}
	sort.Strings(roots)
	var out []string
	for _, root := range roots {
		if root == "" || covered(systemRoots, root) || covered(out, root) {
			continue
		}
		out = append(out, root)
	}
	return out
}

func validateJob(j job) error {
	if len(j.Roots) == 0 || len(j.Outputs) == 0 || len(j.Toolchain) != 64 || !filepath.IsAbs(j.Compiler) {
		return errors.New("incomplete job")
	}
	for _, root := range j.Roots {
		if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" || covered(systemRoots, root) || within(root, "/proc") || within(root, "/dev") || within(root, "/nix/store") || within(root, "/run") {
			return errors.New("invalid snapshot root")
		}
	}
	for _, path := range append([]string{j.Dir}, j.Outputs...) {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || !covered(j.Roots, path) {
			return errors.New("invalid job path")
		}
	}
	return nil
}

func compilerID(ctx context.Context, compiler string, env []string) (string, error) {
	resolved, err := filepath.EvalSymlinks(compiler)
	if err != nil {
		return "", err
	}
	// Only store paths are immutable, including the wrapper's dependencies.
	immutable := within("/nix/store", resolved)
	if immutable {
		if cached, ok := toolchains.Load(resolved); ok {
			return cached.(string), nil
		}
	}
	hash := sha256.New()
	for _, flag := range []string{"--version", "-dumpmachine"} {
		cmd := exec.CommandContext(ctx, compiler, flag)
		cmd.Env = env
		data, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("identify compiler %s: %w", compiler, err)
		}
		hash.Write(data)
	}
	id := hex.EncodeToString(hash.Sum(nil))
	if immutable {
		toolchains.Store(resolved, id)
	}
	return id, nil
}
