package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	errPreprocess   = errors.New("include expansion too complex")
	errScanBudget   = fmt.Errorf("%w: scan budget exhausted", errPreprocess)
	errUnknownMacro = errors.New("unknown include macro")
)

const scanBudget = 65536
const maxLookupNames = 512
const maxLookupDirs = 1024
const maxDirectiveFile = 8 << 20
const maxDirectiveEntries = 4096
const maxSearchEntries = 128
const maxPCHEntries = 64
const searchProbeTimeout = 5 * time.Second
const pchProbeTimeout = 30 * time.Second

type inputScanner struct {
	slots   chan struct{}
	filesMu sync.RWMutex
	files   map[string]cachedDirectives
	mu      sync.Mutex
	search  map[string]*searchEntry
	pch     map[string]*pchEntry
	dirs    map[string]*lookupDir
}

type cachedDirectives struct {
	stamp syscall.Stat_t
	dir   *lookupDir
	file  *directives
	mode  trigraphMode
}

type include struct {
	expr   string
	next   bool
	probe  bool
	opaque bool
	gate   *guard
}

type inputUse uint8

const (
	stageOnly inputUse = iota + 1
	scanContents
)

func (i include) use() inputUse {
	if i.probe {
		return stageOnly
	}
	return scanContents
}

type scanFile struct {
	path string
	use  inputUse
	dir  *lookupDir
}

type pendingInclude struct {
	file string
	include
}

type includeScan struct {
	ctx       context.Context
	scanner   *inputScanner
	search    *includeSearch
	paths     map[string]inputUse
	lookups   map[includeLookup]inputUse
	matches   map[string]string
	dirs      map[lookupLocation]scanDir
	links     map[string]bool
	queue     []scanFile
	pending   []pendingInclude
	defs      [][]macroDef
	macros    map[string]map[macroBody]struct{}
	budget    int
	gated     []scanEffect
	defined   map[string]bool
	changed   bool
	probeUses []probeUse
}

