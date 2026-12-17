package journal

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// What the cell's data directory holds, by kind of file.
//
// The journal's durability story is told in sequences (clobber_journal_seq against
// clobber_shipped_seq) and that is the right unit for the recovery point. It says nothing about
// the disk the sequences live on, which is the other way a cell dies: a volume that fills stops
// accepting commands, and the postmortem question is always the same, which files grew and how
// old is the oldest thing we are still keeping. Sequences cannot answer it. This can.
//
// The layout it walks is the one the rest of this package writes:
//
//	<dir>/*.jrnl              segments, the active one last
//	<dir>/snapshots/*.snap    snapshots, two kept locally (ship.keepSnapshots)
//	<dir>/sealed*/            history sealed away at a behaviour version boundary
//	*.tmp                     a write that did not finish, anywhere under the directory
//
// Anything else under the directory is counted in Total and nowhere else, so the total is a real
// total and a file this package stops recognising cannot go missing from it silently.

// Group is one kind of file: how many, how much disk, and the age spread. The times are zero
// when Count is zero, and every caller has to check that rather than publish 1970.
type Group struct {
	Count  int
	Bytes  int64
	Oldest time.Time // modification time of the oldest file in the group
	Newest time.Time
}

// Survey is a directory reading, taken at Taken.
type Survey struct {
	Segments  Group
	Snapshots Group
	Sealed    Group
	Temps     Group
	Total     Group

	// The filesystem the directory sits on. Zero when statfs could not answer, which is not
	// an error worth failing a scrape over.
	DiskTotalBytes uint64
	DiskFreeBytes  uint64

	Taken time.Time
}

// add folds one file into a group.
func (g *Group) add(info fs.FileInfo) {
	g.Count++
	g.Bytes += info.Size()
	mod := info.ModTime()
	if g.Oldest.IsZero() || mod.Before(g.Oldest) {
		g.Oldest = mod
	}
	if mod.After(g.Newest) {
		g.Newest = mod
	}
}

// SurveyDir walks a cell's data directory and reports what is in it, by kind.
//
// One walk, no reads: every number comes from the directory entries' own metadata, so the cost
// is a stat per file and nothing proportional to the bytes. A file that vanishes mid walk (the
// shipper prunes a segment, a snapshot's temp is renamed) is skipped rather than failing the
// survey, because a scrape that errors on a healthy race reports an outage that is not there.
func SurveyDir(dir string) (Survey, error) {
	s := Survey{Taken: time.Now()}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// A directory that disappeared under us is the shipper doing its job. Anything
			// else at the root is a real problem and is returned.
			if os.IsNotExist(err) && path != dir {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		s.Total.add(info)
		name := d.Name()
		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			rel = path
		}
		switch {
		case strings.HasSuffix(name, ".tmp"):
			s.Temps.add(info)
		case strings.HasPrefix(rel, sealedPrefix):
			s.Sealed.add(info)
		case strings.HasSuffix(name, snapshotExt):
			s.Snapshots.add(info)
		case strings.HasSuffix(name, segmentExt):
			s.Segments.add(info)
		}
		return nil
	})
	if err != nil {
		return Survey{}, err
	}
	var st syscall.Statfs_t
	if statErr := syscall.Statfs(dir, &st); statErr == nil {
		s.DiskTotalBytes = uint64(st.Bsize) * st.Blocks
		s.DiskFreeBytes = uint64(st.Bsize) * st.Bavail
	}
	return s, nil
}

// sealedPrefix is how the upgrade path names the directories it moves history into: "sealed-bv2"
// when the outgoing behaviour version could be read, plain "sealed" when it could not (see
// gateway.sealedSubdir). Matching the prefix rather than either name keeps every past and future
// boundary in the group.
const sealedPrefix = "sealed"
