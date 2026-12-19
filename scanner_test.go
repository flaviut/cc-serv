package main

import (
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
	"testing"
	"time"
)

func scanJob(t *testing.T, args ...string) job {
	t.Helper()
	cc, err := exec.LookPath("gcc")
	if err != nil {
		t.Skip("GCC not installed")
	}
	return scanFixture(t, cc, t.TempDir(), append(args, "-c", "unit.c", "-o", "unit.o"))
}

func scanFixture(t testing.TB, cc, dir string, args []string) job {
	t.Helper()
	opts, err := parseOptions(args)
	if err != nil {
		t.Fatal(err)
	}
	return job{Compiler: cc, Dir: dir, Roots: []string{dir}, Args: args,
		Env: []string{"PATH=" + os.Getenv("PATH")}, options: opts}
}

func writeInput(t testing.TB, dir, name, contents string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func wantInputs(t *testing.T, s *inputScanner, j job, want ...string) {
	t.Helper()
	got, err := s.inputs(context.Background(), j)
	if err != nil {
		t.Fatal(err)
	}
	for i, path := range got {
		got[i], err = filepath.Rel(j.Dir, path)
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("inputs = %q, want %q", got, want)
	}
}

func TestIncludeSearch(t *testing.T) {
	j := scanJob(t, "-iquote", "quotes", "-Iearly", "-I", "late", "-include", "forced.h", "-imacros", "macros.h")
	j.Env = append(j.Env, "CPATH=env")
	files := map[string]string{
		"unit.c":          "#include \"quoted.h\"\n#include <layer.h>\n#include <env.h>\n#include DEFINED\n",
		"forced.h":        "#include \"forced-leaf.h\"\n",
		"forced-leaf.h":   "",
		"macros.h":        `#define DEFINED "from-macro.h"`,
		"from-macro.h":    "",
		"quotes/quoted.h": "",
		"early/quoted.h":  "",
		"early/layer.h":   "#include_next <layer.h>\n",
		"late/layer.h":    "#include \"leaf.h\"\n",
		"late/leaf.h":     "",
		"env/env.h":       "",
	}
	for path, body := range files {
		writeInput(t, j.Dir, path, body)
	}
	wantInputs(t, &inputScanner{}, j, "unit.c", "forced.h", "forced-leaf.h", "macros.h", "from-macro.h",
		"quotes/quoted.h", "early/layer.h", "late/layer.h", "late/leaf.h", "env/env.h")
}

func TestSharedScanner(t *testing.T) {
	j := scanJob(t, "-x", "c++", "-nostdinc")
	j.Env = append(j.Env, "CPATH=:unused", "C_INCLUDE_PATH=c-only", "CPLUS_INCLUDE_PATH=cxx-only")
	writeInput(t, j.Dir, "unit.c", "#include <here.h>\n#include <language.h>\n")
	for _, path := range []string{"here.h", "c-only/language.h", "cxx-only/language.h"} {
		writeInput(t, j.Dir, path, "")
	}
	s := &inputScanner{}
	for i := range 8 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			wantInputs(t, s, j, "unit.c", "here.h", "cxx-only/language.h")
		})
	}
}

func TestComputedIncludesAndProbes(t *testing.T) {
	j := scanJob(t, "-I.", `-DFIRST="defs.h"`)
	writeInput(t, j.Dir, "unit.c", `
#if 0
#define SELECTED "left.h"
#else
#define SELECTED "right.h"
#endif
#include SECOND
#include FIRST
#include SELECTED
#if __has_include(PROBE) && __has_include(<open).h>)
#endif
`)
	writeInput(t, j.Dir, "defs.h", `#define SECOND "second.h"
#define PROBE "only-probed.h"
`)
	writeInput(t, j.Dir, "only-probed.h", "#include \"not-opened.h\"\n")
	for _, name := range []string{"left.h", "right.h", "not-opened.h", "second.h", "open).h"} {
		writeInput(t, j.Dir, name, "")
	}
	wantInputs(t, &inputScanner{}, j, "unit.c", "defs.h", "left.h", "right.h", "second.h", "only-probed.h", "open).h")
}

type includeCase struct {
	name  string
	files map[string]string
	flags []string
	paths []string
	err   error
}