func (s *inputScanner) inputs(ctx context.Context, j job) ([]string, error) {
	if s.slots != nil {
		select {
		case s.slots <- struct{}{}:
			defer func() { <-s.slots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	plan, err := planIncludes(j)
	if err != nil {
		return nil, err
	}
	scan := includeScan{ctx: ctx, scanner: s, paths: make(map[string]inputUse),
		dirs: make(map[lookupLocation]scanDir), links: make(map[string]bool), budget: scanBudget}
	scan.search, err = s.searchDirs(ctx, j, plan)
	if err != nil {
		return nil, err
	}
	if scan.search.prune {
		scan.defined = make(map[string]bool)
	}
	scan.addMacros(plan.macros)
	if len(plan.pchs) > 0 {
		if !scan.search.builtins["__clang__"] {
			return nil, errors.New("precompiled headers are only supported with Clang")
		}
		pch, err := s.pchInputs(ctx, j, plan, scan.search.trigraphs)
		if err != nil {
			return nil, err
		}
		scan.addMacros(pch.macros)
		for _, raw := range pch.inputs {
			path, err := scan.cleanPath(raw)
			if err != nil {
				return nil, err
			}
			scan.enqueue(path, stageOnly, nil)
		}
	}
	for _, path := range scan.search.implicit {
		if scan.search.gcc {
			if err := checkPCH(path); err != nil {
				return nil, err
			}
		}
		scan.enqueue(path, scanContents, nil)
	}
	for _, path := range plan.forced {
		if err := scan.resolve(j.Dir, path, quotedInclude, include{}); err != nil {
			return nil, err
		}
	}
	source, err := scan.cleanPath(plan.source)
	if err != nil {
		return nil, err
	}
	scan.enqueue(source, scanContents, nil)
	if err := scan.walk(); err != nil {
		return nil, fmt.Errorf("source=%q: %w", source, err)
	}
	if err := scan.auditProbes(); err != nil {
		return nil, fmt.Errorf("source=%q: %w", source, err)
	}
	// The audit only adds probe targets; visit them to preserve their symlinks.
	for _, file := range scan.queue {
		if err := scan.visit(file); err != nil {
			return nil, fmt.Errorf("scan %s: %w", file.path, err)
		}
	}
	paths := make([]string, 0, len(scan.paths))
	for path := range scan.paths {
		if !covered(systemRoots, path) {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	return paths, nil
}

func (s *includeScan) enqueue(path string, use inputUse, dir *lookupDir) {
	if s.paths[path] >= use {
		return
	}
	s.paths[path] = use
	s.queue = append(s.queue, scanFile{path, use, dir})
}

func (s *includeScan) walk() error {
	for {
		for len(s.queue) > 0 {
			file := s.queue[0]
			s.queue = s.queue[1:]
			if err := s.visit(file); err != nil {
				return fmt.Errorf("scan %s: %w", file.path, err)
			}
		}

		// Before the first opaque include, only reachable writes in the known
		// closure can unlock a branch. Ignore order and removals: pop_macro
		// can only restore a definition already in this union.
		if s.changed {
			s.changed = false
			left := s.gated[:0]
			for _, e := range s.gated {
				if err := s.spend(); err != nil {
					return err
				}
				if !e.gate.may(s) {
					left = append(left, e)
					continue
				}
				if err := s.effect(e); err != nil {
					return err
				}
			}
			s.gated = left
		}
		if len(s.queue) != 0 || s.changed {
			continue
		}

		if len(s.pending) == 0 {
			return context.Cause(s.ctx)
		}
		s.macroUnion()

		// A computed include may introduce definitions used by earlier expressions.
		var unresolved *pendingInclude
		for i, inc := range s.pending {
			err := s.expand(inc, inc.expr, 0)
			if errors.Is(err, errUnknownMacro) {
				unresolved = &s.pending[i]
				continue
			}
			if err != nil {
				return fmt.Errorf("scan %s: expr=%q: %w", inc.file, inc.expr, err)
			}
		}
		if len(s.queue) != 0 {
			continue
		}
		if unresolved != nil {
			return fmt.Errorf("scan %s: expr=%q: %w", unresolved.file, unresolved.expr, errPreprocess)
		}
		return context.Cause(s.ctx)
	}
}

func (s *includeScan) spend() error {
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	if s.budget == 0 {
		return errScanBudget
	}
	s.budget--
	return nil
}

func (s *includeScan) visit(file scanFile) error {
	if err := s.spend(); err != nil {
		return err
	}
	if err := s.keepLinks(file.path); err != nil {
		return err
	}
	if file.use == stageOnly {
		return nil
	}
	parsed, err := s.scanner.directives(file.path, file.dir, s.search.trigraphs)
	if err != nil {
		return err
	}
	for _, test := range parsed.conditions {
		s.probeUses = append(s.probeUses, probeUse{file.path, test})
	}
	if !s.search.prune {
		s.addMacros(parsed.macros)
	} else {
		for i, def := range parsed.macros {
			if def.name == "" {
				continue
			}
			if gate := parsed.defGates[i]; !gate.may(s) {
				s.gated = append(s.gated, scanEffect{gate: gate, def: def})
				continue
			}
			s.addMacros(parsed.macros[i : i+1])
		}
	}
	for _, inc := range parsed.includes {
		if err := s.addEffect(scanEffect{file: file.path, gate: inc.gate, inc: inc}); err != nil {
			return err
		}
	}
	return nil
}

type scanEffect struct {
	file string
	gate *guard
	def  macroDef
	inc  include
}

func (s *includeScan) addEffect(e scanEffect) error {
	if err := s.spend(); err != nil {
		return err
	}
	if s.search.prune && !e.gate.may(s) {
		s.gated = append(s.gated, e)
		return nil
	}
	return s.effect(e)
}

func (s *includeScan) effect(e scanEffect) error {
	if e.def.name != "" {
		s.addMacros([]macroDef{e.def})
		return nil
	}
	if e.inc.opaque {
		if s.search.gcc {
			return fmt.Errorf("precompiled header pragma in %s", e.file)
		}
		return nil
	}
	if path, kind := headerName(e.inc.expr); path != "" {
		return s.resolve(filepath.Dir(e.file), path, kind, e.inc)
	}
	s.pending = append(s.pending, pendingInclude{e.file, e.inc})
	return nil
}

func (s *includeScan) addMacros(defs []macroDef) {
	if len(defs) == 0 {
		return
	}
	for _, def := range defs {
		if s.defined != nil && !s.defined[def.name] {
			s.defined[def.name] = true
			s.changed = true
		}
	}
	s.defs = append(s.defs, defs)
	if s.macros != nil {
		s.mergeMacros(defs)
	}
}

func (s *includeScan) macroUnion() {
	if s.macros != nil {
		return
	}
	s.macros = make(map[string]map[macroBody]struct{})
	for _, defs := range s.defs {
		s.mergeMacros(defs)
	}
}

func (s *includeScan) mergeMacros(defs []macroDef) {
	for _, def := range defs {
		if s.macros[def.name] == nil {
			s.macros[def.name] = make(map[macroBody]struct{})
		}
		kind := objectMacro
		if strings.HasPrefix(def.raw, "(") {
			kind = functionMacro
		}
		s.macros[def.name][macroBody{trimSpace(def.raw), kind}] = struct{}{}
	}
}

func (s *includeScan) expand(inc pendingInclude, expr string, depth int) error {
	if err := s.spend(); err != nil {
		return err
	}
	if depth == 64 {
		return errScanBudget
	}
	if path, kind := headerName(expr); path != "" {
		if kind == angleInclude {
			// Tokens inside a macro-generated angle name are themselves expanded.
			if strings.ContainsAny(path, "\"'#$\\ \t") || strings.IndexFunc(path, func(c rune) bool { return c >= 128 }) >= 0 {
				return errPreprocess
			}
			for _, name := range identifiers(path) {
				if s.macros[name] != nil || s.search.builtins[name] || strings.HasPrefix(name, "__") || s.search.gcc && reservedMacro(name) {
					return errPreprocess
				}
			}
		}
		return s.resolve(filepath.Dir(inc.file), path, kind, inc.include)
	}
	name, rest := ident(expr)
	if name == "" || strings.HasPrefix(name, "__") ||
		s.search.builtins[name] || s.search.gcc && reservedMacro(name) {
		return errPreprocess
	}
	if rest != "" {
		return s.expandStringPath(inc, name, rest, depth+1)
	}
	defs := s.macros[name]
	if len(defs) == 0 {
		return errUnknownMacro
	}
	var unknown error
	for body := range defs {
		if body.kind != objectMacro {
			return errPreprocess
		}
		if err := s.expand(inc, body.text, depth+1); err != nil {
			if !errors.Is(err, errUnknownMacro) {
				return err
			}
			unknown = err
		}
	}
	return unknown
}

const maxStringPaths = 256

type stringForm uint8

const (
	stringRaw stringForm = 1 << iota
	stringExpanded
)

type stringArg uint8

const (
	pathArg stringArg = iota
	tupleArg
)

func (s *includeScan) expandStringPath(inc pendingInclude, name, call string, depth int) error {
	if !s.search.gcc && !s.search.builtins["__clang__"] {
		return errPreprocess
	}
	arg, tail, ok := takeParens(call)
	if !ok || tail != "" || !pathTokens(arg) {
		return errPreprocess
	}
	form, err := s.stringForms(name, pathArg, depth)
	if err != nil {
		return err
	}
	if form == 0 {
		return errPreprocess
	}
	paths := []string{arg}
	if form&stringExpanded != 0 {
		paths, err = s.pathForms(arg, depth)
		if err != nil {
			return err
		}
		if form&stringRaw != 0 {
			paths = append(paths, arg)
		}
	}

	from := filepath.Dir(inc.file)
	for _, path := range paths {
		if err := s.spend(); err != nil {
			return err
		}
		if err := s.resolve(from, path, quotedInclude, inc.include); err != nil {
			return err
		}
	}
	return nil
}

// stringForms recognizes direct stringizers and single-argument forwarders.
// A zero form means every observed definition would fail to preprocess.
func (s *includeScan) stringForms(name string, arg stringArg, depth int) (stringForm, error) {
	if depth >= 32 {
		return 0, errScanBudget
	}
	if reservedMacro(name) || s.search.builtins[name] {
		return 0, errPreprocess
	}
	defs := s.macros[name]
	if len(defs) == 0 {
		return 0, errUnknownMacro
	}
	var forms stringForm
	for def := range defs {
		if err := s.spend(); err != nil {
			return 0, err
		}
		if def.kind != functionMacro {
			return 0, errPreprocess
		}
		param, body, ok := takeParens(def.text)
		if !ok {
			return 0, errPreprocess
		}
		p := param
		if p == "..." {
			p = "__VA_ARGS__"
		}
		if str, ok := strings.CutPrefix(body, "#"); ok && trimSpace(str) == p && arg == pathArg && pathIdent(p) {
			forms |= stringRaw
			continue
		}
		if param != p || !pathIdent(p) {
			return 0, errPreprocess
		}
		callee, expr := ident(body)
		if !pathIdent(callee) || callee == p {
			return 0, errPreprocess
		}
		mode := arg
		switch {
		case expr == p && arg == tupleArg:
			mode = pathArg
		case s.search.strictPaste && arg == tupleArg && pasteOperand(expr) == p:
			continue // An identifier cannot paste onto an opening parenthesis.
		default:
			value, tail, ok := takeParens(expr)
			if !ok || tail != "" {
				return 0, errPreprocess
			}
			if value != p {
				inner, tail, ok := takeParens(value)
				if !ok || inner != p || tail != "" || arg != pathArg {
					return 0, errPreprocess
				}
				mode = tupleArg
			}
		}
		nested, err := s.stringForms(callee, mode, depth+1)
		if err != nil {
			return 0, err
		}
		if nested != 0 {
			forms |= stringExpanded // An unquoted parameter is expanded before forwarding.
		}
	}
	return forms, nil
}

func takeParens(expr string) (string, string, bool) {
	tail, ok := strings.CutPrefix(expr, "(")
	if !ok {
		return "", "", false
	}
	value, n := probeArg(tail)
	if n == 0 {
		return "", "", false
	}
	return value, trimSpace(tail[n:]), true
}

func pasteOperand(text string) string {
	tail, ok := strings.CutPrefix(text, "##")
	if !ok {
		return ""
	}
	return trimSpace(tail)
}

func pathIdent(name string) bool {
	word, tail := rawIdent(name)
	return word != "" && tail == "" && (word[0] < '0' || word[0] > '9')
}

// Separators and identifiers must alternate so expansion cannot merge tokens.
func pathTokens(text string) bool {
	for {
		name, tail := rawIdent(text)
		if !pathIdent(name) {
			return false
		}
		if tail == "" {
			return true
		}
		if !strings.ContainsRune("./-", rune(tail[0])) {
			return false
		}
		text = tail[1:]
	}
}

func (s *includeScan) pathForms(text string, depth int) ([]string, error) {
	if depth >= 32 {
		return nil, errScanBudget
	}
	paths := []string{""}
	for text != "" {
		name, tail := rawIdent(text)
		if reservedMacro(name) || s.search.builtins[name] {
			return nil, errPreprocess
		}
		var sep string
		if tail != "" {
			sep, tail = tail[:1], tail[1:]
		}
		text = tail
		forms := []string{name} // The macro may be undefined at this use.
		for body := range s.macros[name] {
			if err := s.spend(); err != nil {
				return nil, err
			}
			if body.kind != objectMacro {
				return nil, errPreprocess
			}
			if !pathTokens(body.text) {
				callee, expr := ident(body.text)
				_, tail, ok := takeParens(expr)
				if s.search.strictPaste && pathIdent(callee) && ok && pathIdent(pasteOperand(tail)) {
					continue // A closing parenthesis cannot paste onto an identifier.
				}
				return nil, errPreprocess
			}
			expanded, err := s.pathForms(body.text, depth+1)
			if err != nil {
				return nil, err
			}
			forms = append(forms, expanded...)
			if len(forms) > maxStringPaths {
				return nil, errScanBudget
			}
		}
		if len(forms)*len(paths) > maxStringPaths {
			return nil, errScanBudget
		}
		var next []string
		for _, prefix := range paths {
			for _, form := range forms {
				next = append(next, prefix+form+sep)
			}
		}
		paths = next
	}
	return paths, nil
}

type includeLookup struct {
	path  string
	start int
	next  bool
}

func (s *includeScan) resolve(dir, path string, kind includeKind, inc include) error {
	use := inc.use()
	if filepath.IsAbs(path) {
		_, _, err := s.candidate("", path, use)
		return err
	}
	if kind == quotedInclude && !inc.next {
		found, _, err := s.candidate(dir, path, use)
		if found || err != nil {
			return err
		}
	}
	start := s.search.angle
	if kind == quotedInclude || inc.next {
		start = 0
	}
	key := includeLookup{path, start, inc.next}
	if s.lookups[key] >= use {
		return nil
	}

	// Keep all matches for include_next: a header can be entered via several aliases.
	reusable := true
	for _, dir := range s.search.dirs[start:] {
		found, cached, err := s.candidate(dir, path, use)
		if err != nil {
			return err
		}
		reusable = reusable && cached
		if found && !inc.next {
			break
		}
	}
	if reusable {
		if s.lookups == nil {
			s.lookups = make(map[includeLookup]inputUse)
		}
		s.lookups[key] = use
	}
	return nil
}

type lookupLocation struct{ dir, suffix string }

type scanDir struct {
	path      string
	cache     *lookupDir
	traversal bool
}

// The second result reports whether another lookup would reuse the same answer.
func (s *includeScan) candidate(dir, name string, use inputUse) (found, cached bool, err error) {
	location := lookupLocation{dir: dir}
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		if dir == "" {
			location.dir = name[:max(i, 1)]
		} else {
			location.suffix = name[:i]
		}
		name = name[i+1:]
	}
	parent, ok := s.dirs[location]
	if !ok {
		if err := s.spend(); err != nil {
			return false, false, err
		}
		parent.path = location.dir
		if location.suffix != "" {
			parent.path += "/" + location.suffix
		}
		parent.traversal = parentTraversal(parent.path)
		if !parent.traversal {
			var err error
			parent.cache, err = s.scanner.lookupDir(parent.path)
			if err != nil {
				return false, false, err
			}
		}
		s.dirs[location] = parent
	}
	dir = parent.path
	if s.search.gcc && use == scanContents && (parent.cache != nil || parent.traversal) {
		if err := guardPCH(parent, name); err != nil {
			return false, false, err
		}
	}
	if name == "" || name == "." || name == ".." || parent.traversal {
		found, err := s.uncachedPath(dir+"/"+name, use)
		return found, true, err
	}
	cache := parent.cache
	if cache == nil {
		return false, true, nil
	}
	cached = true
	cache.mu.Lock()
	path, ok := cache.entries[name]
	cache.mu.Unlock()
	if !ok {
		if err := s.spend(); err != nil {
			return false, false, err
		}
		raw := dir + "/" + name
		var st syscall.Stat_t
		err := syscall.Lstat(raw, &st)
		if err != nil && !missingPath(err) {
			return false, false, &os.PathError{Op: "lstat", Path: raw, Err: err}
		}
		switch st.Mode & syscall.S_IFMT {
		case syscall.S_IFLNK:
			// The target can change without touching this directory.
			found, err := s.uncachedPath(raw, use)
			return found, false, err
		case syscall.S_IFREG:
			path = filepath.Clean(raw)
		}
		cache.mu.Lock()
		cached = false
		if len(cache.entries) < maxLookupNames {
			if _, ok := cache.entries[name]; !ok {
				if cache.entries == nil {
					cache.entries = make(map[string]string)
				}
				cache.entries[strings.Clone(name)] = path
			}
			cached = cache.entries[name] == path
		}
		cache.mu.Unlock()
	}
	if path == "" {
		return false, cached, nil
	}
	s.enqueue(path, use, cache)
	return true, cached, nil
}

func guardPCH(dir scanDir, name string) error {
	cache := dir.cache
	if cache == nil {
		return checkPCH(dir.path + "/" + name)
	}
	cache.mu.Lock()
	_, ok := cache.noPCH[name]
	cache.mu.Unlock()
	if ok {
		return nil
	}
	if err := checkPCH(dir.path + "/" + name); err != nil {
		return err
	}
	cache.mu.Lock()
	if len(cache.noPCH) < maxLookupNames {
		if cache.noPCH == nil {
			cache.noPCH = make(map[string]struct{})
		}
		cache.noPCH[strings.Clone(name)] = struct{}{}
	}
	cache.mu.Unlock()
	return nil
}

func checkPCH(header string) error {
	// GCC can load a .gch file or directory instead of opening the header.
	if _, err := os.Lstat(header + ".gch"); !missingPath(err) {
		return fmt.Errorf("possible precompiled header %s.gch", header)
	}
	return nil
}

func parentTraversal(path string) bool {
	return strings.Contains(path, "/../") || strings.HasSuffix(path, "/..")
}

func (s *includeScan) uncachedPath(raw string, use inputUse) (bool, error) {
	path, ok := s.matches[raw]
	if !ok {
		if err := s.spend(); err != nil {
			return false, err
		}
		found, err := regularFile(raw)
		if err != nil {
			return false, err
		}
		if found {
			path, err = s.cleanPath(raw)
			if err != nil {
				return false, err
			}
		}
		if s.matches == nil {
			s.matches = make(map[string]string)
		}
		s.matches[raw] = path
	}
	if path == "" {
		return false, nil
	}
	s.enqueue(path, use, nil)
	return true, nil
}

type lookupDir struct {
	stamp     syscall.Stat_t
	immutable bool
	mu        sync.Mutex
	entries   map[string]string   // basename to path; empty path means no regular file
	noPCH     map[string]struct{} // basenames without a neighboring .gch
}

func (s *inputScanner) lookupDir(dir string) (*lookupDir, error) {
	var stamp syscall.Stat_t
	if err := syscall.Stat(dir, &stamp); err != nil {
		if missingPath(err) {
			return nil, nil
		}
		return nil, &os.PathError{Op: "stat", Path: dir, Err: err}
	}
	if stamp.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return nil, nil
	}
	stamp.Atim = syscall.Timespec{}
	s.mu.Lock()
	cached := s.dirs[dir]
	s.mu.Unlock()
	if cached != nil && cached.stamp == stamp {
		return cached, nil
	}

	// One stamp covers all direct entries, including absent headers.
	cache := &lookupDir{stamp: stamp}
	if strings.HasPrefix(dir, "/nix/store/") {
		real, err := filepath.EvalSymlinks(dir)
		cache.immutable = err == nil && strings.HasPrefix(real, "/nix/store/")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cached := s.dirs[dir]; cached != nil && cached.stamp == stamp {
		return cached, nil
	}
	if len(s.dirs) >= maxLookupDirs || s.dirs == nil {
		s.dirs = make(map[string]*lookupDir)
	}
	s.dirs[dir] = cache
	return cache, nil
}

func regularFile(path string) (bool, error) {
	var st syscall.Stat_t
	err := syscall.Stat(path, &st)
	if err != nil && !missingPath(err) {
		return false, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	return err == nil && st.Mode&syscall.S_IFMT == syscall.S_IFREG, nil
}

func missingPath(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func checkParentPath(raw string) ([]string, string, error) {
	var parents []string
	if strings.Contains(raw, "/../") {
		rest, prefix, _ := strings.Cut(raw, "/../")
		for {
			// The worker must be able to traverse the directory before '..'.
			dir := filepath.Clean(rest)
			if !covered(systemRoots, dir) {
				parents = append(parents, dir)
			}
			real, err := filepath.EvalSymlinks(rest)
			if err != nil || real != dir {
				return nil, "", fmt.Errorf("include traverses a symlink before '..': %s", raw)
			}
			part, tail, more := strings.Cut(prefix, "/../")
			if !more {
				break
			}
			rest, prefix = filepath.Dir(dir)+"/"+part, tail
		}
	}
	return parents, filepath.Clean(raw), nil
}

func (s *includeScan) cleanPath(raw string) (string, error) {
	parents, clean, err := checkParentPath(raw)
	if err != nil {
		return "", err
	}
	for _, dir := range parents {
		s.enqueue(dir, stageOnly, nil)
	}
	return clean, nil
}

func (s *includeScan) keepLinks(path string) error {
	// Snapshotting follows a link to its final target; retain intermediate links too.
	for part := path; !covered(systemRoots, part) && part != "/"; part = filepath.Dir(part) {
		if s.links[part] {
			break
		}
		s.links[part] = true
		info, err := os.Lstat(part)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		link, err := os.Readlink(part)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(link) {
			parent, err := filepath.EvalSymlinks(filepath.Dir(part))
			if err != nil {
				return err
			}
			link = pathFrom(parent, link)
		}
		target, err := s.cleanPath(link)
		if err != nil {
			return err
		}
		s.enqueue(target, stageOnly, nil)
	}
	return nil
}

func (s *inputScanner) directives(path string, dir *lookupDir, mode trigraphMode) (*directives, error) {
	s.filesMu.RLock()
	cached := s.files[path]
	s.filesMu.RUnlock()
	if dir != nil && !dir.immutable {
		dir = nil
	}
	if dir != nil && cached.dir == dir && cached.mode == mode {
		// The directory identity was checked this scan, and this entry is not a link.
		return cached.file, nil
	}
	var stamp syscall.Stat_t
	if err := syscall.Stat(path, &stamp); err != nil {
		return nil, err
	}
	if stamp.Mode&syscall.S_IFMT != syscall.S_IFREG || stamp.Size > maxDirectiveFile {
		return nil, fmt.Errorf("unsupported include input: %s", path)
	}
	// Atime changes after reading; only compare fields that can affect the parse.
	stamp.Atim = syscall.Timespec{}
	if cached.file != nil && stamp == cached.stamp && cached.mode == mode {
		return cached.file, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxDirectiveFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDirectiveFile {
		return nil, errPreprocess
	}
	text := string(data)
	if mode != trigraphsOff && strings.Contains(text, "??") && trigraph.MatchString(text) {
		return nil, fmt.Errorf("trigraph: %w", errPreprocess)
	}
	parsed, err := parseDirectives(text)
	if err != nil {
		return nil, err
	}
	s.filesMu.Lock()
	if s.files == nil || len(s.files) >= maxDirectiveEntries {
		s.files = make(map[string]cachedDirectives)
	}
	s.files[path] = cachedDirectives{stamp, dir, parsed, mode}
	s.filesMu.Unlock()
	return parsed, nil
}

type includePlan struct {
	source     string
	language   string
	flags      []string
	pasteFlags []string
	pchFlags   []string
	forced     []string
	pchs       []string
	macros     []macroDef
}

func parseDefine(def, origin string) (macroDef, error) {
	name, body, ok := strings.Cut(def, "=")
	if !ok {
		body = "1"
	}
	if strings.Contains(body, "__has_") {
		return macroDef{}, fmt.Errorf("probe in %s macro %s: %w", origin, name, errPreprocess)
	}
	macro := defineMacro(name + " " + body)
	if !validMacroName(macro) {
		return macroDef{}, errPreprocess
	}
	return macro, nil
}

func planIncludes(j job) (includePlan, error) {
	opts := j.options
	p := includePlan{source: pathFrom(j.Dir, opts.source), language: opts.language,
		flags: opts.scanFlags, pchFlags: opts.pchFlags, forced: opts.forced, pchs: opts.pchs}
	for _, arg := range opts.cppFlags {
		if prefixed(arg, "-fpermissive", "-fno-permissive", "-fno-ms-") {
			p.pasteFlags = append(p.pasteFlags, arg)
		}
	}
	for _, def := range opts.defines {
		macro, err := parseDefine(def, "command-line")
		if err != nil {
			return p, err
		}
		p.macros = append(p.macros, macro)
	}
	if p.language == "" || p.language == "none" {
		switch filepath.Ext(p.source) {
		case ".c":
			p.language = "c"
			if strings.Contains(filepath.Base(j.Compiler), "++") {
				p.language = "c++"
			}
		case ".C", ".cc", ".cp", ".cpp", ".CPP", ".cxx", ".c++", ".CXX":
			p.language = "c++"
		case ".m":
			p.language = "objective-c"
		case ".mm", ".M":
			p.language = "objective-c++"
		case ".S", ".sx":
			return p, fmt.Errorf("assembly inputs may use assembler includes: %s", p.source)
		}
	}
	switch p.language {
	case "c", "c++", "objective-c", "objective-c++":
	default:
		return p, fmt.Errorf("unsupported source language: %s", p.source)
	}
	for _, entry := range j.Env {
		key, value, _ := strings.Cut(entry, "=")
		if prefixed(key, "NIX_CFLAGS_COMPILE", "NIX_CC_WRAPPER_TARGET_") {
			// The wrapper supplies its own paths to the probe. Keep its possible
			// macro definitions too; branch order does not matter to the union.
			fields := strings.Fields(value)
			for i := 0; i < len(fields); i++ {
				flag, def, _ := valueOption(fields[i])
				if flag == "-include" || flag == "-imacros" || flag == "-include-pch" || fields[i] == "-Xclang" || strings.HasPrefix(fields[i], "-Wp,") {
					return p, fmt.Errorf("unsupported wrapper option %s", fields[i])
				}
				if flag != "-D" {
					continue
				}
				if def == "" && i+1 < len(fields) {
					i++
					def = fields[i]
				}
				macro, err := parseDefine(def, "wrapper")
				if err != nil {
					return p, err
				}
				p.macros = append(p.macros, macro)
			}
		}
	}
	return p, nil
}

func prefixed(text string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

func pathFrom(dir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return dir + "/" + path
}

type trigraphMode uint8

const (
	trigraphsConservative trigraphMode = iota
	trigraphsOff
)

const trigraphProbe = "??=define CC_SERV_TRIGRAPH_PROBE 1"

type includeSearch struct {
	dirs        []string
	angle       int
	implicit    []string
	builtins    map[string]bool
	predefs     []macroDef
	observed    map[string]dirStamp
	trigraphs   trigraphMode
	gcc         bool
	prune       bool
	strictPaste bool
}

type dirStamp struct {
	dev, ino uint64
	kind     uint32
}

func stampDir(path string) dirStamp {
	var st syscall.Stat_t
	if syscall.Stat(path, &st) != nil {
		return dirStamp{}
	}
	return dirStamp{uint64(st.Dev), uint64(st.Ino), st.Mode & syscall.S_IFMT}
}

type searchEntry struct {
	ready chan struct{}
	value *includeSearch
	err   error
}

func (s *inputScanner) searchDirs(ctx context.Context, j job, p includePlan) (*includeSearch, error) {
	key := strings.Join([]string{j.Compiler, j.Toolchain, j.Dir, p.language,
		strings.Join(p.flags, "\x00"), "", strings.Join(p.pasteFlags, "\x00"), "", strings.Join(j.Env, "\x00")}, "\x00")
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		entry := s.search[key]
		if entry == nil {
			if s.search == nil || len(s.search) >= maxSearchEntries {
				s.search = make(map[string]*searchEntry)
			}
			entry = &searchEntry{ready: make(chan struct{})}
			s.search[key] = entry
			s.mu.Unlock()

			entry.value, entry.err = probeSearch(ctx, j, p)
			s.mu.Lock()
			if entry.err != nil && s.search[key] == entry {
				delete(s.search, key)
			}
			close(entry.ready)
			s.mu.Unlock()
			return entry.value, entry.err
		}
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-entry.ready:
		}
		if entry.err != nil {
			continue
		}
		valid := true
		for path, old := range entry.value.observed {
			if stampDir(path) != old {
				valid = false
				break
			}
		}
		if valid {
			return entry.value, nil
		}
		s.mu.Lock()
		if s.search[key] == entry {
			delete(s.search, key)
		}
		s.mu.Unlock()
	}
}

var entryMarker = regexp.MustCompile(`^# [0-9]+ ("(?:[^"\\]|\\.)+") 1(?: |$)`)

func probeSearch(ctx context.Context, j job, p includePlan) (*includeSearch, error) {
	// Ask the driver for its effective paths, including wrapper and environment flags.
	// Only stdin is preprocessed; the translation unit is never passed to the probe.
	ctx, cancel := context.WithTimeout(ctx, searchProbeTimeout)
	defer cancel()
	args := append(slices.Clone(p.flags), "-E", "-v", "-dD", "-Wno-trigraphs", "-x", p.language, "-")
	cmd := exec.CommandContext(ctx, j.Compiler, args...)
	cmd.Stdin = strings.NewReader(trigraphProbe + "\n")
	cmd.Dir, cmd.Env = j.Dir, append(slices.Clone(j.Env), "LC_ALL=C")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	out, err := runCompiler(ctx, cmd)
	if err != nil || out.Code != 0 || len(out.Stderr) >= maxDiagnostic || len(out.Stdout) >= maxDiagnostic {
		return nil, fmt.Errorf("query include search paths for %s", j.Compiler)
	}
	search, err := readSearch(j.Dir, string(out.Stderr), string(out.Stdout))
	if err != nil {
		return nil, err
	}
	if search.gcc || search.builtins["__clang__"] {
		search.strictPaste = strictPaste(ctx, j, p)
	}
	return search, nil
}

type pchInfo struct {
	inputs   []string
	macros   []macroDef
	observed map[string]syscall.Stat_t
}

type pchEntry struct {
	ready chan struct{}
	value *pchInfo
	err   error
}

func stampFile(path string) (syscall.Stat_t, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return syscall.Stat_t{}, err
	}
	st.Atim = syscall.Timespec{}
	return st, nil
}

func (s *inputScanner) pchInputs(ctx context.Context, j job, p includePlan, mode trigraphMode) (*pchInfo, error) {
	key := strings.Join([]string{j.Compiler, j.Toolchain, j.Dir, p.language, strconv.Itoa(int(mode)),
		strings.Join(p.pchFlags, "\x00"), "", strings.Join(j.Env, "\x00")}, "\x00")
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		entry := s.pch[key]
		if entry == nil {
			if s.pch == nil || len(s.pch) >= maxPCHEntries {
				s.pch = make(map[string]*pchEntry)
			}
			entry = &pchEntry{ready: make(chan struct{})}
			s.pch[key] = entry
			s.mu.Unlock()

			entry.value, entry.err = s.probePCH(ctx, j, p, mode)
			s.mu.Lock()
			if entry.err != nil && s.pch[key] == entry {
				delete(s.pch, key)
			}
			close(entry.ready)
			s.mu.Unlock()
			return entry.value, entry.err
		}
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-entry.ready:
		}
		if entry.err != nil {
			return nil, entry.err
		}
		valid := true
		for path, old := range entry.value.observed {
			cur, err := stampFile(path)
			if err != nil || cur != old {
				valid = false
				break
			}
		}
		if valid {
			return entry.value, nil
		}
		s.mu.Lock()
		if s.pch[key] == entry {
			delete(s.pch, key)
		}
		s.mu.Unlock()
	}
}

func (s *inputScanner) probePCH(ctx context.Context, j job, p includePlan, mode trigraphMode) (*pchInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, pchProbeTimeout)
	defer cancel()

	// Validate the PCH with the job's compile flags and collect every file Clang checks.
	deps, err := probePCHDeps(ctx, j, p)
	if err != nil {
		return nil, err
	}

	pchSet := make(map[string]bool)
	var allPaths []string
	var macros []macroDef
	seenMacros := make(map[macroDef]bool)
	addMacro := func(m macroDef) {
		if !seenMacros[m] {
			seenMacros[m] = true
			macros = append(macros, m)
		}
	}

	queue := slices.Clone(p.pchs)
	for len(queue) > 0 {
		raw := pathFrom(j.Dir, queue[0])
		queue = queue[1:]
		_, clean, err := checkParentPath(raw)
		if err != nil {
			return nil, err
		}
		if pchSet[clean] {
			continue
		}
		pchSet[clean] = true
		allPaths = append(allPaths, raw)

		imports, defines, err := probeModuleInfo(ctx, j, clean)
		if err != nil {
			return nil, err
		}
		queue = append(queue, imports...)
		for _, def := range defines {
			macro, err := parseDefine(def, "PCH")
			if err != nil {
				return nil, err
			}
			addMacro(macro)
		}
	}

	for _, dep := range deps {
		allPaths = append(allPaths, pathFrom(j.Dir, dep))
	}

	info := &pchInfo{observed: make(map[string]syscall.Stat_t)}
	seenClean := make(map[string]bool)
	for _, raw := range allPaths {
		_, clean, err := checkParentPath(raw)
		if err != nil {
			return nil, err
		}
		if seenClean[clean] {
			continue
		}
		seenClean[clean] = true

		if !within("/nix/store", clean) {
			st, err := stampFile(clean)
			if err != nil {
				return nil, err
			}
			info.observed[clean] = st
		}
		if !covered(systemRoots, clean) {
			info.inputs = append(info.inputs, raw)
		}
		if pchSet[clean] {
			continue
		}
		parsed, err := s.directives(clean, nil, mode)
		if err != nil {
			return nil, err
		}
		for _, m := range parsed.macros {
			addMacro(m)
		}
	}
	info.macros = macros
	return info, nil
}

func probePCHDeps(ctx context.Context, j job, p includePlan) ([]string, error) {
	dir, err := os.MkdirTemp("", "cc-serv-pch-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	depfile := filepath.Join(dir, "pch.d")
	args := append(slices.Clone(p.pchFlags), "-Qunused-arguments", "-fsyntax-only",
		"-Xclang", "-module-file-deps", "-MD", "-MF", depfile, "-MT", "probe", "-x", p.language, "-")
	cmd := exec.CommandContext(ctx, j.Compiler, args...)
	cmd.Stdin = strings.NewReader("")
	cmd.Dir, cmd.Env = j.Dir, append(slices.Clone(j.Env), "LC_ALL=C")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	out, err := runCompiler(ctx, cmd)
	if err != nil || out.Code != 0 {
		return nil, fmt.Errorf("probe PCH dependencies: %s", strings.TrimSpace(string(out.Stderr)))
	}
	data, err := os.ReadFile(depfile)
	if err != nil {
		return nil, err
	}
	return parseDepfile(data)
}

func probeModuleInfo(ctx context.Context, j job, pch string) ([]string, []string, error) {
	args := []string{"-Qunused-arguments", "-fsyntax-only", "-Xclang", "-module-file-info", pch}
	cmd := exec.CommandContext(ctx, j.Compiler, args...)
	cmd.Dir, cmd.Env = j.Dir, append(slices.Clone(j.Env), "LC_ALL=C")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	out, err := runCompiler(ctx, cmd)
	if err != nil || out.Code != 0 || len(out.Stdout) >= maxDiagnostic {
		return nil, nil, fmt.Errorf("inspect PCH %s: %s", pch, strings.TrimSpace(string(out.Stderr)))
	}
	return parseModuleInfo(string(out.Stdout))
}

func parseModuleInfo(text string) ([]string, []string, error) {
	var imports, defines []string
	inMacros := false
	macroIndent := 0
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if inMacros {
			if indent > macroIndent {
				if def, ok := strings.CutPrefix(trimmed, "-D"); ok {
					defines = append(defines, def)
				}
				continue
			}
			inMacros = false
		}
		if trimmed == "Predefined macros:" {
			inMacros = true
			macroIndent = indent
			continue
		}
		if rest, ok := strings.CutPrefix(trimmed, "Imports module '"); ok {
			name, path, ok := strings.Cut(rest, "': ")
			if !ok {
				return nil, nil, fmt.Errorf("invalid module import: %s", trimmed)
			}
			if name != "" {
				return nil, nil, fmt.Errorf("clang module import %q is not supported", name)
			}
			imports = append(imports, path)
		}
	}
	return imports, defines, nil
}

func parseDepfile(data []byte) ([]string, error) {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	i := 0
	for i < len(text) && text[i] != ':' {
		if text[i] == '\\' && i+1 < len(text) {
			i += 2
			continue
		}
		i++
	}
	if i == len(text) {
		return nil, errors.New("missing target separator in PCH depfile")
	}
	i++

	var deps []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			deps = append(deps, cur.String())
			cur.Reset()
		}
	}

	for i < len(text) {
		ch := text[i]
		if ch == ' ' || ch == '\t' || ch == '\n' {
			flush()
			i++
			continue
		}
		if ch == '$' && i+1 < len(text) && text[i+1] == '$' {
			cur.WriteByte('$')
			i += 2
			continue
		}
		if ch != '\\' {
			cur.WriteByte(ch)
			i++
			continue
		}
		start := i
		for i < len(text) && text[i] == '\\' {
			i++
		}
		slashes := i - start
		if i == len(text) {
			cur.WriteString(text[start:i])
			break
		}
		next := text[i]
		switch next {
		case '\n':
			for range slashes - 1 {
				cur.WriteByte('\\')
			}
			flush()
			i++
		case ' ', '\t', '#':
			for range slashes / 2 {
				cur.WriteByte('\\')
			}
			if slashes%2 == 1 {
				cur.WriteByte(next)
				i++
			} else {
				flush()
				if next == ' ' || next == '\t' {
					i++
				}
			}
		default:
			cur.WriteString(text[start:i])
		}
	}
	flush()
	if len(deps) == 0 {
		return nil, errors.New("empty PCH depfile")
	}
	return deps, nil
}

