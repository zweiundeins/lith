package backup

import (
	"context"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"testing"

	"github.com/benbjohnson/litestream"
	"github.com/superfly/ltx"
)

// The segments of an attached replica are listed as runs: Litestream sees
// the same gaps and the same newest file, in a list that does not grow with
// the history.
func TestSegmentsAreListedAsRuns(t *testing.T) {
	t.Parallel()
	rnd := rand.New(rand.NewPCG(1, 2))
	for round := range 500 {
		var files []*ltx.FileInfo
		next, runs := ltx.TXID(1+rnd.IntN(3)), 0
		for range rnd.IntN(30) {
			if len(files) == 0 {
				runs++
			} else if gap := rnd.IntN(4); gap == 0 {
				next += ltx.TXID(1 + rnd.IntN(3))
				runs++
			}
			end := next + ltx.TXID(rnd.IntN(3))
			files = append(files, &ltx.FileInfo{MinTXID: next, MaxTXID: end})
			next = end + 1
		}
		got, err := listAll(&runIterator{FileIterator: ltx.NewFileInfoSliceIterator(files)})
		if err != nil {
			t.Fatal(err)
		}
		covered := func(infos []*ltx.FileInfo) (ids []ltx.TXID) {
			for _, i := range infos {
				for id := i.MinTXID; id <= i.MaxTXID; id++ {
					ids = append(ids, id)
				}
			}
			return ids
		}
		if !slices.Equal(covered(got), covered(files)) || len(got) > 2*runs {
			t.Fatalf("round %d: %d runs listed as %d files that cover %v, want %v", round, runs, len(got), covered(got), covered(files))
		}
		if len(files) > 0 && got[len(got)-1] != files[len(files)-1] {
			t.Fatalf("round %d: the newest file is not listed as it is", round)
		}
	}
	itr, err := (&deleteCounter{ReplicaClient: segments(5000), runs: true}).LTXFiles(bg, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := listAll(itr); err != nil || len(got) != 2 {
		t.Errorf("5000 segments in a row are listed as %d files, %v; want 2", len(got), err)
	}
}

// segmentsClient lists WAL segments, as many as segments is asked for.
type segmentsClient struct {
	litestream.ReplicaClient
	files []*ltx.FileInfo
}

func segments(n int) segmentsClient {
	var c segmentsClient
	for i := range n {
		c.files = append(c.files, &ltx.FileInfo{MinTXID: ltx.TXID(i + 1), MaxTXID: ltx.TXID(i + 1)})
	}
	return c
}

func (c segmentsClient) LTXFiles(context.Context, int, ltx.TXID, bool) (ltx.FileIterator, error) {
	return ltx.NewFileInfoSliceIterator(c.files), nil
}

// A segment missing in the middle of the replica is uploaded again at the
// next Attach while the directory beside the database still has it.
func TestAttachUploadsALostSegmentAgain(t *testing.T) {
	t.Parallel()
	m := newManager(t)
	path := filepath.Join(t.TempDir(), "app.db")
	db, detach := replicated(t, m, "app", path)
	for i := range 6 {
		syncEach(t, m, "app", db, `INSERT INTO notes (body) VALUES (?)`, fmt.Sprint(i))
	}
	shutdown(t, db, detach)
	c := m.newClient("app")
	before := levelFiles(t, c, 0)
	if err := c.DeleteLTXFiles(bg, before[2:3]); err != nil {
		t.Fatal(err)
	}
	db, detach = attached(t, m, path)
	shutdown(t, db, detach)
	lost := before[2]
	if !slices.ContainsFunc(levelFiles(t, c, 0), func(i *ltx.FileInfo) bool {
		return i.MinTXID == lost.MinTXID && i.MaxTXID == lost.MaxTXID
	}) {
		t.Errorf("segment %s is still missing", ltx.FormatFilename(lost.MinTXID, lost.MaxTXID))
	}
	if err := m.VerifyRestore(bg, "app"); err != nil {
		t.Error(err)
	}
}
