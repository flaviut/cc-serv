package main

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const maxSnapshot = 1 << 30
const maxManifest = 16 << 20
const snapshotEntryOverhead = 1024
const maxHashEntries = 16384
const bindCacheThreshold = 1 << 20

const (
	kindFile byte = '0'
	kindLink byte = '2'
	kindDir  byte = '5'
)

type snapshotEntry struct {
	Path string    `json:"p"`
	Kind byte      `json:"k"`
	Link string    `json:"l,omitempty"`
	Hash string    `json:"h,omitempty"`
	Size int64     `json:"s,omitempty"`
	Mode int64     `json:"m,omitempty"`
	Time time.Time `json:"t"`
}

type snapshot struct {
	manifest []byte
	byHash   map[string][]snapshotEntry
}

func newSnapshot(entries []snapshotEntry) (*snapshot, error) {
	manifest, err := encodeManifest(entries)
	if err != nil {
		return nil, err
	}
	s := &snapshot{manifest: manifest, byHash: make(map[string][]snapshotEntry)}
	for _, e := range entries {
		if e.Kind == kindFile {
			s.byHash[e.Hash] = append(s.byHash[e.Hash], e)
		}
	}
	return s, nil
}

type cachedHash struct {
	stamp syscall.Stat_t
	hash  string
	size  int64
}

type fileHashes struct {
	mu      sync.RWMutex
	entries map[string]cachedHash
}

func (h *fileHashes) get(path string, stamp syscall.Stat_t) (string, int64, bool) {
	h.mu.RLock()
	entry, ok := h.entries[path]
	h.mu.RUnlock()
	if !ok || entry.stamp != stamp {
		return "", 0, false
	}
	return entry.hash, entry.size, true
}

func (h *fileHashes) put(path string, stamp syscall.Stat_t, hash string, size int64) {
	h.mu.Lock()
	if h.entries == nil || len(h.entries) >= maxHashEntries {
		h.entries = make(map[string]cachedHash)
	}
	h.entries[path] = cachedHash{stamp: stamp, hash: hash, size: size}
	h.mu.Unlock()
}

func hashFile(ctx context.Context, path string, info os.FileInfo, limit int64, hashes *fileHashes) (string, int64, error) {
	if info.Size() > limit {
		return "", 0, errors.New("snapshot exceeds 1 GiB")
	}
	st, hasStat := info.Sys().(*syscall.Stat_t)
	var stamp syscall.Stat_t
	if hasStat {
		stamp = *st
		stamp.Atim = syscall.Timespec{}
		if hashes != nil {
			if digest, size, ok := hashes.get(path, stamp); ok && size <= limit {
				return digest, size, nil
			}
		}
	}

	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	hash := sha256.New()
	n, copyErr := copyData(ctx, hash, io.LimitReader(f, limit+1))
	after, statErr := f.Stat()
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return "", 0, err
	}
	if n > limit {
		return "", 0, errors.New("snapshot exceeds 1 GiB")
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if hashes != nil && hasStat && statErr == nil {
		if afterSt, ok := after.Sys().(*syscall.Stat_t); ok {
			cur := *afterSt
			cur.Atim = syscall.Timespec{}
			if cur == stamp {
				hashes.put(path, stamp, digest, n)
			}
		}
	}
	return digest, n, nil
}

func scanSnapshot(ctx context.Context, j job, scanner *inputScanner, hashes *fileHashes) ([]snapshotEntry, error) {
	paths, err := scanner.inputs(ctx, j)
	if err != nil {
		return nil, err
	}
	return snapshotEntries(ctx, j, paths, hashes)
}