func strictPaste(ctx context.Context, j job, p includePlan) bool {
	// Some compatibility modes recover from invalid pastes. Discard a
	// replacement only when both parenthesis/identifier orders are fatal.
	args := append(slices.Clone(p.flags), p.pasteFlags...)
	args = append(args, "-Wno-invalid-token-paste", "-fdiagnostics-show-option", "-E", "-x", p.language, "-")
	cmd := exec.CommandContext(ctx, j.Compiler, args...)
	cmd.Stdin = strings.NewReader(`#undef CC_SERV_BAD_L
#undef CC_SERV_BAD_R
#define CC_SERV_BAD_L ccserv_paste_left ## (
#define CC_SERV_BAD_R ) ## ccserv_paste_right
CC_SERV_BAD_L
CC_SERV_BAD_R
`)
	cmd.Dir, cmd.Env = j.Dir, append(slices.Clone(j.Env), "LC_ALL=C")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	out, err := runCompiler(ctx, cmd)
	if err != nil || out.Code == 0 {
		return false
	}
	var left, right bool
	for _, line := range strings.Split(string(out.Stderr), "\n") {
		_, msg, ok := strings.Cut(line, ": error: ")
		if !ok || strings.Contains(msg, "[-W") || !strings.Contains(msg, "invalid preprocessing token") &&
			!strings.Contains(msg, "does not give a valid preprocessing token") {
			continue
		}
		left = left || strings.Contains(msg, "ccserv_paste_left")
		right = right || strings.Contains(msg, "ccserv_paste_right")
	}
	return left && right
}