func (c includeCase) run(t *testing.T, compiler string) {
	t.Helper()
	args := append(slices.Clone(c.flags), "-c", "unit.c", "-o", "unit.o")
	j := scanFixture(t, compiler, t.TempDir(), args)
	for name, body := range c.files {
		writeInput(t, j.Dir, name, body)
	}
	compileFixture(t, j, j.Args...)

	scanner := &inputScanner{}
	if c.err == nil {
		wantInputs(t, scanner, j, slices.Clone(c.paths)...)
		return
	}
	paths, err := scanner.inputs(context.Background(), j)
	if !errors.Is(err, c.err) {
		t.Fatalf("inputs = %q, error = %v, want %v", paths, err, c.err)
	}
}

func compileFixture(t *testing.T, j job, args ...string) {
	t.Helper()
	cmd := exec.Command(j.Compiler, args...)
	cmd.Dir, cmd.Env = j.Dir, j.Env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %q: %v\n%s", j.Compiler, args, err, out)
	}
}

func TestMacroProbes(t *testing.T) {
	cases := []includeCase{
		{
			name: "quoted probe at expansion site",
			files: map[string]string{
				"unit.c": `#include "config/probe.h"
#if !OPTIONAL
#error opt.h should be found beside unit.c
#endif
`,
				"config/probe.h": `#define OPTIONAL __has_include("opt.h")` + "\n",
				"opt.h":          "",
			},
			err: errPreprocess,
		},
		{
			name:  "literal angle probe",
			flags: []string{"-I."},
			files: map[string]string{
				"unit.c": `#include "config/probe.h"
#if !OPTIONAL
#error opt.h should be found on the include path
#endif
`,
				"config/probe.h": "#define OPTIONAL __has_include(<opt.h>)\n",
				"opt.h":          "#include \"unopened.h\"\n",
				"unopened.h":     "",
			},
			paths: []string{"unit.c", "config/probe.h", "opt.h"},
		},
		{
			name: "pasted probe operator",
			files: map[string]string{
				"unit.c": `#define JOIN(a,b) a ## b
#if !JOIN(__has_,include)("opt.h")
#error pasted probe should find opt.h
#endif
`,
				"opt.h": "",
			},
			err: errPreprocess,
		},
		{
			name: "pasted macro name",
			files: map[string]string{
				"unit.c": `#define PRED() __has_include("opt.h")
#define JOIN(a,b) a %:%: b
#if !JOIN(PR,ED)()
#error pasted macro name should reach the probe
#endif
`,
				"opt.h": "",
			},
			err: errPreprocess,
		},
		{
			name: "paste chain with a multi-token argument",
			files: map[string]string{
				"unit.c": `#define FEATURE 0
#define MIX(a,b,c) a ## b ## c
#if !(MIX(__has_,include("opt.h") || FEAT,URE))
#error the left paste should form a probe
#endif
`,
				"opt.h": "",
			},
			err: errPreprocess,
		},
		{
			name: "pasted probe in an object macro",
			files: map[string]string{
				"unit.c": `#define OPTIONAL __has_ ## include("opt.h")
#if !OPTIONAL
#error object macro should form a probe
#endif
`,
				"opt.h": "",
			},
			err: errPreprocess,
		},
		{
			name: "defined inside an expanded call",
			files: map[string]string{
				"unit.c": `#define OPEN FORWARD(
#define FORWARD(x) READ_##x
#define READ_defined(x) x
#define OPTIONAL __has_include("opt.h")
#if OPEN defined(OPTIONAL))
int feature_on;
#else
#error the expanded call should evaluate OPTIONAL
#endif
`,
				"opt.h": "",
			},
			err: errPreprocess,
		},
		{
			name: "probe passed as a macro argument",
			files: map[string]string{
				"unit.c": `#define PASS(x) x
#if !PASS(__has_include("opt.h"))
#error the macro argument should find opt.h
#endif
`,
				"opt.h": "",
			},
			err: errPreprocess,
		},
		{
			name: "paste without a reachable probe",
			files: map[string]string{"unit.c": `#define UNUSED __has_ ## include("opt.h")
#define FEATURE_WIDGET 1
#define ENABLED(name) FEATURE_ ## name
#if !ENABLED(WIDGET)
#error pasted feature name should be enabled
#endif
`},
			paths: []string{"unit.c"},
		},
	}

	runIncludeCases(t, cases)
}