func snapshotEntries(ctx context.Context, j job, paths []string, hashes *fileHashes) ([]snapshotEntry, error) {
	paths = append(paths, j.Roots...)
	paths = append(paths, j.Dir)
	for _, output := range j.Outputs {
		paths = append(paths, filepath.Dir(output))
	}

	var entries []snapshotEntry
	var total int64
	resolved := make(map[string]string)
	var add func(string) (string, error)
	add = func(path string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if covered(systemRoots, path) {
			return path, nil
		}
		if !covered(j.Roots, path) {
			return "", fmt.Errorf("path outside snapshot: %s (add daemon -root)", path)
		}
		if target, ok := resolved[path]; ok {
			return target, nil
		}

		// Preserve symlinked include paths without entries beneath a symlink.
		original := path
		parent := filepath.Dir(path)
		if covered(j.Roots, parent) {
			parent, err := add(parent)
			if err != nil {
				return "", err
			}
			path = filepath.Join(parent, filepath.Base(path))
			if path != original {
				target, err := add(path)
				resolved[original] = target
				return target, err
			}
		}
		info, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		e := snapshotEntry{Path: path, Time: info.ModTime(), Mode: int64(info.Mode().Perm())}
		target := path
		switch {
		case info.IsDir():
			e.Kind = kindDir
		case info.Mode().IsRegular():
			e.Kind = kindFile
			digest, n, err := hashFile(ctx, path, info, maxSnapshot-total, hashes)
			if err != nil {
				return "", err
			}
			e.Size = n
			total += n
			e.Hash = digest
		case info.Mode()&os.ModeSymlink != 0:
			e.Kind = kindLink
			e.Link, err = os.Readlink(path)
			if err != nil {
				return "", err
			}
			target, err = filepath.EvalSymlinks(path)
			if err != nil {
				return "", err
			}
			if _, err := add(target); err != nil {
				return "", err
			}
		default:
			return "", fmt.Errorf("unsupported compiler input: %s", path)
		}
		total += snapshotEntryOverhead
		if total > maxSnapshot {
			return "", errors.New("snapshot exceeds 1 GiB")
		}
		resolved[original] = target
		entries = append(entries, e)
		return target, nil
	}
	for _, path := range paths {
		if _, err := add(path); err != nil {
			return nil, err
		}
	}
	sort.Slice(entries, func(i, k int) bool { return entries[i].Path < entries[k].Path })
	return entries, nil
}

func (s *snapshot) write(ctx context.Context, dst io.Writer, files []string) error {
	gz, _ := gzip.NewWriterLevel(dst, gzip.BestSpeed)
	seen := make(map[string]bool)
	for _, hash := range files {
		group := s.byHash[hash]
		if len(group) == 0 || seen[hash] {
			return errors.New("worker requested an unknown or duplicate file")
		}
		seen[hash] = true
		if err := sendFile(ctx, gz, group[0]); err != nil {
			return err
		}
		for _, e := range group[1:] {
			if err := sendFile(ctx, io.Discard, e); err != nil {
				return err
			}
		}
	}
	return gz.Close()
}