func readSearch(dir, stderr, stdout string) (*includeSearch, error) {
	type searchState uint8
	const (
		searchPreamble searchState = iota
		searchQuote
		searchAngle
		searchDone
	)

	s := &includeSearch{observed: make(map[string]dirStamp), builtins: make(map[string]bool)}
	state := searchPreamble
	for _, raw := range strings.Split(stderr, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "COLLECT_GCC=") {
			s.gcc = true
		}
		switch line {
		case `#include "..." search starts here:`:
			state = searchQuote
		case `#include <...> search starts here:`:
			s.angle, state = len(s.dirs), searchAngle
		case "End of search list.":
			state = searchDone
		default:
			if state == searchQuote || state == searchAngle {
				if strings.HasSuffix(raw, " (framework directory)") {
					return nil, fmt.Errorf("framework include paths are not supported")
				}
				path := pathFrom(dir, strings.TrimPrefix(raw, " "))
				stamp := stampDir(path)
				if stamp.kind != syscall.S_IFDIR {
					return nil, fmt.Errorf("include search path is not a directory: %s", path)
				}
				s.dirs = append(s.dirs, path)
				s.observed[path] = stamp
				continue
			}
			for _, prefix := range []string{`ignoring nonexistent directory "`, `ignoring duplicate directory "`} {
				if path, ok := strings.CutPrefix(line, prefix); ok && strings.HasSuffix(path, `"`) {
					path = pathFrom(dir, strings.TrimSuffix(path, `"`))
					s.observed[path] = stampDir(path)
				}
			}
		}
	}
	if state != searchDone {
		return nil, fmt.Errorf("compiler did not report include search paths")
	}
	for _, line := range strings.Split(stdout, "\n") {
		if line == trigraphProbe {
			s.trigraphs = trigraphsOff
			continue
		}
		if body, ok := strings.CutPrefix(line, "#define "); ok {
			def := defineMacro(body)
			if !validMacroName(def) {
				return nil, errPreprocess
			}
			s.builtins[def.name] = true
			s.predefs = append(s.predefs, def)
			continue
		}
		if m := entryMarker.FindStringSubmatch(line); m != nil {
			path, err := strconv.Unquote(m[1])
			if err != nil {
				return nil, fmt.Errorf("invalid compiler include marker: %s", m[1])
			}
			if !strings.HasPrefix(path, "<") {
				path = pathFrom(dir, path)
				if _, err := os.Stat(path); err != nil {
					return nil, err
				}
				s.implicit = append(s.implicit, path)
				s.observed[path] = stampDir(path)
			}
		}
	}
	s.gcc = s.gcc && s.builtins["__GNUC__"] && !s.builtins["__clang__"]
	// Only prune in modes where the lexer assumptions hold.
	s.prune = (s.gcc || s.builtins["__clang__"]) && s.builtins["__cpp_raw_strings"] && s.builtins["__cpp_digit_separators"]
	return s, nil
}

