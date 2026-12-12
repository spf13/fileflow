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
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
)

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %q: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %q: %v", path, err)
	}
}

// makePayload builds deterministic bytes of exact size whose prefix window
// ([0, DefaultPrefixBytes)), middle region, and suffix window
// ([size-DefaultSuffixBytes, size)) depend strictly on prefixTag, middleTag,
// and suffixTag respectively so tests can target individual pipeline stages.
func makePayload(size int, prefixTag, middleTag, suffixTag byte) []byte {
	b := make([]byte, size)
	prefEnd := min(size, int(DefaultPrefixBytes))
	suffStart := max(prefEnd, size-int(DefaultSuffixBytes))

	for i := 0; i < prefEnd; i++ {
		b[i] = byte((i*31 + int(prefixTag)) & 0xff)
	}
	for i := prefEnd; i < suffStart; i++ {
		b[i] = byte((i*31 + int(middleTag)) & 0xff)
	}
	for i := suffStart; i < size; i++ {
		b[i] = byte((i*31 + int(suffixTag)) & 0xff)
	}
	return b
}

func TestFindStagedPipeline(t *testing.T) {
	const largeSize = 64 * 1024 // > 16 KiB + 16 KiB (exercises Stages 1, 3, 4, 5)
	const medSize = 24 * 1024   // 16 KiB < size <= 32 KiB (exercises Stages 1, 3, 5; skips Stage 4)
	const exactBoundary = int(DefaultPrefixBytes + DefaultSuffixBytes)
	const exactPrefix = int(DefaultPrefixBytes)

	tests := []struct {
		name      string
		files     map[string][]byte
		opts      Options
		wantCount int
		wantStats Stats
		check     func(t *testing.T, dir string, res Result)
	}{
		{
			name:      "empty directory",
			files:     nil,
			wantCount: 0,
			wantStats: Stats{},
		},
		{
			name: "unique sizes eliminated in stage 1 with zero hashing",
			files: map[string][]byte{
				"a.bin": bytes.Repeat([]byte{'a'}, 100),
				"b.bin": bytes.Repeat([]byte{'b'}, 200),
				"c.bin": bytes.Repeat([]byte{'c'}, 300),
			},
			wantCount: 0,
			wantStats: Stats{
				FilesScanned:   3,
				SizeEliminated: 3,
			},
		},
		{
			name: "same size different prefix eliminated in stage 3",
			files: map[string][]byte{
				"a.bin": makePayload(largeSize, 1, 0, 9),
				"b.bin": makePayload(largeSize, 2, 0, 9),
			},
			wantCount: 0,
			wantStats: Stats{
				FilesScanned:     2,
				PrefixEliminated: 2,
			},
		},
		{
			name: "same prefix different suffix eliminated in stage 4",
			files: map[string][]byte{
				"a.bin": makePayload(largeSize, 1, 0, 10),
				"b.bin": makePayload(largeSize, 1, 0, 20),
			},
			wantCount: 0,
			wantStats: Stats{
				FilesScanned:     2,
				SuffixEliminated: 2,
			},
		},
		{
			name: "same prefix and suffix different middle eliminated in stage 5",
			files: map[string][]byte{
				"a.bin": makePayload(largeSize, 1, 11, 9),
				"b.bin": makePayload(largeSize, 1, 22, 9),
			},
			wantCount: 0,
			wantStats: Stats{
				FilesScanned: 2,
				FullHashed:   2,
			},
		},
		{
			name: "true large duplicates with prefix and suffix distractors",
			files: map[string][]byte{
				"dup1.bin":       makePayload(largeSize, 1, 5, 9),
				"sub/dup2.bin":   makePayload(largeSize, 1, 5, 9),
				"sub/dup3.bin":   makePayload(largeSize, 1, 5, 9),
				"diffprefix.bin": makePayload(largeSize, 2, 5, 9),
				"diffsuffix.bin": makePayload(largeSize, 1, 5, 8),
				"unique.bin":     makePayload(largeSize+1, 1, 5, 9),
			},
			wantCount: 1,
			wantStats: Stats{
				FilesScanned:     6,
				SizeEliminated:   1,
				PrefixEliminated: 1,
				SuffixEliminated: 1,
				FullHashed:       3,
				BytesSaved:       int64(largeSize) * 2,
			},
			check: func(t *testing.T, dir string, res Result) {
				g := res.Groups[0]
				wantHash := Digest(sha256.Sum256(makePayload(largeSize, 1, 5, 9)))
				if g.Hash != wantHash {
					t.Fatalf("hash = %s, want %s", g.Hash, wantHash)
				}
				if g.Size != largeSize {
					t.Fatalf("size = %d, want %d", g.Size, largeSize)
				}
				wantFiles := []string{
					filepath.Join(dir, "dup1.bin"),
					filepath.Join(dir, "sub", "dup2.bin"),
					filepath.Join(dir, "sub", "dup3.bin"),
				}
				if !slices.Equal(g.Files, wantFiles) {
					t.Fatalf("files = %v, want %v", g.Files, wantFiles)
				}
				if g.HardLinks != nil {
					t.Fatalf("expected nil HardLinks, got %v", g.HardLinks)
				}
			},
		},
		{
			name: "tiny files smaller than prefix skip stages 4 and 5",
			files: map[string][]byte{
				"a.txt": []byte("hello world"),
				"b.txt": []byte("hello world"),
				"c.txt": []byte("hello there"),
			},
			wantCount: 1,
			wantStats: Stats{
				FilesScanned:     3,
				PrefixEliminated: 1,
				SuffixEliminated: 0,
				FullHashed:       0,
				BytesSaved:       11,
			},
			check: func(t *testing.T, dir string, res Result) {
				g := res.Groups[0]
				wantHash := Digest(sha256.Sum256([]byte("hello world")))
				if g.Hash != wantHash {
					t.Fatalf("hash = %s, want %s", g.Hash, wantHash)
				}
			},
		},
		{
			name: "exact prefix size boundary verified in stage 3",
			files: map[string][]byte{
				"a.bin": makePayload(exactPrefix, 3, 4, 5),
				"b.bin": makePayload(exactPrefix, 3, 4, 5),
			},
			wantCount: 1,
			wantStats: Stats{
				FilesScanned: 2,
				FullHashed:   0,
				BytesSaved:   int64(exactPrefix),
			},
		},
		{
			name: "medium files between prefix and prefix+suffix bypass stage 4",
			files: map[string][]byte{
				"a.bin":      makePayload(medSize, 1, 2, 3),
				"b.bin":      makePayload(medSize, 1, 2, 3),
				"c_tail.bin": makePayload(medSize, 1, 2, 9),
			},
			wantCount: 1,
			wantStats: Stats{
				FilesScanned:     3,
				SuffixEliminated: 0,
				FullHashed:       3,
				BytesSaved:       int64(medSize),
			},
		},
		{
			name: "exact prefix+suffix boundary bypasses stage 4",
			files: map[string][]byte{
				"a.bin": makePayload(exactBoundary, 1, 2, 3),
				"b.bin": makePayload(exactBoundary, 1, 2, 3),
				"c.bin": makePayload(exactBoundary, 1, 2, 4),
			},
			wantCount: 1,
			wantStats: Stats{
				FilesScanned:     3,
				SuffixEliminated: 0,
				FullHashed:       3,
				BytesSaved:       int64(exactBoundary),
			},
		},
		{
			name: "empty files skipped by default",
			files: map[string][]byte{
				"e1.txt": {},
				"e2.txt": {},
			},
			wantCount: 0,
			wantStats: Stats{
				FilesScanned: 0,
			},
		},
		{
			name: "empty files included when IncludeEmpty is true",
			files: map[string][]byte{
				"e1.txt": {},
				"e2.txt": {},
			},
			opts:      Options{IncludeEmpty: true},
			wantCount: 1,
			wantStats: Stats{
				FilesScanned: 2,
				BytesSaved:   0,
			},
			check: func(t *testing.T, _ string, res Result) {
				g := res.Groups[0]
				if g.Size != 0 {
					t.Fatalf("size = %d, want 0", g.Size)
				}
				wantHash := Digest(sha256.Sum256(nil))
				if g.Hash != wantHash {
					t.Fatalf("hash = %s, want %s", g.Hash, wantHash)
				}
				if g.BytesSaved() != 0 {
					t.Fatalf("BytesSaved = %d, want 0", g.BytesSaved())
				}
			},
		},
		{
			name: "groups sorted by BytesSaved descending",
			files: map[string][]byte{
				"small1.bin": bytes.Repeat([]byte{'s'}, 100),
				"small2.bin": bytes.Repeat([]byte{'s'}, 100),
				"mid1.bin":   bytes.Repeat([]byte{'m'}, 500),
				"mid2.bin":   bytes.Repeat([]byte{'m'}, 500),
				"mid3.bin":   bytes.Repeat([]byte{'m'}, 500), // BytesSaved = 1000
				"big1.bin":   bytes.Repeat([]byte{'b'}, 900),
				"big2.bin":   bytes.Repeat([]byte{'b'}, 900), // BytesSaved = 900
			},
			wantCount: 3,
			wantStats: Stats{
				FilesScanned: 7,
				BytesSaved:   1000 + 900 + 100,
			},
			check: func(t *testing.T, _ string, res Result) {
				got := []int64{
					res.Groups[0].BytesSaved(),
					res.Groups[1].BytesSaved(),
					res.Groups[2].BytesSaved(),
				}
				want := []int64{1000, 900, 100}
				if !slices.Equal(got, want) {
					t.Fatalf("group BytesSaved order = %v, want %v", got, want)
				}
			},
		},
		{
			name: "huge PrefixBytes does not overflow prefix+suffix check",
			files: map[string][]byte{
				"a.bin": []byte("abcdef"),
				"b.bin": []byte("abcdef"),
			},
			opts: Options{
				PrefixBytes: math.MaxInt64,
				SuffixBytes: 16 * 1024,
			},
			wantCount: 1,
			wantStats: Stats{
				FilesScanned: 2,
				BytesSaved:   6,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for rel, data := range tc.files {
				writeFile(t, filepath.Join(dir, rel), data)
			}

			res, err := Find(context.Background(), []string{dir}, tc.opts)
			if err != nil {
				t.Fatalf("Find: %v", err)
			}
			if len(res.Groups) != tc.wantCount {
				t.Fatalf("len(Groups) = %d, want %d (groups=%+v)", len(res.Groups), tc.wantCount, res.Groups)
			}
			if res.Stats != tc.wantStats {
				t.Fatalf("Stats = %+v, want %+v", res.Stats, tc.wantStats)
			}
			if tc.check != nil {
				tc.check(t, dir, res)
			}
		})
	}
}

