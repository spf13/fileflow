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

package fileflow

import (
	"context"
	"os"
	"path/filepath"
	"sync"
)

// removeClaim is one in-flight removal: the files its caller is about to
// delete, the names it reserves, and the channel closed when it ends.
type removeClaim struct {
	infos  []os.FileInfo
	bases  []string
	weak   []bool
	usable []bool
	done   chan struct{}
}

var (
	removeClaimsMu sync.Mutex
	removeClaims   []*removeClaim
)

// lockRemove claims paths for the caller's removal and returns the function
// that releases them. It waits for a conflicting claim to end, and fails only
// when ctx ends first. Two claims conflict on the same file, or on the same
// name across weak filesystems. See [Move] for what the guard covers.
//
// infos must come from an open file's Stat, not from a path's Lstat: on
// Windows os.SameFile may open the file again.
//
// The mutex guards the claim list only, never a system call. A waiting caller
// holds no claim and retries, so a cycle of claims cannot deadlock.
func lockRemove(ctx context.Context, paths []string, infos []os.FileInfo) (func(), error) {
	claim := &removeClaim{
		infos:  infos,
		bases:  make([]string, len(paths)),
		weak:   make([]bool, len(paths)),
		usable: make([]bool, len(paths)),
		done:   make(chan struct{}),
	}
	// Names and filesystem identity are worked out before the mutex: each is a
	// system call, and the mutex must not span one.
	for i, path := range paths {
		base := filepath.Base(path)
		if nameNeedsExpansion(base) {
			base = filepath.Base(expandEntryPath(path))
		}
		claim.bases[i] = base
		if infos[i] != nil {
			usable := identityUsableFunc(path)
			// Unknown identity still compares settled inode evidence for
			// conflicts (failing closed) and also keeps name-fold matching.
			claim.usable[i] = usable != identityStateUnusable
			claim.weak[i] = weakFromUsableFunc(path, usable) != identityStateUsable
		}
	}
	for {
		removeClaimsMu.Lock()
		var wait <-chan struct{}
		for _, other := range removeClaims {
			if claim.conflicts(other) {
				wait = other.done
				break
			}
		}
		if wait == nil {
			removeClaims = append(removeClaims, claim)
			removeClaimsMu.Unlock()
			return claim.release, nil
		}
		removeClaimsMu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// release drops a claim and wakes its waiters.
func (c *removeClaim) release() {
	removeClaimsMu.Lock()
	for i, other := range removeClaims {
		if other == c {
			removeClaims = append(removeClaims[:i], removeClaims[i+1:]...)
			break
		}
	}
	removeClaimsMu.Unlock()
	close(c.done)
}

// conflicts reports whether another claim covers one of this claim's files.
func (c *removeClaim) conflicts(other *removeClaim) bool {
	for i, info := range c.infos {
		for j, oinfo := range other.infos {
			if c.usable[i] && other.usable[j] && sameInodeFunc(info, oinfo) {
				return true
			}
			if c.weak[i] && other.weak[j] && namesFold(c.bases[i], other.bases[j]) {
				return true
			}
		}
	}
	return false
}