type directives struct {
	conditions []probeTest
	includes   []include
	macros     []macroDef
	defGates   []*guard
	stack      []branch
	gate       *guard
}

type macroDef struct{ name, raw string }

type macroKind uint8

const (
	objectMacro macroKind = iota
	functionMacro
)

type macroBody struct {
	text string
	kind macroKind
}

var lineSplice = regexp.MustCompile(`\\[\t\v\f ]*\n`)
var trigraph = regexp.MustCompile(`\?\?[=/()'<!>\-]`)

func parseDirectives(text string) (*directives, error) {
	text = strings.TrimPrefix(text, "\uFEFF")
	if strings.IndexByte(text, 0) >= 0 {
		return nil, fmt.Errorf("NUL bytes are not supported by the include scanner")
	}
	original := strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	text, splices := spliceText(original)
	var result directives
	var line strings.Builder
	for i := 0; i < len(text); {
		tail := text[i:]
		switch {
		case tail[0] == '\n':
			if err := result.parseLine(line.String()); err != nil {
				return nil, err
			}
			line.Reset()
			i++
		case strings.HasPrefix(tail, "//"):
			n := strings.IndexByte(tail, '\n')
			if n < 0 {
				i = len(text)
				continue
			}
			i += n
		case strings.HasPrefix(tail, "/*"):
			n := strings.Index(tail[2:], "*/")
			if n < 0 {
				return nil, fmt.Errorf("unterminated comment")
			}
			line.WriteByte(' ')
			i += n + 4
		case strings.HasPrefix(tail, `R"`) && rawPrefix(text[:i]):
			prefix := i
			for prefix > 0 && identChar(text[prefix-1]) {
				prefix--
			}
			if prefix > 0 && (text[prefix-1] == '$' || text[prefix-1] >= 128) {
				return nil, fmt.Errorf("ambiguous raw string prefix: %w", errPreprocess)
			}
			// C++ reverts line splices inside raw string literals.
			start := splices.original(i+1) + 1
			delim, body, ok := strings.Cut(original[start:], "(")
			if !ok || len(delim) > 16 || strings.ContainsAny(delim, " \\)\t\v\f\n") {
				return nil, fmt.Errorf("invalid raw string delimiter")
			}
			end := ")" + delim + `"`
			n := strings.Index(body, end)
			if n < 0 {
				return nil, fmt.Errorf("unterminated raw string")
			}
			line.WriteString(`"raw string"`)
			i = splices.logical(start + len(delim) + 1 + n + len(end))
		case (tail[0] == '<' || tail[0] == '"') && headerStart(line.String()):
			end := tail[0]
			if end == '<' {
				end = '>'
			}
			n := literalEnd(tail, end, headerLiteral)
			line.WriteString(tail[:n])
			i += n
		case tail[0] == '"' || (tail[0] == '\'' && !digitSeparator(text, i)):
			n := literalEnd(tail, tail[0], stringLiteral)
			line.WriteString(tail[:n])
			i += n
		default:
			line.WriteByte(tail[0])
			i++
		}
	}
	if err := result.parseLine(line.String()); err != nil {
		return nil, err
	}
	return &result, nil
}

