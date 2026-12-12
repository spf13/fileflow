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

// Package dedup implements a staged, low-I/O duplicate-file finder in pure Go.
//
// The staged elimination pipeline is ported from the core algorithm of fclones
// (https://github.com/pkolaczk/fclones, MIT License, Copyright (c) Piotr Kołaczkowski)
// and adapted to idiomatic Go with safe, non-destructive filesystem semantics.
//
// # Staged Pipeline
//
// [Find] narrows candidate files through six progressively more expensive
// stages so unique files incur little or no content I/O:
//
//   - Stage 0 (Walk & Filter): Context-aware, bounded-parallel directory walk
//     that skips symlinks, FIFOs, sockets, and device nodes, applies size
//     bounds, include/exclude globs, and optional predicates, and deduplicates
//     overlapping root paths.
//   - Stage 1 (Size Grouping): Groups scanned files by exact byte size and
//     immediately discards unique sizes with zero file opens.
//   - Stage 2 (Inode / Hard-Link Grouping): Collapses hard links sharing the
//     same underlying file identity (device + inode on Unix; volume + file
//     index on Windows) so already-linked paths are never flagged as duplicate
//     waste and each physical file is hashed at most once.
//   - Stage 3 (Prefix Hash): Hashes the first [Options.PrefixBytes] (default
//     16 KiB) of each candidate and drops unique prefixes. Files no larger than
//     PrefixBytes are fully verified in this single pass and bypass Stages 4
//     and 5.
//   - Stage 4 (Suffix Hash): For surviving files larger than
//     PrefixBytes + SuffixBytes, hashes the last [Options.SuffixBytes] (default
//     16 KiB) and drops unique suffixes.
//   - Stage 5 (Full Content Hash): Streams the full contents of remaining
//     candidates through SHA-256 using pooled 256 KiB buffers and emits
//     verified duplicate [Group] values alongside [Stats].
//
// # Safety
//
// Package dedup is strictly read-only: it never modifies, renames, or deletes
// files. Symlinks are never followed during walking or opening, special files
// (including FIFOs) are never opened in a blocking mode, and files whose size
// changes concurrently while being hashed are rejected with [ErrFileChanged].
package dedup