func TestFindFiltersGlobsAndOverlappingRoots(t *testing.T) {
	dir := t.TempDir()
	payload := bytes.Repeat([]byte("data"), 25) // 100 bytes
	bigPayload := bytes.Repeat([]byte("BIG!"), 500)

	writeFile(t, filepath.Join(dir, "keep1.txt"), payload)
	writeFile(t, filepath.Join(dir, "sub", "keep2.txt"), payload)
	writeFile(t, filepath.Join(dir, "sub", "skip.tmp"), payload)
	writeFile(t, filepath.Join(dir, "ignored", "keep3.txt"), payload)
	writeFile(t, filepath.Join(dir, "big1.txt"), bigPayload)
	writeFile(t, filepath.Join(dir, "big2.txt"), bigPayload)

	// Overlapping roots: dir, dir again, dir/sub, and a direct file root.
	roots := []string{
		dir,
		dir,
		filepath.Join(dir, "sub"),
		filepath.Join(dir, "keep1.txt"),
	}

	res, err := Find(context.Background(), roots, Options{
		MinSize: 50,
		MaxSize: 500,
		Include: []string{"*.txt"},
		Exclude: []string{"*.tmp", "ignored"},
		Filter: func(_ string, info fs.FileInfo) bool {
			return info.Size() == 100
		},
	})
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if res.Stats.FilesScanned != 2 {
		t.Fatalf("FilesScanned = %d, want 2", res.Stats.FilesScanned)
	}
	if len(res.Groups) != 1 {
		t.Fatalf("len(Groups) = %d, want 1", len(res.Groups))
	}
	wantFiles := []string{
		filepath.Join(dir, "keep1.txt"),
		filepath.Join(dir, "sub", "keep2.txt"),
	}
	if !slices.Equal(res.Groups[0].Files, wantFiles) {
		t.Fatalf("Files = %v, want %v", res.Groups[0].Files, wantFiles)
	}

	// Relative path glob pattern containing slash.
	resRel, err := Find(context.Background(), []string{dir}, Options{
		Include: []string{"sub/*.txt"},
	})
	if err != nil {
		t.Fatalf("Find rel glob: %v", err)
	}
	if resRel.Stats.FilesScanned != 1 || len(resRel.Groups) != 0 {
		t.Fatalf("rel glob got scanned=%d groups=%d, want 1/0", resRel.Stats.FilesScanned, len(resRel.Groups))
	}
}