type splicePoint struct{ end, at, removed int }

type splicePoints []splicePoint

func spliceText(text string) (string, splicePoints) {
	if !strings.Contains(text, "\\") {
		return text, nil
	}
	var points splicePoints
	var out strings.Builder
	end := 0
	for _, span := range lineSplice.FindAllStringIndex(text, -1) {
		out.WriteString(text[end:span[0]])
		end = span[1]
		points = append(points, splicePoint{end, out.Len(), end - out.Len()})
	}
	if end == 0 {
		return text, nil
	}
	out.WriteString(text[end:])
	return out.String(), points
}

func (p splicePoints) original(at int) int {
	if i := sort.Search(len(p), func(i int) bool { return p[i].at > at }); i > 0 {
		return at + p[i-1].removed
	}
	return at
}

func (p splicePoints) logical(at int) int {
	if i := sort.Search(len(p), func(i int) bool { return p[i].end > at }); i > 0 {
		return at - p[i-1].removed
	}
	return at
}

func rawPrefix(prefix string) bool {
	for i := len(prefix) - 1; i >= 0; i-- {
		if !identChar(prefix[i]) {
			prefix = prefix[i+1:]
			break
		}
	}
	return prefix == "" || prefix == "u" || prefix == "U" || prefix == "L" || prefix == "u8"
}

