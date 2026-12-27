package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/benbjohnson/litestream"
	"github.com/superfly/ltx"
)

// txRange names an LTX file within a level.
type txRange struct{ min, max ltx.TXID }

// resetForeignState removes the local LTX files of db when they belong to
// another history than the replica's, so that the first sync uploads a full
// image. Litestream compares only TXIDs: it would append WAL segments that
// do not follow the replica's last one, or fail on the segments between,
// which it no longer has.
//
// It compares the newest file both sides hold: a segment is uploaded as it
// is, so in one history the two are the same bytes. It must run before
// db.Open.
func (m *Manager) resetForeignState(ctx context.Context, name string, db *litestream.DB) error {
	local, err := listLocal(db)
	if err != nil || len(local.files) == 0 {
		return err
	}
	follows, err := local.followedBy(ctx, db)
	if err != nil || follows {
		return err
	}
	m.log.Warn("backup: the local Litestream directory does not match the replica, as when it was put back beside its database after another ran in its place, or the replica was purged; replication starts over from a full image",
		"replica", name)
	return db.ResetLocalState(ctx)
}

// localFiles are the LTX files in the directory beside a database.
type localFiles struct {
	files  map[txRange]bool
	first  ltx.TXID // the lowest TXID in them
	oldest ltx.TXID // the lowest and the highest MaxTXID among them
	newest ltx.TXID
}

func listLocal(db *litestream.DB) (localFiles, error) {
	l := localFiles{files: map[txRange]bool{}}
	ents, err := os.ReadDir(db.LTXLevelDir(0))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return l, err
	}
	for _, e := range ents {
		minTXID, maxTXID, err := ltx.ParseFilename(e.Name())
		if err != nil {
			continue
		}
		if len(l.files) == 0 {
			l.first, l.oldest = minTXID, maxTXID
		}
		l.first, l.oldest, l.newest = min(l.first, minTXID), min(l.oldest, maxTXID), max(l.newest, maxTXID)
		l.files[txRange{minTXID, maxTXID}] = true
	}
	return l, nil
}

// followedBy reports whether Litestream can go on from db's replica with
// the local files.
func (l localFiles) followedBy(ctx context.Context, db *litestream.DB) (bool, error) {
	client := db.Replica.Client
	// Listed from the oldest local file on, the level shows the few segments
	// both hold. The first sync goes to the snapshot level alone.
	var top ltx.TXID
	for _, from := range []struct {
		level int
		seek  ltx.TXID
	}{{0, l.oldest}, {litestream.SnapshotLevel, 0}, {0, 0}} {
		shared, head, err := l.compare(ctx, client, from.level, from.seek)
		if err != nil {
			return false, err
		}
		if head > l.newest {
			return true, nil // Litestream replaces the files of a database behind its replica
		}
		if shared != nil {
			return sameLTXFile(ctx, client, shared, db.LTXPath(0, shared.MinTXID, shared.MaxTXID))
		}
		top = max(top, head)
	}
	// Nothing shared: the files the replica has are trimmed here, and the
	// next one it needs must be here.
	if l.first <= top+1 {
		return true, nil
	}
	// Some providers list a new object only seconds later, but serve it at
	// once.
	name := db.LTXPath(0, l.first, l.oldest)
	fi, err := os.Stat(name)
	if err != nil {
		return false, err
	}
	same, err := sameLTXFile(ctx, client, &ltx.FileInfo{MinTXID: l.first, MaxTXID: l.oldest, Size: fi.Size()}, name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if same {
		// Litestream would take its position from the same listings.
		db.Replica.SetPos(ltx.Pos{TXID: l.oldest})
	}
	return same, err
}

// compare lists a level of the replica from seek on and returns the newest
// file that is among the local ones too, and the level's highest TXID. It
// stops at a TXID past the local ones.
func (l localFiles) compare(ctx context.Context, client litestream.ReplicaClient, level int, seek ltx.TXID) (shared *ltx.FileInfo, head ltx.TXID, err error) {
	itr, err := client.LTXFiles(ctx, level, seek, false)
	if err != nil {
		return nil, 0, err
	}
	for head <= l.newest && itr.Next() {
		info := itr.Item()
		head = max(head, info.MaxTXID)
		if l.files[txRange{info.MinTXID, info.MaxTXID}] && (shared == nil || info.MaxTXID > shared.MaxTXID) {
			shared = info
		}
	}
	return shared, head, errors.Join(itr.Err(), itr.Close())
}

// sameLTXFile compares a replica's file with the local one at path by size
// and by trailer, which ends in a checksum over the whole file.
func sameLTXFile(ctx context.Context, client litestream.ReplicaClient, info *ltx.FileInfo, path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	if fi.Size() != info.Size || info.Size < ltx.TrailerSize {
		return false, nil
	}
	var local, remote [ltx.TrailerSize]byte
	if _, err := f.ReadAt(local[:], fi.Size()-ltx.TrailerSize); err != nil {
		return false, err
	}
	rc, err := client.OpenLTXFile(ctx, info.Level, info.MinTXID, info.MaxTXID, info.Size-ltx.TrailerSize, ltx.TrailerSize)
	if err != nil {
		return false, fmt.Errorf("open ltx file %s: %w", ltx.FormatFilename(info.MinTXID, info.MaxTXID), err)
	}
	defer rc.Close()
	if _, err := io.ReadFull(rc, remote[:]); err != nil {
		return false, fmt.Errorf("read ltx file %s: %w", ltx.FormatFilename(info.MinTXID, info.MaxTXID), err)
	}
	return bytes.Equal(local[:], remote[:]), nil
}
