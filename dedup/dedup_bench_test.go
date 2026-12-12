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
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// BenchmarkFindDuplicates compares the staged fclones-style pipeline against a
// naive full-file SHA-256 baseline over a realistic fixture tree containing
// unique sizes, same-size distinct prefixes, same-prefix distinct suffixes,
// and true duplicates.
func BenchmarkFindDuplicates(b *testing.B) {
	const (
		fileSize    = 256 * 1024 // 256 KiB per file
		nUniqueSize = 40
		nDiffPrefix = 40
		nDiffSuffix = 40
		nDupPairs   = 10 // 20 files = 10 true duplicate pairs
	)

	dir := b.TempDir()
	writeBenchFile := func(rel string, data []byte) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			b.Fatal(err)
		}
	}

	// 1. Unique sizes (eliminated in Stage 1 with zero content reads).
	for i := range nUniqueSize {
		writeBenchFile(
			fmt.Sprintf("unique/u%03d.bin", i),
			makePayload(fileSize+i+1, byte(i), 1, 1),
		)
	}
	// 2. Same size, unique prefixes (eliminated in Stage 3 after reading 16 KiB).
	for i := range nDiffPrefix {
		writeBenchFile(
			fmt.Sprintf("prefix/p%03d.bin", i),
			makePayload(fileSize, byte(i+1), 2, 2),
		)
	}
	// 3. Same size & same prefix, unique suffixes (eliminated in Stage 4 after 16+16 KiB).
	for i := range nDiffSuffix {
		writeBenchFile(
			fmt.Sprintf("suffix/s%03d.bin", i),
			makePayload(fileSize, 0xfe, 3, byte(i+1)),
		)
	}
	// 4. True duplicates (only these 20 files reach Stage 5 full SHA-256).
	for i := range nDupPairs {
		data := makePayload(fileSize, byte(0x80+i), byte(i), byte(0x80+i))
		writeBenchFile(fmt.Sprintf("dups/a/d%03d.bin", i), data)
		writeBenchFile(fmt.Sprintf("dups/b/d%03d.bin", i), data)
	}

	b.Run("Staged", func(b *testing.B) {
		b.ReportAllocs()
		var last Stats
		for b.Loop() {
			res, err := Find(context.Background(), []string{dir}, Options{})
			if err != nil {
				b.Fatal(err)
			}
			if len(res.Groups) != nDupPairs {
				b.Fatalf("groups = %d, want %d", len(res.Groups), nDupPairs)
			}
			last = res.Stats
		}
		b.ReportMetric(float64(last.SizeEliminated), "size_elim")
		b.ReportMetric(float64(last.PrefixEliminated), "prefix_elim")
		b.ReportMetric(float64(last.SuffixEliminated), "suffix_elim")
		b.ReportMetric(float64(last.FullHashed), "full_hashed")
	})

	b.Run("NaiveFullHash", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			groups, err := naiveFullHashDuplicates(dir)
			if err != nil {
				b.Fatal(err)
			}
			if groups != nDupPairs {
				b.Fatalf("groups = %d, want %d", groups, nDupPairs)
			}
		}
	})
}

func naiveFullHashDuplicates(root string) (int, error) {
	byHash := make(map[Digest][]string)
	buf := make([]byte, DefaultBufferSize)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, cerr := io.CopyBuffer(h, f, buf)
		_ = f.Close()
		if cerr != nil {
			return cerr
		}
		var sum Digest
		h.Sum(sum[:0])
		byHash[sum] = append(byHash[sum], p)
		return nil
	})
	if err != nil {
		return 0, err
	}
	groups := 0
	for _, paths := range byHash {
		if len(paths) >= 2 {
			groups++
		}
	}
	return groups, nil
}