func digitSeparator(text string, i int) bool {
	if i == 0 || i+1 == len(text) || !identChar(text[i-1]) || !identChar(text[i+1]) {
		return false
	}
	for i--; i > 0 && identChar(text[i-1]); i-- {
	}
	return text[i] >= '0' && text[i] <= '9'
}

type literalKind uint8

const (
	headerLiteral literalKind = iota
	stringLiteral
)

func literalEnd(text string, end byte, kind literalKind) int {
	for i := 1; i < len(text); i++ {
		if text[i] == '\n' {
			return i
		}
		if text[i] == end {
			return i + 1
		}
		if kind == stringLiteral && text[i] == '\\' && i+1 < len(text) && text[i+1] != '\n' {
			i++
		}
	}
	return len(text)
}

func headerStart(line string) bool {
	name, rest := directive(line)
	if name == "if" || name == "elif" || name == "define" {
		if before, ok := strings.CutSuffix(rest, "("); ok {
			before = strings.TrimRight(before, " \t\v\f")
			return strings.HasSuffix(before, "__has_include") || strings.HasSuffix(before, "__has_include_next")
		}
	}
	return rest == "" && (name == "include" || name == "include_next" || name == "import")
}

func directive(line string) (string, string) {
	line = trimSpace(line)
	if rest, ok := strings.CutPrefix(line, "#"); ok {
		return ident(trimSpace(rest))
	}
	if rest, ok := strings.CutPrefix(line, "%:"); ok {
		return ident(trimSpace(rest))
	}
	return "", ""
}

func (d *directives) parseLine(line string) error {
	name, body := directive(line)
	switch name {
	case "include", "include_next", "import":
		d.includes = append(d.includes, include{expr: body, next: name == "include_next", gate: d.gate})
	case "embed":
		return fmt.Errorf("#embed is not supported by the include scanner")
	case "pragma":
		family, args := ident(body)
		kind, _ := ident(args)
		if family == "GCC" && kind == "pch_preprocess" {
			d.includes = append(d.includes, include{opaque: true, gate: d.gate})
		}
	case "define":
		def := defineMacro(body)
		if !validMacroName(def) {
			return errPreprocess
		}
		d.macros = append(d.macros, def)
		d.defGates = append(d.defGates, d.gate)
	case "if", "ifdef", "ifndef":
		if err := d.addProbes(body, name); err != nil {
			return err
		}
		yes, no := condition(name, body)
		d.stack = append(d.stack, branch{outer: d.gate, otherwise: no})
		d.gate = and(d.gate, yes)
	case "elif", "elifdef", "elifndef", "else", "endif":
		if len(d.stack) == 0 {
			return errPreprocess
		}
		i := len(d.stack) - 1
		frame := &d.stack[i]
		d.gate = frame.outer
		if name == "endif" {
			d.stack = d.stack[:i]
			break
		}
		d.gate = and(d.gate, frame.otherwise)
		if name == "else" {
			break
		}
		if err := d.addProbes(body, name); err != nil {
			return err
		}
		yes, no := condition(name, body)
		d.gate = and(d.gate, yes)
		frame.otherwise = and(frame.otherwise, no)
	}
	return nil
}

type branch struct{ outer, otherwise *guard }
type guard struct {
	name        string
	left, right *guard
}

func and(l, r *guard) *guard {
	if l == nil {
		return r
	}
	if r == nil {
		return l
	}
	return &guard{left: l, right: r}
}

func (g *guard) may(s *includeScan) bool {
	if g == nil {
		return true
	}
	if g.name != "" {
		// The probe omits some optimization flags and frontend operators.
		return s.defined[g.name] || s.search.builtins[g.name] || reservedMacro(g.name)
	}
	return g.left.may(s) && g.right.may(s)
}

func reservedMacro(name string) bool {
	return strings.HasPrefix(name, "_") || strings.Contains(name, "__")
}

var definedTerm = regexp.MustCompile(`^defined(?:[ \t\v\f]*\([ \t\v\f]*([A-Za-z_][A-Za-z_0-9]*)[ \t\v\f]*\)|[ \t\v\f]+([A-Za-z_][A-Za-z_0-9]*))`)

func condition(kind, text string) (yes, no *guard) {
	switch kind {
	case "ifdef", "elifdef", "ifndef", "elifndef":
		name, tail := ident(text)
		if name == "" || tail != "" {
			return nil, nil
		}
		if kind == "ifndef" || kind == "elifndef" {
			return nil, &guard{name: name}
		}
		return &guard{name: name}, nil
	}
	text, negative := strings.CutPrefix(text, "!")
	text = trimSpace(text)
	m := definedTerm.FindStringSubmatch(text)
	if m == nil || trimSpace(text[len(m[0]):]) != "" {
		return nil, nil
	}
	g := &guard{name: m[1] + m[2]}
	if negative {
		return nil, g
	}
	return g, nil
}

func defineMacro(body string) macroDef {
	name, tail := rawIdent(body)
	return macroDef{name, tail}
}

func validMacroName(def macroDef) bool {
	return def.name != "" && (def.raw == "" || strings.ContainsRune("( \t\v\f", rune(def.raw[0])))
}

func (d *directives) addProbes(text, directive string) error {
	if directive != "if" && directive != "elif" {
		return nil
	}
	var rest strings.Builder
	depth, callDepth := 0, 0
	wordBefore := false
	for i, last := 0, 0; ; {
		if i >= len(text) {
			rest.WriteString(text[last:])
			break
		}
		if text[i] == '"' || text[i] == '\'' && !digitSeparator(text, i) {
			wordBefore = false
			i += literalEnd(text[i:], text[i], stringLiteral)
			continue
		}
		if !identChar(text[i]) {
			switch text[i] {
			case '(':
				depth++
				if wordBefore && callDepth == 0 {
					callDepth = depth
				}
			case ')':
				if depth == callDepth {
					callDepth = 0
				}
				depth--
			}
			if trimSpace(text[i:i+1]) != "" {
				// A macro call can expand to the callee of a second group.
				wordBefore = text[i] == ')'
			}
			i++
			continue
		}
		start := i
		name, tail := rawIdent(text[i:])
		i += len(name)
		wordBefore = true
		if callDepth != 0 {
			continue
		}
		switch name {
		case "defined":
			arg := trimSpace(tail)
			if body, paren := strings.CutPrefix(arg, "("); paren {
				word, end := ident(trimSpace(body))
				if word == "" || !strings.HasPrefix(end, ")") {
					continue
				}
				i = len(text) - len(end) + 1
			} else if word, end := rawIdent(arg); word != "" {
				i = len(text) - len(end)
			} else {
				continue
			}
		case "__has_include", "__has_include_next":
			arg, ok := strings.CutPrefix(trimSpace(tail), "(")
			if !ok {
				continue // Reachable aliases are examined after discovery.
			}
			value, n := probeArg(arg)
			if n == 0 {
				return fmt.Errorf("invalid %s probe: %w", name, errPreprocess)
			}
			i = len(text) - len(arg) + n
			d.includes = append(d.includes, include{expr: value, next: name == "__has_include_next", probe: true, gate: d.gate})
		case "__has_embed":
			return fmt.Errorf("__has_embed is not supported by the include scanner")
		default:
			continue
		}
		wordBefore = false
		rest.WriteString(text[last:start])
		rest.WriteByte(' ')
		last = i
	}
	d.conditions = append(d.conditions, probeTest{rest.String(), d.gate})
	return nil
}