func runIncludeCases(t *testing.T, cases []includeCase) {
	t.Helper()
	for _, name := range []string{"gcc", "clang"} {
		t.Run(name, func(t *testing.T) {
			compiler, err := exec.LookPath(name)
			if err != nil {
				t.Skipf("%s not installed", name)
			}
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) { c.run(t, compiler) })
			}
		})
	}
}

func TestStringizedIncludes(t *testing.T) {
	runIncludeCases(t, []includeCase{
		{
			name: "direct stringizer leaves the argument unexpanded",
			files: map[string]string{
				"unit.c": `#define STRINGIZE(x) #x
#define HEADER expanded.h
#include STRINGIZE(HEADER)
`,
				"HEADER":     "",
				"expanded.h": "",
			},
			paths: []string{"unit.c", "HEADER"},
		},
		{
			name: "forwarder expands both path components",
			files: map[string]string{
				"unit.c": `#define STRINGIZE(x) STRINGIZE_I(x)
#define STRINGIZE_I(x) #x
#define MACHINE native
#define HEADER driver.h
#include STRINGIZE(MACHINE/HEADER)
`,
				"native/driver.h": "",
			},
			paths: []string{"unit.c", "native/driver.h"},
		},
		{
			name: "tuple forwarding and fatal paste alternatives",
			files: map[string]string{
				"unit.c": `#define STRINGIZE_I(...) #__VA_ARGS__
#define FORWARD(args) STRINGIZE_I args
#define JOIN(a,b) a ## b
#define MACHINE native
#define HEADER driver.h
#if 0
#define STRINGIZE(x) LEGACY((x))
#define LEGACY(args) STRINGIZE_I ## args
#define PATH JOIN(MACHINE,/) ## HEADER
#else
#define STRINGIZE(x) FORWARD((x))
#define PATH MACHINE/HEADER
#endif
#include STRINGIZE(PATH)
`,
				"native/driver.h": "",
			},
			paths: []string{"unit.c", "native/driver.h"},
		},
		{
			name: "callee supplied by a macro argument",
			files: map[string]string{
				"unit.c": `#define FORWARD(CALLEE) CALLEE(CALLEE)
#define CALLEE(x) #x
#define PICK(x) "actual.h"
#include FORWARD(PICK)
`,
				"actual.h": "",
			},
			err: errPreprocess,
		},
	})
}

func TestRecoverableStringPaste(t *testing.T) {
	clang, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("Clang not installed")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not installed")
	}
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "clang-wrapper")
	writeInput(t, dir, "clang-wrapper", "#!"+sh+"\nexec \"$TEST_CLANG\" -fms-extensions \"$@\"\n")
	if err := os.Chmod(wrapper, 0o755); err != nil {
		t.Fatal(err)
	}
	j := scanFixture(t, wrapper, dir, []string{"-c", "unit.c", "-o", "unit.o"})
	j.Env = append(j.Env, "TEST_CLANG="+clang)
	writeInput(t, dir, "unit.c", `#pragma clang diagnostic ignored "-Winvalid-token-paste"
#define STRINGIZE_I(...) #__VA_ARGS__
#define LEGACY(args) STRINGIZE_I ## args
#define HEADER actual.h
#if 0
#define STRINGIZE(x) #x
#else
#define STRINGIZE(x) LEGACY((x))
#endif
#include STRINGIZE(HEADER)
`)
	writeInput(t, dir, "actual.h", "")
	compileFixture(t, j, j.Args...)
	paths, err := (&inputScanner{}).inputs(context.Background(), j)
	if !errors.Is(err, errPreprocess) {
		t.Fatalf("inputs = %q, error = %v, want fallback for recoverable paste", paths, err)
	}
}

func TestGCCPCHInC(t *testing.T) {
	j := scanJob(t)
	writeInput(t, j.Dir, "config.h", "#define FEATURE 1\n")
	compileFixture(t, j, "-x", "c-header", "config.h", "-o", "config.h.gch")
	writeInput(t, j.Dir, "config.h", "#define FEATURE 0\n")
	writeInput(t, j.Dir, "unit.c", `#include "config.h"
#if !FEATURE
#error GCC should load the PCH instead of the modified header
#endif
`)
	compileFixture(t, j, j.Args...)

	_, err := (&inputScanner{}).inputs(context.Background(), j)
	if err == nil || errors.Is(err, errPreprocess) || !strings.Contains(err.Error(), "config.h.gch") {
		t.Fatalf("scan error = %v, want local compile for config.h.gch", err)
	}
}

