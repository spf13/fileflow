package fileflow

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkCopy(b *testing.B) {
	tmpDir := b.TempDir()
	src := filepath.Join(tmpDir, "src.bin")
	dst := filepath.Join(tmpDir, "dst.bin")

	const size = 10 * 1024 * 1024
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(src, data, 0644); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.SetBytes(size)
	b.ResetTimer()
	for b.Loop() {
		final, err := Copy(src, dst)
		if err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		if err := os.Remove(final); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

// BenchmarkCopySmall measures a 4 KiB copy into a fresh destination. The
// cleanup removal runs outside the timed section, so it adds neither latency
// nor allocations to the measurement.
func BenchmarkCopySmall(b *testing.B) {
	tmpDir := b.TempDir()
	src := filepath.Join(tmpDir, "src.bin")
	dst := filepath.Join(tmpDir, "dst.bin")

	const size = 4 << 10
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(src, data, 0644); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.SetBytes(size)
	b.ResetTimer()
	for b.Loop() {
		final, err := Copy(src, dst)
		if err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		if err := os.Remove(final); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

// BenchmarkMoveSameFS measures a 4 KiB same-filesystem move. It alternates
// between two names so each iteration consumes the previous destination and
// nothing needs cleaning up inside the timed section.
func BenchmarkMoveSameFS(b *testing.B) {
	tmpDir := b.TempDir()
	a := filepath.Join(tmpDir, "a.bin")
	bb := filepath.Join(tmpDir, "b.bin")

	const size = 4 << 10
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(a, data, 0644); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.SetBytes(size)
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		src, dst := a, bb
		if i%2 == 1 {
			src, dst = bb, a
		}
		if _, err := Move(src, dst); err != nil {
			b.Fatal(err)
		}
	}
}

// benchEqualPair benchmarks Equal over two files of size bytes. When differ
// is set the second file differs in its last byte, so the benchmark measures
// a near-complete comparison that ends in a mismatch.
func benchEqualPair(b *testing.B, size int, differ bool) {
	b.Helper()
	tmpDir := b.TempDir()
	f1 := filepath.Join(tmpDir, "a.bin")
	f2 := filepath.Join(tmpDir, "b.bin")
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		b.Fatal(err)
	}
	other := data
	if differ {
		other = append([]byte(nil), data...)
		other[len(other)-1] ^= 0xff
	}
	if err := os.WriteFile(f1, data, 0644); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(f2, other, 0644); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(int64(size))
	b.ResetTimer()
	for b.Loop() {
		got, err := Equal(f1, f2)
		if err != nil {
			b.Fatal(err)
		}
		if got == differ {
			b.Fatalf("Equal() = %v; want %v", got, !differ)
		}
	}
}

func BenchmarkEqual(b *testing.B) { benchEqualPair(b, 1<<20, false) }

// BenchmarkEqualSmall measures a comparison that fits in one read round.
func BenchmarkEqualSmall(b *testing.B) { benchEqualPair(b, 4<<10, false) }

// BenchmarkEqualLarge measures a comparison of two 64 MiB files.
func BenchmarkEqualLarge(b *testing.B) { benchEqualPair(b, 64<<20, false) }

// BenchmarkEqualMismatch measures two equal-sized files that differ in the
// final byte.
func BenchmarkEqualMismatch(b *testing.B) { benchEqualPair(b, 1<<20, true) }

func BenchmarkReplace(b *testing.B) {
	tmpDir := b.TempDir()
	dst := filepath.Join(tmpDir, "dst.bin")
	const size = 1 * 1024 * 1024
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0644); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(size)
	b.ResetTimer()
	for b.Loop() {
		src := filepath.Join(tmpDir, "src.bin")
		if err := os.WriteFile(src, data, 0644); err != nil {
			b.Fatal(err)
		}
		if _, err := Replace(src, dst); err != nil {
			b.Fatal(err)
		}
	}
}