func probeArg(arg string) (string, int) {
	depth := 1
	start := len(arg) - len(strings.TrimLeft(arg, " \t\v\f"))
	for i := start; i < len(arg); i++ {
		switch arg[i] {
		case '"':
			kind := stringLiteral
			if i == start {
				kind = headerLiteral
			}
			i += literalEnd(arg[i:], '"', kind) - 1
		case '<':
			if i == start {
				i += literalEnd(arg[i:], '>', headerLiteral) - 1
			}
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return trimSpace(arg[:i]), i + 1
			}
		}
	}
	return "", 0
}

var probeNames = [...]string{"__has_include", "__has_include_next", "__has_embed", "_Pragma", "__pragma"}

type probeTest struct {
	expr string
	gate *guard
}

type probeUse struct {
	file string
	probeTest
}

type probeRef struct{ file, name string }

type probeAudit struct {
	scan  *includeScan
	defs  map[string]map[string]bool
	seen  map[string]bool
	paste probeRef
	atoms map[string]bool
	queue []probeRef
}

func (s *includeScan) auditProbes() error {
	if len(s.probeUses) == 0 {
		return nil
	}
	if !s.search.gcc && !s.search.builtins["__clang__"] {
		return errPreprocess
	}
	a := probeAudit{scan: s, defs: make(map[string]map[string]bool), seen: make(map[string]bool), atoms: make(map[string]bool)}
	// Dynamic builtins such as __LINE__ can contribute digits to a paste.
	for c := byte('0'); c <= '9'; c++ {
		a.atoms[string(c)] = true
	}
	a.index(s.search.predefs)
	for _, defs := range s.defs {
		a.index(defs)
	}
	if a.defs["defined"] != nil {
		return errPreprocess
	}
	for _, name := range probeNames {
		a.add(s.probeUses[0].file, name)
	}
	for _, use := range s.probeUses {
		if s.search.prune && !use.gate.may(s) {
			continue
		}
		if err := a.check(use.file, "conditional", use.expr, nil); err != nil {
			return err
		}
	}
	return a.close()
}

func (a *probeAudit) close() error {
	for {
		for len(a.queue) > 0 {
			use := a.queue[0]
			a.queue = a.queue[1:]
			if err := a.checkMacro(use); err != nil {
				return err
			}
		}
		if a.paste.name == "" {
			return nil
		}

		// Overapproximate pasting: any reachable tokens may be concatenated,
		// even if they came from different calls. Follow any new macro names.
		for _, name := range probeNames {
			if a.composable(name) {
				return fmt.Errorf("can paste %s in %s via %s: %w", name, a.paste.file, a.paste.name, errPreprocess)
			}
		}
		index := 0
		for name := range a.defs {
			index++
			if index%256 == 0 {
				if err := a.scan.spend(); err != nil {
					return err
				}
			}
			if !a.seen[name] && a.composable(name) {
				a.add(a.paste.file, name)
			}
		}
		if len(a.queue) == 0 {
			return nil
		}
	}
}

func (a *probeAudit) index(defs []macroDef) {
	for _, def := range defs {
		if a.defs[def.name] == nil {
			a.defs[def.name] = make(map[string]bool)
		}
		a.defs[def.name][def.raw] = true
	}
}

func (a *probeAudit) composable(name string) bool {
	var ends [128]bool
	if len(name) >= len(ends) {
		return true
	}
	ends[0] = true
	for i := range len(name) {
		if !ends[i] {
			continue
		}
		for j := i + 1; j <= len(name); j++ {
			if a.atoms[name[i:j]] {
				ends[j] = true
			}
		}
	}
	return ends[len(name)]
}

func (a *probeAudit) add(file, name string) {
	if a.defs[name] != nil && !a.seen[name] {
		a.seen[name] = true
		a.queue = append(a.queue, probeRef{file, name})
	}
}

func (a *probeAudit) checkMacro(use probeRef) error {
	for raw := range a.defs[use.name] {
		var params map[string]bool
		if strings.HasPrefix(raw, "(") {
			list, body, ok := strings.Cut(raw[1:], ")")
			if !ok {
				return errPreprocess
			}
			params = map[string]bool{"__VA_ARGS__": true}
			for _, name := range identifiers(list) {
				params[name] = true
			}
			raw = body
		}
		if err := a.check(use.file, use.name, raw, params); err != nil {
			return err
		}
	}
	return nil
}

func (a *probeAudit) check(file, from, text string, params map[string]bool) error {
	text = trimSpace(text)
	if text == "" {
		return nil
	}
	if err := a.scan.spend(); err != nil {
		return err
	}
	// An angle probe uses the same search path wherever the macro expands.
	if name, tail := ident(text); name == "__has_include" && from != "conditional" && params == nil {
		if arg, ok := strings.CutPrefix(tail, "("); ok {
			value, n := probeArg(arg)
			if path, kind := headerName(value); n != 0 && trimSpace(arg[n:]) == "" && path != "" && kind == angleInclude {
				a.scan.macroUnion()
				return a.scan.expand(pendingInclude{file, include{expr: value, probe: true}}, value, 0)
			}
		}
	}
	tokens := probeTokens(text)
	if tokens == nil {
		return errPreprocess
	}
	depth := 0
	for _, tok := range tokens {
		switch tok {
		case "(":
			depth++
		case ")":
			depth--
			if depth < 0 {
				return fmt.Errorf("unbalanced macro in %s via %s: %w", file, from, errPreprocess)
			}
		case "##", "%:%:":
			a.paste = probeRef{file, from}
		}
		if tok == `\` || tok == "$" || tok[0] >= 128 {
			return fmt.Errorf("unsupported token in %s via %s: %w", file, from, errPreprocess)
		}
		if !identChar(tok[0]) || params[tok] {
			continue
		}
		if slices.Contains(probeNames[:], tok) {
			return fmt.Errorf("probe in %s via %s: %s: %w", file, from, tok, errPreprocess)
		}
		a.atoms[tok] = true
		a.add(file, tok)
	}
	// An open macro call could consume an otherwise direct `defined` or probe.
	if depth != 0 {
		return fmt.Errorf("unbalanced macro in %s via %s: %w", file, from, errPreprocess)
	}
	return nil
}

func probeTokens(text string) []string {
	var tokens []string
	for i := 0; i < len(text); {
		if len(tokens) >= 4096 {
			return nil
		}
		tail := text[i:]
		if trimSpace(text[i:i+1]) == "" {
			i++
			continue
		}
		if text[i] == '"' || text[i] == '\'' && !digitSeparator(text, i) {
			tokens = append(tokens, "\"")
			i += literalEnd(tail, text[i], stringLiteral)
			continue
		}
		if name, _ := rawIdent(tail); name != "" {
			tokens = append(tokens, name)
			i += len(name)
			continue
		}
		if strings.HasPrefix(tail, "%:%:") {
			tokens = append(tokens, "%:%:")
			i += 4
			continue
		}
		if strings.HasPrefix(tail, "##") {
			tokens = append(tokens, "##")
			i += 2
			continue
		}
		tokens = append(tokens, text[i:i+1])
		i++
	}
	return tokens
}

type includeKind uint8

const (
	angleInclude includeKind = iota
	quotedInclude
)

func headerName(expr string) (string, includeKind) {
	if len(expr) >= 3 {
		switch {
		case expr[0] == '"' && strings.IndexByte(expr[1:], '"') == len(expr)-2:
			return expr[1 : len(expr)-1], quotedInclude
		case expr[0] == '<' && strings.IndexByte(expr[1:], '>') == len(expr)-2:
			return expr[1 : len(expr)-1], angleInclude
		}
	}
	return "", angleInclude
}

func trimSpace(text string) string { return strings.Trim(text, " \t\v\f") }

func ident(text string) (string, string) {
	name, tail := rawIdent(text)
	return name, trimSpace(tail)
}

func rawIdent(text string) (string, string) {
	i := 0
	for i < len(text) && identChar(text[i]) {
		i++
	}
	return text[:i], text[i:]
}

func identChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

func identifiers(text string) []string {
	var names []string
	for len(text) > 0 {
		if name, rest := rawIdent(text); name != "" {
			names = append(names, name)
			text = rest
		} else {
			text = text[1:]
		}
	}
	return names
}