func sendFile(ctx context.Context, dst io.Writer, e snapshotEntry) error {
	f, err := os.OpenFile(e.Path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != e.Size {
		return fmt.Errorf("snapshot input changed: %s", e.Path)
	}

	hash := sha256.New()
	n, err := copyData(ctx, io.MultiWriter(dst, hash), io.LimitReader(f, e.Size+1))
	if err != nil {
		return err
	}
	if n != e.Size || hex.EncodeToString(hash.Sum(nil)) != e.Hash {
		return fmt.Errorf("snapshot input changed: %s", e.Path)
	}
	return nil
}

func encodeManifest(entries []snapshotEntry) ([]byte, error) {
	data, err := json.Marshal(entries)
	if err != nil {
		return nil, err
	}
	if len(data) > maxManifest {
		return nil, errors.New("snapshot manifest exceeds 16 MiB")
	}
	var buf bytes.Buffer
	buf.Write(make([]byte, 4))
	gz, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if _, err := gz.Write(data); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	binary.BigEndian.PutUint32(buf.Bytes(), uint32(buf.Len()-4))
	return buf.Bytes(), nil
}

func readManifest(src io.Reader, j job) ([]snapshotEntry, error) {
	var size uint32
	if err := binary.Read(src, binary.BigEndian, &size); err != nil {
		return nil, err
	}
	if size > maxManifest {
		return nil, errors.New("snapshot manifest exceeds 16 MiB")
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(src, data); err != nil {
		return nil, err
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	data, err = io.ReadAll(io.LimitReader(gz, maxManifest+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxManifest {
		return nil, errors.New("snapshot manifest exceeds 16 MiB")
	}
	var entries []snapshotEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	paths := make(map[string]byte)
	sizes := make(map[string]int64)
	var total int64
	for _, e := range entries {
		if !filepath.IsAbs(e.Path) || filepath.Clean(e.Path) != e.Path || !covered(j.Roots, e.Path) || paths[e.Path] != 0 {
			return nil, fmt.Errorf("invalid snapshot path %q", e.Path)
		}
		paths[e.Path] = e.Kind
		switch e.Kind {
		case kindDir:
		case kindLink:
			if e.Link == "" {
				return nil, errors.New("empty snapshot symlink")
			}
		case kindFile:
			if !validHash(e.Hash) || e.Size < 0 || e.Size > maxSnapshot {
				return nil, errors.New("invalid snapshot file")
			}
			if size, ok := sizes[e.Hash]; ok && size != e.Size {
				return nil, errors.New("inconsistent snapshot file size")
			}
			sizes[e.Hash] = e.Size
			total += e.Size
		default:
			return nil, errors.New("unsupported snapshot entry")
		}
		total += snapshotEntryOverhead
		if total > maxSnapshot {
			return nil, errors.New("snapshot exceeds 1 GiB")
		}
	}
	// No entry may traverse a file or symlink during reconstruction.
	for _, e := range entries {
		for p := filepath.Dir(e.Path); p != "/"; p = filepath.Dir(p) {
			if kind := paths[p]; kind != 0 && kind != kindDir {
				return nil, errors.New("snapshot entry has a non-directory parent")
			}
		}
	}
	return entries, nil
}

type contentCache struct {
	dir   string
	lock  *os.File
	limit int64

	mu     sync.Mutex // keeps file changes and the index in sync
	used   int64
	items  map[string]*list.Element
	pinned map[string]int
	order  list.List // most recently used first
}

type fileBind struct {
	src string
	dst string
}

type unpackedSnapshot struct {
	binds  []fileBind
	pinned []string
}

type cacheEntry struct {
	hash     string
	size     int64
	verified syscall.Stat_t // Identity at the last successful checksum check.
}

func newCache(dir string, limit int64) (*contentCache, error) {
	if limit < 0 {
		return nil, errors.New("cache size cannot be negative")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// The index is loaded once, so only one worker may modify the directory.
	lock, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("lock cache directory %q: %w", dir, err)
	}
	c := &contentCache{dir: dir, lock: lock, limit: limit, items: make(map[string]*list.Element)}
	if err := c.load(); err != nil {
		c.close()
		return nil, err
	}
	return c, nil
}

func (c *contentCache) close() error {
	return c.lock.Close()
}

func validHash(hash string) bool {
	if len(hash) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil && hash == strings.ToLower(hash)
}

func (c *contentCache) restore(ctx context.Context, e snapshotEntry, dst string) (bool, error) {
	f, err := os.Open(filepath.Join(c.dir, e.Hash))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	var stamp syscall.Stat_t
	if e.Size >= bindCacheThreshold {
		if err := syscall.Fstat(int(f.Fd()), &stamp); err != nil {
			return false, err
		}
		stamp.Atim = syscall.Timespec{}
	}
	hash := sha256.New()
	n, err := writeFile(ctx, dst, io.TeeReader(io.LimitReader(f, e.Size+1), hash))
	if err != nil {
		return false, err
	}
	if n != e.Size || hex.EncodeToString(hash.Sum(nil)) != e.Hash {
		os.Remove(dst)
		return false, nil
	}
	return true, c.markUsed(e.Hash, stamp)
}

func (c *contentCache) tryPin(e snapshotEntry) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	item := c.items[e.Hash]
	if item == nil {
		return "", false
	}
	path := filepath.Join(c.dir, e.Hash)
	entry := item.Value.(cacheEntry)
	stamp, err := cacheStamp(path)
	mtime := syscall.NsecToTimespec(e.Time.UnixNano())
	if err != nil || stamp != entry.verified || stamp.Size != e.Size || stamp.Mtim != mtime {
		return "", false
	}
	c.order.MoveToFront(item)
	if c.pinned == nil {
		c.pinned = make(map[string]int)
	}
	c.pinned[e.Hash]++
	return path, true
}

func (c *contentCache) unpin(hashes []string) {
	if len(hashes) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, hash := range hashes {
		if n := c.pinned[hash]; n <= 1 {
			delete(c.pinned, hash)
		} else {
			c.pinned[hash] = n - 1
		}
	}
	_ = c.evict()
}

func cacheStamp(path string) (syscall.Stat_t, error) {
	var st syscall.Stat_t
	err := syscall.Lstat(path, &st)
	st.Atim = syscall.Timespec{}
	return st, err
}

func (c *contentCache) markUsed(hash string, stamp syscall.Stat_t) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	item := c.items[hash]
	if item == nil {
		return nil // The open file survived eviction.
	}
	entry := item.Value.(cacheEntry)
	if entry.size >= bindCacheThreshold {
		entry.verified = stamp
		item.Value = entry
	} else {
		// Only private copies can use cache mtime for persisted recency.
		now := time.Now()
		err := os.Chtimes(filepath.Join(c.dir, hash), now, now)
		if errors.Is(err, os.ErrNotExist) {
			c.forget(item)
			return nil
		}
		if err != nil {
			return err
		}
	}
	c.order.MoveToFront(item)
	return nil
}

func (c *contentCache) put(ctx context.Context, e snapshotEntry, src string) error {
	if c.limit == 0 || e.Size > c.limit {
		return nil
	}
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	tmp, err := os.CreateTemp(c.dir, ".cc-serv-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	n, copyErr := copyData(ctx, tmp, f)
	if err := errors.Join(copyErr, tmp.Close()); err != nil {
		return err
	}
	if e.Size >= bindCacheThreshold {
		// Clang checks the mtimes of headers loaded through a PCH.
		if err := os.Chtimes(tmp.Name(), time.Now(), e.Time); err != nil {
			return err
		}
		if err := os.Chmod(tmp.Name(), 0400); err != nil {
			return err
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	path := filepath.Join(c.dir, e.Hash)
	item := c.items[e.Hash]
	if item != nil {
		stamp, err := cacheStamp(path)
		if c.pinned[e.Hash] > 0 || (err == nil && stamp == item.Value.(cacheEntry).verified) {
			c.order.MoveToFront(item)
			return nil
		}
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	if item != nil {
		c.forget(item)
	}
	stamp, _ := cacheStamp(path)
	c.remember(cacheEntry{hash: e.Hash, size: n, verified: stamp})
	return c.evict()
}

func (c *contentCache) load() error {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return err
	}
	var files []os.FileInfo
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !validHash(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		files = append(files, info)
	}
	recency := func(info os.FileInfo) time.Time {
		if info.Size() >= bindCacheThreshold {
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				return time.Unix(st.Atim.Sec, st.Atim.Nsec)
			}
		}
		return info.ModTime()
	}
	sort.Slice(files, func(i, j int) bool { return recency(files[i]).Before(recency(files[j])) })
	for _, info := range files {
		c.remember(cacheEntry{hash: info.Name(), size: info.Size()})
	}
	return c.evict()
}

func (c *contentCache) remember(e cacheEntry) {
	c.items[e.hash] = c.order.PushFront(e)
	c.used += e.size
}

func (c *contentCache) forget(item *list.Element) {
	e := c.order.Remove(item).(cacheEntry)
	delete(c.items, e.hash)
	c.used -= e.size
}

func (c *contentCache) evict() error {
	for item := c.order.Back(); item != nil && (c.limit == 0 || c.used > c.limit); {
		prev := item.Prev()
		e := item.Value.(cacheEntry)
		if c.pinned[e.hash] > 0 {
			item = prev
			continue
		}
		if err := os.Remove(filepath.Join(c.dir, e.hash)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		c.forget(item)
		item = prev
	}
	return nil
}

func (c *contentCache) unpackSnapshot(ctx context.Context, dst string, j job, body io.Reader, request fileRequest) (unpackedSnapshot, error) {
	var unpacked unpackedSnapshot
	keepPins := false
	defer func() {
		if !keepPins {
			c.unpin(unpacked.pinned)
		}
	}()

	entries, err := readManifest(body, j)
	if err != nil {
		return unpackedSnapshot{}, err
	}
	byHash := make(map[string]snapshotEntry)
	bound := make(map[string]bool)
	var hashes []string
	for _, e := range entries {
		path := filepath.Join(dst, e.Path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return unpackedSnapshot{}, err
		}
		if e.Kind == kindDir {
			if err := os.MkdirAll(path, 0700); err != nil {
				return unpackedSnapshot{}, err
			}
			continue
		}
		if e.Kind != kindFile {
			continue
		}
		if e.Size >= bindCacheThreshold && e.Mode&0111 == 0 && !slices.Contains(j.Outputs, e.Path) {
			if src, ok := c.tryPin(e); ok {
				unpacked.pinned = append(unpacked.pinned, e.Hash)
				if err := touchMountTarget(path); err != nil {
					return unpackedSnapshot{}, err
				}
				unpacked.binds = append(unpacked.binds, fileBind{src: src, dst: e.Path})
				bound[e.Path] = true
				continue
			}
		}
		if byHash[e.Hash].Path == "" {
			byHash[e.Hash] = e
			hashes = append(hashes, e.Hash)
		}
	}
	var missing []string
	for _, hash := range hashes {
		e := byHash[hash]
		ok, err := c.restore(ctx, e, filepath.Join(dst, e.Path))
		if err != nil {
			return unpackedSnapshot{}, err
		}
		if !ok {
			missing = append(missing, hash)
		}
	}
	if err := request(missing); err != nil {
		return unpackedSnapshot{}, err
	}
	gz, err := gzip.NewReader(body)
	if err != nil {
		return unpackedSnapshot{}, err
	}
	defer gz.Close()
	for _, hash := range missing {
		e := byHash[hash]
		path := filepath.Join(dst, e.Path)
		h := sha256.New()
		n, err := writeFile(ctx, path, io.TeeReader(io.LimitReader(gz, e.Size), h))
		if err != nil {
			return unpackedSnapshot{}, err
		}
		if n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.Hash {
			return unpackedSnapshot{}, fmt.Errorf("snapshot file checksum mismatch: %s", e.Path)
		}
		if err := c.put(ctx, e, path); err != nil {
			return unpackedSnapshot{}, err
		}
	}
	var extra [1]byte
	if n, err := io.ReadFull(gz, extra[:]); n != 0 || err != io.EOF {
		return unpackedSnapshot{}, errors.New("invalid snapshot contents")
	}
	for _, e := range entries {
		path := filepath.Join(dst, e.Path)
		switch e.Kind {
		case kindLink:
			if err := os.Symlink(e.Link, path); err != nil {
				return unpackedSnapshot{}, err
			}
		case kindFile:
			if bound[e.Path] {
				continue
			}
			if source := byHash[e.Hash]; source.Path != e.Path {
				f, err := os.Open(filepath.Join(dst, source.Path))
				if err != nil {
					return unpackedSnapshot{}, err
				}
				_, copyErr := writeFile(ctx, path, f)
				if err := errors.Join(copyErr, f.Close()); err != nil {
					return unpackedSnapshot{}, err
				}
			}
			if err := os.Chmod(path, 0600|os.FileMode(e.Mode)&0111); err != nil {
				return unpackedSnapshot{}, err
			}
			// __TIMESTAMP__ depends on the original file's modification time.
			if err := os.Chtimes(path, e.Time, e.Time); err != nil {
				return unpackedSnapshot{}, err
			}
		}
	}
	keepPins = true
	return unpacked, nil
}

func touchMountTarget(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return f.Close()
}

func writeFile(ctx context.Context, path string, src io.Reader) (int64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	n, copyErr := copyData(ctx, f, src)
	return n, errors.Join(copyErr, f.Close())
}

type contextReader struct {
	ctx context.Context
	src io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

func copyData(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	return io.Copy(dst, &contextReader{ctx: ctx, src: src})
}