func TestFindOptionValidation(t *testing.T) {
	dir := t.TempDir()

	t.Run("nil context", func(t *testing.T) {
		var nilCtx context.Context
		_, err := Find(nilCtx, []string{dir}, Options{})
		if !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("err = %v, want fs.ErrInvalid", err)
		}
	})

	t.Run("empty roots returns empty result", func(t *testing.T) {
		res, err := Find(context.Background(), nil, Options{})
		if err != nil {
			t.Fatalf("Find(nil roots): %v", err)
		}
		if len(res.Groups) != 0 || res.Stats != (Stats{}) {
			t.Fatalf("unexpected non-empty result: %+v", res)
		}
	})

	invalidOpts := []struct {
		name    string
		roots   []string
		opts    Options
		wantErr error
	}{
		{"negative MinSize", []string{dir}, Options{MinSize: -1}, fs.ErrInvalid},
		{"negative MaxSize", []string{dir}, Options{MaxSize: -1}, fs.ErrInvalid},
		{"MinSize > MaxSize", []string{dir}, Options{MinSize: 100, MaxSize: 50}, fs.ErrInvalid},
		{"negative PrefixBytes", []string{dir}, Options{PrefixBytes: -1}, fs.ErrInvalid},
		{"negative SuffixBytes", []string{dir}, Options{SuffixBytes: -1}, fs.ErrInvalid},
		{"empty Include pattern", []string{dir}, Options{Include: []string{""}}, filepath.ErrBadPattern},
		{"bad Include pattern", []string{dir}, Options{Include: []string{"[unclosed"}}, filepath.ErrBadPattern},
		{"bad Exclude pattern", []string{dir}, Options{Exclude: []string{"[unclosed"}}, filepath.ErrBadPattern},
		{"empty root path", []string{""}, Options{}, fs.ErrInvalid},
		{"nonexistent root", []string{filepath.Join(dir, "does-not-exist")}, Options{}, fs.ErrNotExist},
	}
	for _, tc := range invalidOpts {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Find(context.Background(), tc.roots, tc.opts)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestFindParallelDeterminism(t *testing.T) {
	dir := t.TempDir()
	// Build a wide and nested tree with 80 files across 20 subdirs.
	for d := range 20 {
		sub := filepath.Join(dir, fmt.Sprintf("d%02d", d), fmt.Sprintf("n%02d", d%4))
		// 10 true duplicate groups (4 copies each) + 40 distractors.
		dupPayload := makePayload(40*1024, byte(d%10), byte(d%10), byte(d%10))
		writeFile(t, filepath.Join(sub, "dup_a.bin"), dupPayload)
		writeFile(t, filepath.Join(sub, "dup_b.bin"), dupPayload)
		writeFile(t, filepath.Join(sub, "diff_prefix.bin"), makePayload(40*1024, byte(100+d), 1, 1))
		writeFile(t, filepath.Join(sub, "diff_suffix.bin"), makePayload(40*1024, 200, 1, byte(d)))
	}

	baseline, err := Find(context.Background(), []string{dir}, Options{Parallelism: 1})
	if err != nil {
		t.Fatalf("Find(p=1): %v", err)
	}
	if len(baseline.Groups) != 10 {
		t.Fatalf("len(Groups) = %d, want 10", len(baseline.Groups))
	}

	for _, p := range []int{2, 4, 8, 16} {
		got, err := Find(context.Background(), []string{dir}, Options{Parallelism: p})
		if err != nil {
			t.Fatalf("Find(p=%d): %v", p, err)
		}
		if got.Stats != baseline.Stats {
			t.Fatalf("p=%d stats=%+v != baseline=%+v", p, got.Stats, baseline.Stats)
		}
		if len(got.Groups) != len(baseline.Groups) {
			t.Fatalf("p=%d groups=%d != baseline=%d", p, len(got.Groups), len(baseline.Groups))
		}
		for i := range baseline.Groups {
			if got.Groups[i].Size != baseline.Groups[i].Size ||
				got.Groups[i].Hash != baseline.Groups[i].Hash ||
				!slices.Equal(got.Groups[i].Files, baseline.Groups[i].Files) {
				t.Fatalf("p=%d group[%d] mismatch:\ngot:  %+v\nwant: %+v", p, i, got.Groups[i], baseline.Groups[i])
			}
		}
	}
}

func TestFindContextCancellation(t *testing.T) {
	t.Run("pre-canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := Find(ctx, []string{t.TempDir()}, Options{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("mid-walk cancellation", func(t *testing.T) {
		dir := t.TempDir()
		payload := bytes.Repeat([]byte("x"), 1024)
		for i := range 64 {
			writeFile(t, filepath.Join(dir, fmt.Sprintf("d%02d", i/4), fmt.Sprintf("f%02d.bin", i)), payload)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var seen atomic.Int64
		_, err := Find(ctx, []string{dir}, Options{
			Parallelism: 4,
			Filter: func(_ string, _ fs.FileInfo) bool {
				if seen.Add(1) >= 5 {
					cancel()
				}
				return true
			},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestFindFileChangedMidScan(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(orig []byte) []byte
	}{
		{
			name: "grew",
			mutate: func(orig []byte) []byte {
				return append(slices.Clone(orig), 'X')
			},
		},
		{
			name: "truncated",
			mutate: func(orig []byte) []byte {
				return slices.Clone(orig[:len(orig)-1])
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a := filepath.Join(dir, "a.bin")
			b := filepath.Join(dir, "b.bin")
			payload := makePayload(48*1024, 1, 2, 3)
			writeFile(t, a, payload)
			writeFile(t, b, payload)

			var gotErrs []error
			var mutated atomic.Bool

			res, err := Find(context.Background(), []string{dir}, Options{
				Parallelism: 1,
				Filter: func(p string, _ fs.FileInfo) bool {
					if p == b && mutated.CompareAndSwap(false, true) {
						writeFile(t, a, tc.mutate(payload))
					}
					return true
				},
				OnError: func(_ string, err error) error {
					gotErrs = append(gotErrs, err)
					return nil
				},
			})
			if err != nil {
				t.Fatalf("Find: %v", err)
			}
			if len(res.Groups) != 0 {
				t.Fatalf("expected 0 groups after mutation, got %+v", res.Groups)
			}
			if res.Stats.Errors != 1 || len(gotErrs) != 1 || !errors.Is(gotErrs[0], ErrFileChanged) {
				t.Fatalf("expected 1 ErrFileChanged, got stats.Errors=%d errs=%v", res.Stats.Errors, gotErrs)
			}
		})
	}
}

func TestDigestFormattingAndJSON(t *testing.T) {
	sum := Digest(sha256.Sum256([]byte("fileflow")))
	if len(sum.String()) != 64 {
		t.Fatalf("len(String) = %d, want 64", len(sum.String()))
	}
	raw, err := json.Marshal(sum)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if string(raw) != `"`+sum.String()+`"` {
		t.Fatalf("json = %s, want %q", raw, sum.String())
	}
}

// FuzzFind validates staged pipeline invariants against a naive SHA-256 oracle
// across arbitrary file sets, sizes, window boundaries, and parallelism values.
func FuzzFind(f *testing.F) {
	f.Add([]byte("alpha"), []byte("alpha"), []byte("beta!"), uint16(8), uint16(8), uint8(1), true)
	f.Add(bytes.Repeat([]byte("a"), 128), bytes.Repeat([]byte("a"), 128), bytes.Repeat([]byte("b"), 128), uint16(16), uint16(16), uint8(4), false)
	f.Add([]byte{}, []byte{}, []byte("x"), uint16(4), uint16(4), uint8(2), true)

	f.Fuzz(func(t *testing.T, p1, p2, p3 []byte, pref, suff uint16, par uint8, includeEmpty bool) {
		// Cap payload sizes so fuzz iterations stay fast.
		if len(p1) > 4096 || len(p2) > 4096 || len(p3) > 4096 {
			return
		}
		dir := t.TempDir()
		inputs := map[string][]byte{
			filepath.Join(dir, "f1.bin"):         p1,
			filepath.Join(dir, "sub", "f2.bin"):  p2,
			filepath.Join(dir, "sub", "f3.bin"):  p3,
			filepath.Join(dir, "deep", "f4.bin"): p1, // guarantees duplicate pair when p1 accepted
		}
		for p, data := range inputs {
			writeFile(t, p, data)
		}

		opts := Options{
			IncludeEmpty: includeEmpty,
			PrefixBytes:  int64(pref%512) + 1,
			SuffixBytes:  int64(suff%512) + 1,
			Parallelism:  int(par%4) + 1,
		}
		res, err := Find(context.Background(), []string{dir}, opts)
		if err != nil {
			t.Fatalf("Find: %v", err)
		}

		// Reference ground truth by naive full-file SHA-256.
		type oracleKey struct {
			size int64
			hash Digest
		}
		oracle := make(map[oracleKey][]string)
		for p, data := range inputs {
			if len(data) == 0 && !includeEmpty {
				continue
			}
			k := oracleKey{size: int64(len(data)), hash: Digest(sha256.Sum256(data))}
			oracle[k] = append(oracle[k], p)
		}

		wantGroups := make(map[oracleKey][]string)
		var wantSaved int64
		for k, paths := range oracle {
			if len(paths) < 2 {
				continue
			}
			slices.Sort(paths)
			wantGroups[k] = paths
			wantSaved += k.size * int64(len(paths)-1)
		}

		if len(res.Groups) != len(wantGroups) {
			t.Fatalf("groups=%d, want %d", len(res.Groups), len(wantGroups))
		}
		if res.Stats.BytesSaved != wantSaved {
			t.Fatalf("BytesSaved=%d, want %d", res.Stats.BytesSaved, wantSaved)
		}
		for _, g := range res.Groups {
			k := oracleKey{size: g.Size, hash: g.Hash}
			want, ok := wantGroups[k]
			if !ok {
				t.Fatalf("unexpected group %+v", g)
			}
			if !slices.Equal(g.Files, want) {
				t.Fatalf("group files = %v, want %v", g.Files, want)
			}
		}
	})
}
