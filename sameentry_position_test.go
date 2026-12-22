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
	"path/filepath"
	"testing"
)

// mountTablePosition is the position Linux and Windows build from an absolute
// root: the mount's root field, or a volume's root, joined with the path below
// the mount point.
func mountTablePosition(root, below string) string {
	return foldRel(filepath.Join(root, below))
}

// mountRootPosition is the position mountRelative builds on macOS: the path
// relative to the folder the mount exposes.
func mountRootPosition(mountRoot, path string) string {
	rel, err := filepath.Rel(mountRoot, path)
	if err != nil {
		return ""
	}
	return foldRel(rel)
}

// TestPositionSuffixMountPositions feeds positionSuffix the positions each
// platform's mountRelative produces. One share mounted at two depths locates its
// file as "photos/a.jpg" through the mount of the share's root and as "a.jpg"
// through the mount of the photos folder, so the two positions must compare as
// one file however the platform spells them.
func TestPositionSuffixMountPositions(t *testing.T) {
	tests := []struct {
		name        string
		long, short string
		want        bool
	}{
		// Positions built from the mount table's root: a leading separator on
		// Linux and Windows before the fix.
		{"mount table subfolder", mountTablePosition("/", "/photos/a.jpg"), mountTablePosition("/", "/a.jpg"), true},
		{"mount table share root", mountTablePosition("/", "/photos/a.jpg"), mountTablePosition("/", "/photos/a.jpg"), true},
		{"mount table equal depth", mountTablePosition("/", "/one/report.txt"), mountTablePosition("/", "/two/report.txt"), false},
		{"mount table file at the mount root", mountTablePosition("/sub/a.jpg", ""), mountTablePosition("/a.jpg", ""), true},
		{"mount table element prefix", mountTablePosition("/", "/ab/x"), mountTablePosition("/", "/b/x"), false},
		// Positions relative to the mount's root, as macOS builds them.
		{"mount root subfolder", mountRootPosition("/mnt/A", "/mnt/A/photos/a.jpg"), mountRootPosition("/mnt/B", "/mnt/B/a.jpg"), true},
		{"mount root equal depth", mountRootPosition("/mnt/A", "/mnt/A/one/report.txt"), mountRootPosition("/mnt/B", "/mnt/B/two/report.txt"), false},
		{"mount root element prefix", mountRootPosition("/mnt/A", "/mnt/A/ab/x"), mountRootPosition("/mnt/B", "/mnt/B/b/x"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// One whole position ends with the other, as entryMatchOf tries
			// both orders; a suffix relation only holds one way round.
			if got := positionSuffix(tt.long, tt.short) || positionSuffix(tt.short, tt.long); got != tt.want {
				t.Errorf("positionSuffix(%q, %q) or its reverse = %v; want %v", tt.long, tt.short, got, tt.want)
			}
		})
	}
}