func TestParseDepfileAndModuleInfo(t *testing.T) {
	deps, err := parseDepfile([]byte("probe: /a/b.pch /a/with\\ space.h \\\n  /a/c$$d.h /a/\\#h.h /a/end\\\\ /a/next.h\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/a/b.pch", "/a/with space.h", "/a/c$d.h", "/a/#h.h", `/a/end\`, "/a/next.h"}
	if !slices.Equal(deps, want) {
		t.Fatalf("deps = %q, want %q", deps, want)
	}

	info := `Information for module file 'derived.pch':
  Imports module '': /tmp/base.pch
    Predefined macros:
      -DFOO=1
      -UIGNORED
      -DFN(x)=(x)
  Input file: /tmp/derived.h
`
	imports, defines, err := parseModuleInfo(info)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(imports, []string{"/tmp/base.pch"}) {
		t.Fatalf("imports = %q, want [/tmp/base.pch]", imports)
	}
	if !slices.Equal(defines, []string{"FOO=1", "FN(x)=(x)"}) {
		t.Fatalf("defines = %q, want [FOO=1 FN(x)=(x)]", defines)
	}

	if _, _, err := parseModuleInfo("  Imports module 'std': /tmp/std.pcm\n"); err == nil {
		t.Fatal("expected named module import to be rejected")
	}
}

func TestPCHOptionParsing(t *testing.T) {
	opts, err := parseOptions([]string{"-include-pch", "a.pch", "-c", "unit.cpp", "-o", "unit.o"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(opts.pchs, []string{"a.pch"}) {
		t.Fatalf("pchs = %q, want [a.pch]", opts.pchs)
	}

	opts, err = parseOptions([]string{"-Winvalid-pch", "-Xclang", "-include-pch", "-Xclang", "a.pch",
		"-Xclang", "-include", "-Xclang", "a.h", "-c", "unit.cpp", "-o", "unit.o"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(opts.pchs, []string{"a.pch"}) || !slices.Equal(opts.forced, []string{"a.h"}) {
		t.Fatalf("pchs=%q forced=%q", opts.pchs, opts.forced)
	}

	if _, err := parseOptions([]string{"-Xclang", "-emit-pch", "-c", "a.h", "-o", "a.pch"}); err == nil {
		t.Fatal("expected -Xclang -emit-pch to be rejected")
	}
}

func TestClangPCH(t *testing.T) {
	cxx, err := exec.LookPath("clang++")
	if err != nil {
		t.Skip("clang++ not installed")
	}

	t.Run("standalone and invalidation", func(t *testing.T) {
		dir := t.TempDir()
		writeInput(t, dir, "inc/sub.h", "#define HDR_PCH_DEF 1\n#define HDR_PCH_PATH \"from_hdr.h\"\n")
		writeInput(t, dir, "inc/empty.h", "")
		writeInput(t, dir, "pch.h", "#include \"sub.h\"\n#include \"empty.h\"\n")
		writeInput(t, dir, "from_cmd.h", "inline int cmd_val() { return 10; }\n")
		writeInput(t, dir, "from_hdr.h", "inline int hdr_val() { return 20; }\n")
		writeInput(t, dir, "unit.cpp", `#ifdef CMD_PCH_DEF
#include CMD_PCH_HDR
#endif
#ifdef HDR_PCH_DEF
#include HDR_PCH_PATH
#endif
int f() { return cmd_val() + hdr_val(); }
`)
		build := job{Compiler: cxx, Dir: dir, Env: []string{"PATH=" + os.Getenv("PATH")}}
		compileFixture(t, build, "-Iinc", "-std=c++20", "-fno-rtti",
			"-DCMD_PCH_DEF=1", `-DCMD_PCH_HDR="from_cmd.h"`,
			"-x", "c++-header", "pch.h", "-o", "pch.h.pch")

		j := scanFixture(t, cxx, dir, []string{"-Iinc", "-std=c++20", "-fno-rtti", "-Werror",
			"-include-pch", "pch.h.pch", "-c", "unit.cpp", "-o", "unit.o"})
		compileFixture(t, j, j.Args...)

		s := &inputScanner{}
		wantInputs(t, s, j, "unit.cpp", "pch.h.pch", "pch.h", "inc/sub.h", "inc/empty.h", "from_cmd.h", "from_hdr.h")

		// Modifying a header baked into the PCH must invalidate the cached probe.
		emptyPath := filepath.Join(dir, "inc/empty.h")
		writeInput(t, dir, "inc/empty.h", "// changed\n")
		future := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(emptyPath, future, future); err != nil {
			t.Fatal(err)
		}
		if _, err := s.inputs(context.Background(), j); err == nil {
			t.Fatal("expected stale PCH header modification to fail scan")
		}
	})

	t.Run("cmake xclang and chained pch", func(t *testing.T) {
		dir := t.TempDir()
		writeInput(t, dir, "base.h", "#pragma once\n#define BASE_DEF 1\n")
		writeInput(t, dir, "derived.h", "#pragma once\n#define DERIVED_DEF 1\n")
		writeInput(t, dir, "opt.h", "inline int opt() { return 3; }\n")
		writeInput(t, dir, "unit.cpp", "#if defined(BASE_DEF) && defined(DERIVED_DEF)\n#include \"opt.h\"\n#endif\nint g() { return opt(); }\n")

		build := job{Compiler: cxx, Dir: dir, Env: []string{"PATH=" + os.Getenv("PATH")}}
		compileFixture(t, build, "-std=c++20", "-x", "c++-header", "base.h", "-o", "base.h.pch")
		compileFixture(t, build, "-std=c++20", "-include-pch", "base.h.pch", "-x", "c++-header", "derived.h", "-o", "derived.h.pch")

		j := scanFixture(t, cxx, dir, []string{"-std=c++20", "-Winvalid-pch",
			"-Xclang", "-include-pch", "-Xclang", "derived.h.pch",
			"-Xclang", "-include", "-Xclang", "derived.h",
			"-c", "unit.cpp", "-o", "unit.o"})
		compileFixture(t, j, j.Args...)

		wantInputs(t, &inputScanner{}, j, "unit.cpp", "base.h.pch", "base.h", "derived.h.pch", "derived.h", "opt.h")
	})

	t.Run("remote worker ro-bind cache and pin eviction", func(t *testing.T) {
		bwrap, err := exec.LookPath("bwrap")
		if err != nil {
			t.Skip("bwrap not installed")
		}
		dir := t.TempDir()
		writeInput(t, dir, "pch.hpp", "#include <vector>\n#include <string>\n#include <map>\n#include <iostream>\n#define REMOTE_PCH_OK 1\n")
		writeInput(t, dir, "extra.hpp", "inline int extra_v() { return 42; }\n")
		writeInput(t, dir, "a.cpp", "#ifdef REMOTE_PCH_OK\n#include \"extra.hpp\"\n#endif\nint fa() { std::vector<int> v{extra_v()}; return int(v.size()); }\n")
		writeInput(t, dir, "b.cpp", "#ifdef REMOTE_PCH_OK\n#include \"extra.hpp\"\n#endif\nint fb() { std::string s = \"ok\"; return int(s.size()) + extra_v(); }\n")

		build := job{Compiler: cxx, Dir: dir, Env: []string{"PATH=" + os.Getenv("PATH")}}
		compileFixture(t, build, "-std=c++20", "-x", "c++-header", "pch.hpp", "-o", "pch.hpp.pch")
		st, err := os.Stat(filepath.Join(dir, "pch.hpp.pch"))
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() < bindCacheThreshold {
			t.Fatalf("pch size = %d, want >= %d to exercise ro-bind cache path", st.Size(), bindCacheThreshold)
		}

		cache, err := newCache(t.TempDir(), 64<<20)
		if err != nil {
			t.Fatal(err)
		}
		defer cache.close()

		workerComp := &compiler{cache: cache, bwrap: bwrap}
		scanner := &inputScanner{}
		hashes := &fileHashes{}
		slots := make(chan struct{}, 2)

		runRemote := func(src, obj string) []string {
			t.Helper()
			ctx := context.Background()
			j, err := planJob(ctx, invocation{
				Dir:  dir,
				Args: []string{cxx, "-std=c++20", "-include-pch", "pch.hpp.pch", "-MD", "-c", src, "-o", obj},
				Env:  []string{"PATH=" + os.Getenv("PATH")},
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			entries, err := scanSnapshot(ctx, j, scanner, hashes)
			if err != nil {
				t.Fatal(err)
			}
			snap, err := newSnapshot(entries)
			if err != nil {
				t.Fatal(err)
			}
			pr, pw := io.Pipe()
			var requested []string
			reqFn := func(missing []string) error {
				requested = slices.Clone(missing)
				go func() {
					pw.CloseWithError(snap.write(ctx, pw, missing))
				}()
				return nil
			}
			out, err := workerComp.compileJob(ctx, j, io.MultiReader(bytes.NewReader(snap.manifest), pr), reqFn, slots)
			if err != nil {
				t.Fatalf("compileJob %s: %v", src, err)
			}
			if out.Code != 0 {
				t.Fatalf("compile %s failed (code %d): %s", src, out.Code, out.Stderr)
			}
			if len(out.Files[filepath.Join(dir, obj)]) == 0 {
				t.Fatalf("missing object output for %s", src)
			}
			return requested
		}

		firstMissing := runRemote("a.cpp", "a.o")
		if len(firstMissing) == 0 {
			t.Fatal("first compile should upload missing PCH")
		}
		secondMissing := runRemote("b.cpp", "b.o")
		// Only b.cpp should be transferred on the second job; PCH and headers hit cache.
		if len(secondMissing) != 1 {
			t.Fatalf("second compile missing = %d files, want 1 (only b.cpp)", len(secondMissing))
		}
		// Ensure no pins leaked after compileJob returned.
		cache.mu.Lock()
		leaked := len(cache.pinned)
		cache.mu.Unlock()
		if leaked != 0 {
			t.Fatalf("leaked %d cache pins", leaked)
		}
	})
}

func TestRejectPCH(t *testing.T) {
	marker := `#pragma GCC pch_preprocess "config.h.gch"`
	long := strings.Repeat("x", 4096)
	for _, c := range []struct {
		name, text string
		reject     bool
	}{
		{"pragma after a long line", long + "\n" + marker, true},
		{"pragma inside a long line", long + marker, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			writeInput(t, dir, "unit.i", c.text)
			err := rejectPCH(filepath.Join(dir, "unit.i"))
			if (err != nil) != c.reject {
				t.Fatalf("rejectPCH error = %v, want rejection = %v", err, c.reject)
			}
		})
	}
}

func TestScannerInvalidation(t *testing.T) {
	j := scanJob(t, "-Igenerated", "-Ibase")
	s := &inputScanner{}
	writeInput(t, j.Dir, "unit.c", "#include <entry.h>\n")
	writeInput(t, j.Dir, "base/entry.h", "#include \"a.h\"\n")
	writeInput(t, j.Dir, "base/a.h", "")
	writeInput(t, j.Dir, "base/b.h", "")
	wantInputs(t, s, j, "unit.c", "base/entry.h", "base/a.h")

	path := filepath.Join(j.Dir, "base/entry.h")
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeInput(t, j.Dir, "base/entry.h", "#include \"b.h\"\n")
	if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	wantInputs(t, s, j, "unit.c", "base/entry.h", "base/b.h")

	writeInput(t, j.Dir, "generated/entry.h", "#include \"later.h\"\n")
	wantInputs(t, s, j, "unit.c", "generated/entry.h")
	writeInput(t, j.Dir, "generated/later.h", "")
	wantInputs(t, s, j, "unit.c", "generated/entry.h", "generated/later.h")
}

func TestScannerPreservesPaths(t *testing.T) {
	j := scanJob(t)
	writeInput(t, j.Dir, "unit.c", fmt.Sprintf("#include %q\n#include \"empty/../parent.h\"\n", filepath.Join(j.Dir, "alias.h")))
	writeInput(t, j.Dir, "real.h", "#include \"leaf.h\"\n")
	for _, name := range []string{"leaf.h", "parent.h"} {
		writeInput(t, j.Dir, name, "")
	}
	if err := os.Mkdir(filepath.Join(j.Dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	for alias, target := range map[string]string{"alias.h": "bridge.h", "bridge.h": "real.h"} {
		if err := os.Symlink(target, filepath.Join(j.Dir, alias)); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := scanSnapshot(context.Background(), j, &inputScanner{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]byte{}
	for _, e := range entries {
		kinds[filepath.Base(e.Path)] = e.Kind
	}
	for path, kind := range map[string]byte{"alias.h": kindLink, "bridge.h": kindLink, "real.h": kindFile, "leaf.h": kindFile, "empty": kindDir, "parent.h": kindFile} {
		if kinds[path] != kind {
			t.Errorf("snapshot kind for %s = %c, want %c", path, kinds[path], kind)
		}
	}
}

func TestScannerFallbackAndRecovery(t *testing.T) {
	j := scanJob(t)
	s := &inputScanner{}
	var many strings.Builder
	many.WriteString("#define HEADER A\n#include HEADER\n")
	for _, name := range []string{"A", "B", "C", "D"} {
		for i := range 24 {
			next := string(name[0] + 1)
			fmt.Fprintf(&many, "#define %s %s%d\n#define %s%d %s\n", name, name, i, name, i, next)
		}
	}
	many.WriteString("#define E \"leaf.h\"\n")
	for name, body := range map[string]string{
		"budget":   many.String(),
		"function": "#define NAME(x,y) #x\n#define HEADER NAME(leaf.h, ignored)\n#include HEADER\n",
	} {
		t.Run(name, func(t *testing.T) {
			writeInput(t, j.Dir, "unit.c", "#include \"computed.h\"\n")
			writeInput(t, j.Dir, "computed.h", body)
			_, err := s.inputs(context.Background(), j)
			if !errors.Is(err, errPreprocess) || (name == "budget") != errors.Is(err, errScanBudget) ||
				!strings.Contains(err.Error(), `computed.h: expr="HEADER"`) || !strings.Contains(err.Error(), `source="`+filepath.Join(j.Dir, "unit.c")) {
				t.Fatalf("got %v, want preprocessing fallback with header and expression", err)
			}
		})
	}
	writeInput(t, j.Dir, "computed.h", "#define HEADER \"leaf.h\"\n#include HEADER\n")
	writeInput(t, j.Dir, "leaf.h", "")
	wantInputs(t, s, j, "computed.h", "leaf.h", "unit.c")
}

func TestDirectiveLexing(t *testing.T) {
	text := "\ufeff// #include \"ignored.h\"\r\n" + `
const char *ignored = R"text(
#include "ignored.h"
/* not a comment
)te\
xt"
#include "also-ignored.h"
)text";
#inc\
lude /* join
*/ <dir//header.h>
%:include "digraph.h"
#if defined(__has_include) && __has_include("name).h")
#endif
#define HEADER(x) x
#include HEADER("expanded.h")
`
	d, err := parseDirectives(text)
	if err != nil {
		t.Fatal(err)
	}
	want := []include{
		{expr: "<dir//header.h>"},
		{expr: `"digraph.h"`},
		{expr: `"name).h"`, probe: true},
		{expr: `HEADER("expanded.h")`},
	}
	if !slices.Equal(d.includes, want) {
		t.Fatalf("directives = %+v, want %+v", d.includes, want)
	}
}

func BenchmarkIncludeScan(b *testing.B) {
	cc, err := exec.LookPath("g++")
	if err != nil {
		b.Skip("G++ not installed")
	}
	for _, workload := range []struct{ name, headers string }{
		{"project", ""},
		{"stdlib", "#include <vector>\n#include <string>\n#include <map>\n"},
	} {
		b.Run(workload.name, func(b *testing.B) {
			dir := b.TempDir()
			for i := range 12 {
				body := "#pragma once\n"
				if i < 11 {
					body += fmt.Sprintf("#include \"h%d.h\"\n", i+1)
				}
				writeInput(b, dir, fmt.Sprintf("h%d.h", i), body)
			}
			var jobs [32]job
			for i := range jobs {
				name := fmt.Sprintf("unit%d.cc", i)
				writeInput(b, dir, name, "#include \"h0.h\"\n"+workload.headers)
				jobs[i] = scanFixture(b, cc, dir, []string{"-O2", "-c", name, "-o", "unit.o"})
			}
			scan := func(b *testing.B, s *inputScanner, j job) {
				paths, err := s.inputs(context.Background(), j)
				if err != nil {
					b.Fatal(err)
				}
				project := 0
				for _, path := range paths {
					if filepath.Dir(path) == dir {
						project++
					}
				}
				if project != 13 {
					b.Fatalf("scan returned %d project paths, want 13", project)
				}
			}
			b.Run("cold", func(b *testing.B) {
				for i := range b.N {
					scan(b, &inputScanner{}, jobs[i%len(jobs)])
				}
			})
			b.Run("warm", func(b *testing.B) {
				s := &inputScanner{}
				for _, j := range jobs {
					scan(b, s, j)
				}
				b.ResetTimer()
				for i := range b.N {
					scan(b, s, jobs[i%len(jobs)])
				}
			})
		})
	}
}
