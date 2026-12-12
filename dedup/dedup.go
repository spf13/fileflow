/*
Copyright © 2024 The FileFlow Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package dedup

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	// DefaultPrefixBytes is the default prefix window size (16 KiB) hashed in Stage 3.
	DefaultPrefixBytes int64 = 16 * 1024

	// DefaultSuffixBytes is the default suffix window size (16 KiB) hashed in Stage 4.
	DefaultSuffixBytes int64 = 16 * 1024

	// DefaultBufferSize is the pooled streaming read buffer size (256 KiB) used
	// when reading file contents.
	DefaultBufferSize = 256 * 1024
)

// ErrFileChanged reports that a candidate file's size changed concurrently
// between discovery and hashing.
var ErrFileChanged = errors.New("file size changed during scan")

var (
	bufPool = sync.Pool{
		New: func() any {
			b := make([]byte, DefaultBufferSize)
			return &b
		},
	}
	hashPool = sync.Pool{
		New: func() any {
			return sha256.New()
		},
	}
)

// Digest is a SHA-256 content digest.
type Digest [sha256.Size]byte

// String returns d as a 64-character lowercase hexadecimal string.
func (d Digest) String() string {
	return hex.EncodeToString(d[:])
}

// MarshalText encodes d as lowercase hexadecimal.
func (d Digest) MarshalText() ([]byte, error) {
	dst := make([]byte, hex.EncodedLen(len(d)))
	hex.Encode(dst, d[:])
	return dst, nil
}

// Options configures a duplicate scan. The zero value is ready to use with
// sensible defaults (non-empty files, 16 KiB prefix and suffix windows,
// parallelism equal to GOMAXPROCS, and non-fatal errors counted in Stats).
type Options struct {
	// MinSize is the minimum file size in bytes to consider (inclusive).
	// When MinSize is 0 and IncludeEmpty is false, empty (0-byte) files are
	// skipped (effective minimum of 1 byte). Negative values return fs.ErrInvalid.
	MinSize int64

	// MaxSize is the maximum file size in bytes to consider (inclusive).
	// Zero means no upper limit. Negative values or MaxSize < MinSize return
	// fs.ErrInvalid.
	MaxSize int64

	// IncludeEmpty includes 0-byte files when MinSize is 0.
	IncludeEmpty bool

	// PrefixBytes is the leading byte length hashed in Stage 3.
	// Zero uses DefaultPrefixBytes (16 KiB). Negative values return fs.ErrInvalid.
	PrefixBytes int64

	// SuffixBytes is the trailing byte length hashed in Stage 4 for files
	// strictly larger than PrefixBytes + SuffixBytes.
	// Zero uses DefaultSuffixBytes (16 KiB). Negative values return fs.ErrInvalid.
	SuffixBytes int64

	// Parallelism bounds concurrent directory walking and file hashing.
	// Values <= 0 default to runtime.GOMAXPROCS(0) (minimum 1).
	Parallelism int

	// Include restricts scanned files to those matching at least one glob pattern.
	// Patterns without a path separator match the file's basename; patterns with
	// a separator match the clean slash-separated path relative to the root.
	// Invalid glob syntax returns filepath.ErrBadPattern.
	Include []string

	// Exclude skips files and prunes directories matching any glob pattern.
	// Exclude takes precedence over Include. Invalid glob syntax returns
	// filepath.ErrBadPattern.
	Exclude []string

	// Filter is an optional predicate invoked during Stage 0 for each candidate
	// regular file after glob and size checks. Returning false skips the file.
	// Filter may be called concurrently from multiple walk workers.
	Filter func(path string, info fs.FileInfo) bool

	// OnError is an optional callback invoked for non-fatal per-entry filesystem
	// errors (such as permission denied, disappearing files, or ErrFileChanged).
	// Calls to OnError are serialized. Returning a non-nil error aborts Find and
	// returns that error; returning nil records the error in Stats.Errors and
	// continues scanning. When OnError is nil, non-fatal errors are recorded in
	// Stats.Errors and skipped.
	OnError func(path string, err error) error
}

// Group is a verified set of duplicate files sharing the same byte size and
// full SHA-256 content digest.
//
// Files holds one canonical representative path per distinct physical file
// (inode on Unix, file index on Windows), sorted lexicographically, with
// len(Files) >= 2. HardLinks records any additional paths hard-linked to a
// representative in Files, keyed by that representative path (each slice
// sorted lexicographically). HardLinks is nil when no hard links are present
// in the group.
type Group struct {
	Size      int64
	Hash      Digest
	Files     []string
	HardLinks map[string][]string
}

// BytesSaved returns the redundant bytes recoverable by keeping one physical
// copy in g and removing the rest: Size * (len(Files) - 1).
func (g Group) BytesSaved() int64 {
	if len(g.Files) <= 1 || g.Size <= 0 {
		return 0
	}
	return g.Size * int64(len(g.Files)-1)
}

// Stats reports counts and elimination metrics across the staged pipeline.
type Stats struct {
	// FilesScanned is the number of regular file paths accepted by Stage 0.
	FilesScanned int64

	// BytesSaved is the total redundant bytes across all emitted Groups
	// (hard links to the same inode do not add to BytesSaved).
	BytesSaved int64

	// SizeEliminated is the number of scanned files eliminated in Stage 1
	// because their byte size was unique.
	SizeEliminated int64

	// HardLinksCollapsed is the number of non-representative hard-link paths
	// collapsed onto their inode representative in Stage 2.
	HardLinksCollapsed int64

	// PrefixEliminated is the number of distinct physical files eliminated in
	// Stage 3 because their prefix hash was unique within their size group.
	PrefixEliminated int64

	// SuffixEliminated is the number of distinct physical files eliminated in
	// Stage 4 because their suffix hash was unique within their (size, prefix)
	// group.
	SuffixEliminated int64

	// FullHashed is the number of distinct physical files streamed through
	// Stage 5 full-content hashing. Files with size <= PrefixBytes are fully
	// verified in Stage 3 and do not enter Stage 5.
	FullHashed int64

	// Errors is the count of non-fatal per-entry filesystem errors skipped.
	Errors int64
}

// Result holds the verified duplicate groups and pipeline statistics returned by Find.
type Result struct {
	Groups []Group
	Stats  Stats
}

type globPattern struct {
	pattern  string
	hasSlash bool
}

type scannedFile struct {
	path string
	size int64
	info fs.FileInfo
}

type inodeCluster struct {
	size  int64
	rep   string
	paths []string
}

type sizeHashKey struct {
	size int64
	hash Digest
}

type suffixKey struct {
	size       int64
	prefixHash Digest
	suffixHash Digest
}

type prefixCandidate struct {
	cluster *inodeCluster
}

type suffixCandidate struct {
	cluster    *inodeCluster
	prefixHash Digest
}

type runner struct {
	minSize     int64
	maxSize     int64
	prefixBytes int64
	suffixBytes int64
	parallelism int
	include     []globPattern
	exclude     []globPattern
	filter      func(path string, info fs.FileInfo) bool
	onError     func(path string, err error) error

	errMu    sync.Mutex
	errCount atomic.Int64
}

// Find walks roots and runs the fclones-style staged duplicate-finding pipeline.
//
// Find is read-only and safe for concurrent use. Results are deterministically
// sorted by BytesSaved descending, then Size descending, then Hash ascending,
// then the first path ascending.
func Find(ctx context.Context, roots []string, opts Options) (Result, error) {
	if ctx == nil {
		return Result{}, fmt.Errorf("dedup: nil context: %w", fs.ErrInvalid)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	r, err := newRunner(opts)
	if err != nil {
		return Result{}, err
	}
	if len(roots) == 0 {
		return Result{}, nil
	}

	// Stage 0: Walk input roots and apply filters.
	scanned, err := r.walkRoots(ctx, roots)
	if err != nil {
		return Result{}, err
	}

	var stats Stats
	stats.FilesScanned = int64(len(scanned))
	if len(scanned) < 2 {
		stats.SizeEliminated = int64(len(scanned))
		stats.Errors = r.errCount.Load()
		return Result{Stats: stats}, nil
	}

	// Stage 1: Group by exact file size (zero content I/O).
	bySize := make(map[int64][]scannedFile)
	for _, f := range scanned {
		bySize[f.size] = append(bySize[f.size], f)
	}
	sizes := make([]int64, 0, len(bySize))
	for sz, files := range bySize {
		if len(files) < 2 {
			stats.SizeEliminated += int64(len(files))
			continue
		}
		sizes = append(sizes, sz)
	}
	slices.Sort(sizes)

	// Stage 2: Inode / hard-link deduplication within each surviving size group.
	var stage3Inputs []prefixCandidate
	for _, sz := range sizes {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		clusters, collapsed := groupByInode(sz, bySize[sz])
		stats.HardLinksCollapsed += collapsed
		if len(clusters) < 2 {
			// All paths of this size point to a single physical inode — not duplicate waste.
			continue
		}
		for _, c := range clusters {
			stage3Inputs = append(stage3Inputs, prefixCandidate{cluster: c})
		}
	}

	if len(stage3Inputs) == 0 {
		stats.Errors = r.errCount.Load()
		return Result{Stats: stats}, nil
	}

	// Stage 3: Prefix hash (first PrefixBytes).
	type prefixOut struct {
		digest Digest
		ok     bool
	}
	prefixResults := make([]prefixOut, len(stage3Inputs))
	err = r.runParallel(ctx, len(stage3Inputs), func(runCtx context.Context, i int) error {
		c := stage3Inputs[i].cluster
		readLen := min(c.size, r.prefixBytes)
		expectEOF := c.size <= r.prefixBytes
		d, herr := hashRange(runCtx, c.rep, c.size, 0, readLen, expectEOF)
		if herr != nil {
			if runCtx.Err() != nil {
				return runCtx.Err()
			}
			return r.reportError(runCtx, c.rep, herr)
		}
		prefixResults[i] = prefixOut{digest: d, ok: true}
		return nil
	})
	if err != nil {
		return Result{}, err
	}

	byPrefix := make(map[sizeHashKey][]*inodeCluster)
	for i, res := range prefixResults {
		if !res.ok {
			continue
		}
		c := stage3Inputs[i].cluster
		key := sizeHashKey{size: c.size, hash: res.digest}
		byPrefix[key] = append(byPrefix[key], c)
	}

	var (
		groups       []Group
		stage4Inputs []suffixCandidate
		stage5Inputs []*inodeCluster
	)
	for key, clusters := range byPrefix {
		if len(clusters) < 2 {
			stats.PrefixEliminated += int64(len(clusters))
			continue
		}
		if key.size <= r.prefixBytes {
			// Stage 3 already hashed the entire file and verified EOF.
			groups = append(groups, buildGroup(key.size, key.hash, clusters))
			continue
		}
		// Overflow-safe check for key.size > r.prefixBytes + r.suffixBytes.
		if key.size-r.prefixBytes > r.suffixBytes {
			for _, c := range clusters {
				stage4Inputs = append(stage4Inputs, suffixCandidate{
					cluster:    c,
					prefixHash: key.hash,
				})
			}
			continue
		}
		// Prefix and suffix windows would overlap/cover the file; go directly to Stage 5.
		stage5Inputs = append(stage5Inputs, clusters...)
	}

	// Stage 4: Suffix hash (last SuffixBytes for files > PrefixBytes + SuffixBytes).
	if len(stage4Inputs) > 0 {
		type suffixOut struct {
			digest Digest
			ok     bool
		}
		suffixResults := make([]suffixOut, len(stage4Inputs))
		err = r.runParallel(ctx, len(stage4Inputs), func(runCtx context.Context, i int) error {
			cand := stage4Inputs[i]
			c := cand.cluster
			offset := c.size - r.suffixBytes
			d, herr := hashRange(runCtx, c.rep, c.size, offset, r.suffixBytes, true)
			if herr != nil {
				if runCtx.Err() != nil {
					return runCtx.Err()
				}
				return r.reportError(runCtx, c.rep, herr)
			}
			suffixResults[i] = suffixOut{digest: d, ok: true}
			return nil
		})
		if err != nil {
			return Result{}, err
		}

		bySuffix := make(map[suffixKey][]*inodeCluster)
		for i, res := range suffixResults {
			if !res.ok {
				continue
			}
			cand := stage4Inputs[i]
			key := suffixKey{
				size:       cand.cluster.size,
				prefixHash: cand.prefixHash,
				suffixHash: res.digest,
			}
			bySuffix[key] = append(bySuffix[key], cand.cluster)
		}

		for _, clusters := range bySuffix {
			if len(clusters) < 2 {
				stats.SuffixEliminated += int64(len(clusters))
				continue
			}
			stage5Inputs = append(stage5Inputs, clusters...)
		}
	}

	// Stage 5: Full content SHA-256 hash using pooled 256 KiB buffers.
	if len(stage5Inputs) > 0 {
		type fullOut struct {
			digest Digest
			ok     bool
		}
		fullResults := make([]fullOut, len(stage5Inputs))
		err = r.runParallel(ctx, len(stage5Inputs), func(runCtx context.Context, i int) error {
			c := stage5Inputs[i]
			d, herr := hashRange(runCtx, c.rep, c.size, 0, c.size, true)
			if herr != nil {
				if runCtx.Err() != nil {
					return runCtx.Err()
				}
				return r.reportError(runCtx, c.rep, herr)
			}
			fullResults[i] = fullOut{digest: d, ok: true}
			return nil
		})
		if err != nil {
			return Result{}, err
		}

		byFull := make(map[sizeHashKey][]*inodeCluster)
		for i, res := range fullResults {
			if !res.ok {
				continue
			}
			stats.FullHashed++
			c := stage5Inputs[i]
			key := sizeHashKey{size: c.size, hash: res.digest}
			byFull[key] = append(byFull[key], c)
		}

		for key, clusters := range byFull {
			if len(clusters) < 2 {
				continue
			}
			groups = append(groups, buildGroup(key.size, key.hash, clusters))
		}
	}

	sortGroups(groups)
	for _, g := range groups {
		stats.BytesSaved += g.BytesSaved()
	}
	stats.Errors = r.errCount.Load()

	return Result{
		Groups: groups,
		Stats:  stats,
	}, nil
}

func newRunner(opts Options) (*runner, error) {
	if opts.MinSize < 0 {
		return nil, fmt.Errorf("dedup: negative MinSize %d: %w", opts.MinSize, fs.ErrInvalid)
	}
	if opts.MaxSize < 0 {
		return nil, fmt.Errorf("dedup: negative MaxSize %d: %w", opts.MaxSize, fs.ErrInvalid)
	}
	if opts.MaxSize > 0 && opts.MinSize > opts.MaxSize {
		return nil, fmt.Errorf("dedup: MinSize (%d) exceeds MaxSize (%d): %w", opts.MinSize, opts.MaxSize, fs.ErrInvalid)
	}
	if opts.PrefixBytes < 0 {
		return nil, fmt.Errorf("dedup: negative PrefixBytes %d: %w", opts.PrefixBytes, fs.ErrInvalid)
	}
	if opts.SuffixBytes < 0 {
		return nil, fmt.Errorf("dedup: negative SuffixBytes %d: %w", opts.SuffixBytes, fs.ErrInvalid)
	}

	include, err := compilePatterns(opts.Include)
	if err != nil {
		return nil, err
	}
	exclude, err := compilePatterns(opts.Exclude)
	if err != nil {
		return nil, err
	}

	minSize := opts.MinSize
	if minSize == 0 && !opts.IncludeEmpty {
		minSize = 1
	}
	prefixBytes := opts.PrefixBytes
	if prefixBytes == 0 {
		prefixBytes = DefaultPrefixBytes
	}
	suffixBytes := opts.SuffixBytes
	if suffixBytes == 0 {
		suffixBytes = DefaultSuffixBytes
	}
	parallelism := opts.Parallelism
	if parallelism <= 0 {
		parallelism = max(runtime.GOMAXPROCS(0), 1)
	}

	return &runner{
		minSize:     minSize,
		maxSize:     opts.MaxSize,
		prefixBytes: prefixBytes,
		suffixBytes: suffixBytes,
		parallelism: parallelism,
		include:     include,
		exclude:     exclude,
		filter:      opts.Filter,
		onError:     opts.OnError,
	}, nil
}

func compilePatterns(raw []string) ([]globPattern, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]globPattern, 0, len(raw))
	for _, p := range raw {
		norm := filepath.ToSlash(p)
		if norm == "" {
			return nil, fmt.Errorf("dedup: empty glob pattern: %w", filepath.ErrBadPattern)
		}
		if _, err := path.Match(norm, ""); err != nil {
			return nil, fmt.Errorf("dedup: invalid glob pattern %q: %w", p, filepath.ErrBadPattern)
		}
		out = append(out, globPattern{
			pattern:  norm,
			hasSlash: strings.ContainsRune(norm, '/'),
		})
	}
	return out, nil
}

func matchesAny(patterns []globPattern, base, rel string) bool {
	for _, gp := range patterns {
		target := base
		if gp.hasSlash {
			target = rel
		}
		if ok, _ := path.Match(gp.pattern, target); ok {
			return true
		}
	}
	return false
}

func (r *runner) matchesExclude(base, rel string) bool {
	if len(r.exclude) == 0 {
		return false
	}
	return matchesAny(r.exclude, base, rel)
}

func (r *runner) matchesInclude(base, rel string) bool {
	if len(r.include) == 0 {
		return true
	}
	return matchesAny(r.include, base, rel)
}

func (r *runner) acceptSize(size int64) bool {
	if size < r.minSize {
		return false
	}
	if r.maxSize > 0 && size > r.maxSize {
		return false
	}
	return true
}

func (r *runner) reportError(ctx context.Context, p string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if r.onError == nil {
		r.errCount.Add(1)
		return nil
	}
	r.errMu.Lock()
	cbErr := r.onError(p, err)
	r.errMu.Unlock()
	if cbErr != nil {
		return cbErr
	}
	r.errCount.Add(1)
	return nil
}

type walkTask struct {
	dir  string
	root string
}

func (r *runner) walkRoots(ctx context.Context, roots []string) ([]scannedFile, error) {
	var (
		directFiles []scannedFile
		queue       []walkTask
		seenDirs    = make(map[string]struct{}, len(roots))
	)

	for _, rawRoot := range roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if rawRoot == "" {
			return nil, fmt.Errorf("dedup: empty root path: %w", fs.ErrInvalid)
		}
		cleanRoot := filepath.Clean(rawRoot)
		info, err := os.Lstat(cleanRoot)
		if err != nil {
			return nil, fmt.Errorf("dedup: stat root %q: %w", rawRoot, err)
		}
		mode := info.Mode()
		if mode&fs.ModeSymlink != 0 {
			continue
		}
		if mode.IsDir() {
			key := canonicalPathKey(cleanRoot)
			if _, dup := seenDirs[key]; dup {
				continue
			}
			seenDirs[key] = struct{}{}
			queue = append(queue, walkTask{dir: cleanRoot, root: cleanRoot})
			continue
		}
		if !mode.IsRegular() {
			continue
		}
		base := filepath.Base(cleanRoot)
		if r.matchesExclude(base, base) || !r.matchesInclude(base, base) {
			continue
		}
		if !r.acceptSize(info.Size()) {
			continue
		}
		if r.filter != nil && !r.filter(cleanRoot, info) {
			continue
		}
		directFiles = append(directFiles, scannedFile{
			path: cleanRoot,
			size: info.Size(),
			info: info,
		})
	}

	if len(queue) == 0 {
		return dedupScannedPaths(directFiles), nil
	}

	walkCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu       sync.Mutex
		cond     = sync.NewCond(&mu)
		active   int
		aborted  bool
		fatalErr error
		allFiles = directFiles
	)

	stopAfter := context.AfterFunc(walkCtx, func() {
		mu.Lock()
		aborted = true
		cond.Broadcast()
		mu.Unlock()
	})
	defer stopAfter()

	workers := r.parallelism
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			var localFiles []scannedFile
			defer func() {
				if len(localFiles) > 0 {
					mu.Lock()
					allFiles = append(allFiles, localFiles...)
					mu.Unlock()
				}
			}()

			for {
				mu.Lock()
				for !aborted && len(queue) == 0 && active > 0 {
					cond.Wait()
				}
				if aborted || (len(queue) == 0 && active == 0) {
					mu.Unlock()
					return
				}
				// LIFO pop keeps memory proportional to tree depth rather than breadth.
				last := len(queue) - 1
				task := queue[last]
				queue = queue[:last]
				active++
				mu.Unlock()

				subdirs, ferr := r.scanDir(walkCtx, task, &localFiles)

				mu.Lock()
				if ferr != nil {
					if fatalErr == nil {
						fatalErr = ferr
					}
					aborted = true
					active--
					cond.Broadcast()
					mu.Unlock()
					cancel()
					return
				}
				if len(subdirs) > 0 && !aborted {
					queue = append(queue, subdirs...)
				}
				active--
				if len(queue) > 0 || active == 0 || aborted {
					cond.Broadcast()
				}
				mu.Unlock()
			}
		}()
	}

	wg.Wait()

	if fatalErr != nil {
		return nil, fatalErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return dedupScannedPaths(allFiles), nil
}

func (r *runner) scanDir(ctx context.Context, task walkTask, out *[]scannedFile) ([]walkTask, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(task.dir)
	if err != nil {
		return nil, r.reportError(ctx, task.dir, err)
	}

	var subdirs []walkTask
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := entry.Name()
		fullPath := filepath.Join(task.dir, name)
		rel := relSlash(task.root, fullPath)

		typ := entry.Type()
		if typ&fs.ModeSymlink != 0 {
			continue
		}
		if typ.IsDir() {
			if r.matchesExclude(name, rel) {
				continue
			}
			subdirs = append(subdirs, walkTask{dir: fullPath, root: task.root})
			continue
		}
		if !typ.IsRegular() {
			// Skip FIFOs, sockets, device nodes, and any other special files.
			continue
		}
		if r.matchesExclude(name, rel) || !r.matchesInclude(name, rel) {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			if cbErr := r.reportError(ctx, fullPath, err); cbErr != nil {
				return nil, cbErr
			}
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if !r.acceptSize(info.Size()) {
			continue
		}
		if r.filter != nil && !r.filter(fullPath, info) {
			continue
		}
		*out = append(*out, scannedFile{
			path: fullPath,
			size: info.Size(),
			info: info,
		})
	}
	return subdirs, nil
}

func relSlash(root, fullPath string) string {
	rel, err := filepath.Rel(root, fullPath)
	if err != nil {
		return filepath.ToSlash(fullPath)
	}
	return filepath.ToSlash(rel)
}

func canonicalPathKey(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

func dedupScannedPaths(files []scannedFile) []scannedFile {
	if len(files) < 2 {
		return files
	}
	// Sort first so overlapping roots deterministically preserve the same path form.
	slices.SortFunc(files, func(a, b scannedFile) int {
		return cmp.Compare(a.path, b.path)
	})
	seen := make(map[string]struct{}, len(files))
	out := files[:0]
	for _, f := range files {
		key := canonicalPathKey(f.path)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, f)
	}
	return out
}

func groupByInode(size int64, files []scannedFile) ([]*inodeCluster, int64) {
	byID := make(map[fileID]*inodeCluster, len(files))
	clusters := make([]*inodeCluster, 0, len(files))

	for _, f := range files {
		id, ok := fileIDForPath(f.path, f.info)
		if !ok {
			clusters = append(clusters, &inodeCluster{
				size:  size,
				paths: []string{f.path},
			})
			continue
		}
		if existing, found := byID[id]; found {
			existing.paths = append(existing.paths, f.path)
			continue
		}
		c := &inodeCluster{
			size:  size,
			paths: []string{f.path},
		}
		byID[id] = c
		clusters = append(clusters, c)
	}

	var collapsed int64
	for _, c := range clusters {
		slices.Sort(c.paths)
		c.rep = c.paths[0]
		collapsed += int64(len(c.paths) - 1)
	}
	return clusters, collapsed
}

func (r *runner) runParallel(ctx context.Context, n int, fn func(context.Context, int) error) error {
	if n == 0 {
		return ctx.Err()
	}
	workers := min(r.parallelism, n)
	if workers <= 1 {
		for i := range n {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := fn(ctx, i); err != nil {
				return err
			}
		}
		return ctx.Err()
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		next     atomic.Int64
		errOnce  sync.Once
		firstErr error
		wg       sync.WaitGroup
	)
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if runCtx.Err() != nil {
					return
				}
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				if err := fn(runCtx, i); err != nil {
					errOnce.Do(func() {
						firstErr = err
						cancel()
					})
					return
				}
			}
		}()
	}
	wg.Wait()

	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// hashRange opens path safely without following symlinks, verifies its size
// equals expectedSize, and computes the SHA-256 digest of length bytes
// starting at offset using pooled buffers. When expectEOF is true, it also
// verifies that no extra bytes follow the read window.
func hashRange(ctx context.Context, p string, expectedSize, offset, length int64, expectEOF bool) (Digest, error) {
	if err := ctx.Err(); err != nil {
		return Digest{}, err
	}
	f, actualSize, err := openRegularNoFollow(p)
	if err != nil {
		return Digest{}, err
	}
	defer func() { _ = f.Close() }()

	if actualSize != expectedSize {
		return Digest{}, fmt.Errorf("%w: %q changed from %d to %d bytes", ErrFileChanged, p, expectedSize, actualSize)
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return Digest{}, err
		}
	}

	bp := bufPool.Get().(*[]byte)
	buf := *bp
	defer bufPool.Put(bp)

	h := hashPool.Get().(hash.Hash)
	h.Reset()
	defer hashPool.Put(h)

	remaining := length
	sawEOF := false
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			return Digest{}, err
		}
		chunk := int(min(remaining, int64(len(buf))))
		n, rerr := f.Read(buf[:chunk])
		if n > 0 {
			_, _ = h.Write(buf[:n])
			remaining -= int64(n)
		}
		if rerr == io.EOF {
			if remaining > 0 {
				return Digest{}, fmt.Errorf("%w: %q truncated while reading", ErrFileChanged, p)
			}
			sawEOF = true
			break
		}
		if rerr != nil {
			return Digest{}, rerr
		}
	}

	if expectEOF && !sawEOF {
		if err := ctx.Err(); err != nil {
			return Digest{}, err
		}
		n, rerr := f.Read(buf[:1])
		if n > 0 {
			return Digest{}, fmt.Errorf("%w: %q grew beyond %d bytes", ErrFileChanged, p, expectedSize)
		}
		if rerr != nil && rerr != io.EOF {
			return Digest{}, rerr
		}
	}

	var sum Digest
	h.Sum(sum[:0])
	return sum, nil
}

func buildGroup(size int64, digest Digest, clusters []*inodeCluster) Group {
	files := make([]string, len(clusters))
	var hardLinks map[string][]string
	for i, c := range clusters {
		files[i] = c.rep
		if len(c.paths) > 1 {
			if hardLinks == nil {
				hardLinks = make(map[string][]string)
			}
			hardLinks[c.rep] = slices.Clone(c.paths[1:])
		}
	}
	slices.Sort(files)
	return Group{
		Size:      size,
		Hash:      digest,
		Files:     files,
		HardLinks: hardLinks,
	}
}

func sortGroups(groups []Group) {
	slices.SortFunc(groups, func(a, b Group) int {
		if c := cmp.Compare(b.BytesSaved(), a.BytesSaved()); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Size, a.Size); c != 0 {
			return c
		}
		if c := bytes.Compare(a.Hash[:], b.Hash[:]); c != 0 {
			return c
		}
		var fa, fb string
		if len(a.Files) > 0 {
			fa = a.Files[0]
		}
		if len(b.Files) > 0 {
			fb = b.Files[0]
		}
		return cmp.Compare(fa, fb)
	})
}
