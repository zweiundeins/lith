package backup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/benbjohnson/litestream"
	lss3 "github.com/benbjohnson/litestream/s3"
	"github.com/superfly/ltx"
)

// With Config.AsOf the Manager reads a versioned bucket as it was listed
// just before that second: a key's state is its newest version or delete
// marker before it. One rule covers objects deleted, overwritten and added
// since. Nothing here can write: asOfClient refuses litestream's writes, and
// versionsAPI has no writing call.

// readOnly is the error of a call that writes while Config.AsOf is set, nil
// without it.
func (m *Manager) readOnly() error {
	if m.cfg.AsOf.IsZero() {
		return nil
	}
	return m.asOfError()
}

func (m *Manager) asOfError() error {
	unset := "Config.AsOf"
	if m.cfg.asOfVar != "" {
		unset = "the environment variable " + m.cfg.asOfVar
	}
	return fmt.Errorf("the Manager only reads the bucket as of %s: unset %s to replicate again", m.cfg.AsOf.UTC().Format(time.RFC3339), unset)
}

// versionsAPI is the part of the S3 API that reads object versions.
type versionsAPI interface {
	ListObjectVersions(ctx context.Context, in *s3.ListObjectVersionsInput, opts ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error)
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

func (m *Manager) versions(ctx context.Context) (versionsAPI, error) {
	api, err := m.multipart(ctx)
	if err != nil {
		return nil, err
	}
	v, ok := api.(versionsAPI)
	if !ok {
		return nil, errors.New("the S3 client cannot list versions")
	}
	return v, nil
}

// listVersions hands every page of the listing in to page until page
// returns false. It has no limit on the pages: a busy replica on a versioned
// bucket holds millions of versions and markers.
func listVersions(ctx context.Context, api versionsAPI, in *s3.ListObjectVersionsInput, page func(*s3.ListObjectVersionsOutput) bool) error {
	for {
		out, err := api.ListObjectVersions(ctx, in)
		if err != nil {
			return fmt.Errorf("list object versions: %w", err)
		}
		if !page(out) || !aws.ToBool(out.IsTruncated) {
			return nil
		}
		key, id := out.NextKeyMarker, out.NextVersionIdMarker
		if aws.ToString(id) == "" {
			id = nil // S3 refuses an empty one
		}
		if aws.ToString(key) == "" || aws.ToString(key) == aws.ToString(in.KeyMarker) && aws.ToString(id) == aws.ToString(in.VersionIdMarker) {
			return errors.New("list object versions: the listing is truncated but does not move on")
		}
		in.KeyMarker, in.VersionIdMarker = key, id
	}
}

// asOfClient reads a replica as the bucket listed it just before asOf. It
// embeds no client, so a v0.3 replica's generations are not seen.
type asOfClient struct {
	m    *Manager
	root string // the key prefix of the replica, without a slash
	log  *slog.Logger

	mu  sync.Mutex
	ids map[levelRange]string // the version of each file LTXFiles returned
}

// levelRange names an LTX file.
type levelRange struct {
	level int
	txRange
}

var _ litestream.ReplicaClient = (*asOfClient)(nil)

func (m *Manager) asOfClient(name string) litestream.ReplicaClient {
	return &asOfClient{m: m, root: path.Join(m.cfg.Prefix, name), log: m.log, ids: map[levelRange]string{}}
}

func (c *asOfClient) Type() string               { return lss3.ReplicaClientType }
func (c *asOfClient) Init(context.Context) error { return nil }
func (c *asOfClient) SetLogger(l *slog.Logger)   { c.log = l }

func (c *asOfClient) WriteLTXFile(context.Context, int, ltx.TXID, ltx.TXID, io.Reader) (*ltx.FileInfo, error) {
	return nil, c.m.asOfError()
}

func (c *asOfClient) DeleteLTXFiles(context.Context, []*ltx.FileInfo) error {
	return c.m.asOfError()
}

func (c *asOfClient) DeleteAll(context.Context) error { return c.m.asOfError() }

// keyState is the newest entry of a key before asOf.
type keyState struct {
	at      time.Time
	deleted bool // the entry is a delete marker
	latest  bool // it is the key's current one
	id      string
	size    int64
	etag    string
}

// before reports whether o came after s. S3 stamps whole seconds and the SDK
// parts versions from delete markers, so within one second a delete wins,
// except over the key's current version. Two versions come newest first.
func (s keyState) before(o keyState) bool {
	if !s.at.Equal(o.at) {
		return s.at.Before(o.at)
	}
	return !s.latest && (o.latest || o.deleted && !s.deleted)
}

// LTXFiles lists the files of a level as of asOf, in TXID order. The whole
// level is listed first: S3 gives a key's versions newest first, which may
// run over a page.
func (c *asOfClient) LTXFiles(ctx context.Context, level int, seek ltx.TXID, useMetadata bool) (ltx.FileIterator, error) {
	api, err := c.m.versions(ctx)
	if err != nil {
		return nil, err
	}
	prefix := s3KeyPrefix(c.root, level)
	cutoff := c.m.cfg.AsOf.Truncate(time.Second)
	states := map[txRange]keyState{}
	replaced := map[txRange]bool{} // true when the sizes differ too
	add := func(key *string, at *time.Time, s keyState) {
		s.at = aws.ToTime(at)
		minTXID, maxTXID, err := ltx.ParseFilename(strings.TrimPrefix(aws.ToString(key), prefix))
		if err != nil || minTXID < seek || !s.at.Before(cutoff) {
			return
		}
		file := txRange{minTXID, maxTXID}
		old, seen := states[file]
		if seen && !old.deleted && !s.deleted && old.etag != s.etag {
			replaced[file] = replaced[file] || old.size != s.size
		}
		if !seen || old.before(s) {
			states[file] = s
		}
	}
	in := &s3.ListObjectVersionsInput{Bucket: aws.String(c.m.cfg.Bucket), Prefix: aws.String(prefix)}
	if seek > 0 {
		in.KeyMarker = aws.String(prefix + seek.String())
	}
	err = listVersions(ctx, api, in, func(out *s3.ListObjectVersionsOutput) bool {
		for _, v := range out.Versions {
			add(v.Key, v.LastModified, keyState{latest: aws.ToBool(v.IsLatest), id: aws.ToString(v.VersionId), size: aws.ToInt64(v.Size), etag: aws.ToString(v.ETag)})
		}
		for _, d := range out.DeleteMarkers {
			add(d.Key, d.LastModified, keyState{latest: aws.ToBool(d.IsLatest), deleted: true})
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	other := 0
	for _, differs := range replaced {
		if differs {
			other++
		}
	}
	if other > 0 {
		c.log.Warn("backup: objects had been replaced by other content before AsOf, as after a purge, or by an attacker if AsOf is too late", "replica", c.root, "level", level, "objects", other)
	}
	if same := len(replaced) - other; same > 0 {
		// Under SSE-KMS an ETag is no digest of the content.
		c.log.Warn("backup: objects had been written again with the same size and another ETag before AsOf: a repeated upload if the bucket encrypts with KMS keys, else other content, as by an attacker if AsOf is too late", "replica", c.root, "level", level, "objects", same)
	}

	infos := make([]*ltx.FileInfo, 0, len(states))
	c.mu.Lock()
	for file, s := range states {
		if s.deleted {
			continue
		}
		c.ids[levelRange{level, file}] = s.id
		infos = append(infos, &ltx.FileInfo{Level: level, MinTXID: file.min, MaxTXID: file.max, Size: s.size, CreatedAt: s.at.UTC()})
	}
	c.mu.Unlock()
	slices.SortFunc(infos, func(a, b *ltx.FileInfo) int {
		return cmp.Or(cmp.Compare(a.MinTXID, b.MinTXID), cmp.Compare(a.MaxTXID, b.MaxTXID))
	})
	if useMetadata {
		if err := c.exactTimes(ctx, api, infos); err != nil {
			return nil, err
		}
	}
	return ltx.NewFileInfoSliceIterator(infos), nil
}

// asOfHeads is the number of HEAD requests at once, litestream's own.
const asOfHeads = lss3.DefaultMetadataConcurrency

// exactTimes sets the times litestream stored with the objects, which a
// listing does not have.
func (c *asOfClient) exactTimes(ctx context.Context, api versionsAPI, infos []*ltx.FileInfo) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(asOfHeads, len(infos)) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= len(infos) {
					return
				}
				key, id, _ := c.version(infos[i].Level, infos[i].MinTXID, infos[i].MaxTXID)
				out, err := api.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(c.m.cfg.Bucket), Key: key, VersionId: id})
				if err != nil {
					cancel(fmt.Errorf("head %s version %s: %w", *key, *id, err))
					return
				}
				if at, err := time.Parse(time.RFC3339Nano, out.Metadata[lss3.MetadataKeyTimestamp]); err == nil {
					infos[i].CreatedAt = at
				}
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

func (c *asOfClient) version(level int, minTXID, maxTXID ltx.TXID) (key, id *string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.ids[levelRange{level, txRange{minTXID, maxTXID}}]
	return aws.String(s3KeyPrefix(c.root, level) + ltx.FormatFilename(minTXID, maxTXID)), aws.String(v), ok
}

// OpenLTXFile opens a file that LTXFiles returned.
func (c *asOfClient) OpenLTXFile(ctx context.Context, level int, minTXID, maxTXID ltx.TXID, offset, size int64) (io.ReadCloser, error) {
	key, id, ok := c.version(level, minTXID, maxTXID)
	if !ok {
		return nil, os.ErrNotExist
	}
	api, err := c.m.versions(ctx)
	if err != nil {
		return nil, err
	}
	rng := fmt.Sprintf("bytes=%d-", offset)
	if size > 0 {
		rng += fmt.Sprint(offset + size - 1)
	}
	out, err := api.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(c.m.cfg.Bucket), Key: key, VersionId: id, Range: aws.String(rng)})
	if code := errorCode(err); code == "NoSuchKey" || code == "NoSuchVersion" {
		return nil, fmt.Errorf("get %s version %s: %w: %w", *key, *id, os.ErrNotExist, err)
	} else if err != nil {
		return nil, fmt.Errorf("get %s version %s: %w", *key, *id, err)
	}
	return out.Body, nil
}

// versionNames hands the first path elements under prefix that hold a
// version or a delete marker to name.
func (m *Manager) versionNames(ctx context.Context, prefix string, name func(string)) error {
	api, err := m.versions(ctx)
	if err != nil {
		return err
	}
	in := &s3.ListObjectVersionsInput{Bucket: aws.String(m.cfg.Bucket), Prefix: aws.String(prefix), Delimiter: aws.String("/")}
	return listVersions(ctx, api, in, func(out *s3.ListObjectVersionsOutput) bool {
		for _, p := range out.CommonPrefixes {
			name(aws.ToString(p.Prefix))
		}
		return true
	})
}

const (
	// emptiedTimeout and emptiedPages bound warnIfEmptied, which runs while
	// an app starts.
	emptiedTimeout = 10 * time.Second
	emptiedPages   = 5
)

// warnIfEmptied logs a warning when a replica with nothing to restore still
// has versions in the bucket: someone deleted it. It looks at the snapshots
// first, since the oldest segments may be markers alone. A key that may not
// list versions, or a provider without them, answers with an error, which
// is not worth a line in every new app's log.
func (m *Manager) warnIfEmptied(ctx context.Context, name string) {
	if m.cfg.Bucket == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, emptiedTimeout)
	defer cancel()
	api, err := m.versions(ctx)
	if err != nil {
		m.log.Debug("backup: cannot look for old versions of an empty replica", "replica", name, "error", err)
		return
	}
	for _, level := range []int{litestream.SnapshotLevel, 0} {
		var newest time.Time
		pages, more := 0, false
		in := &s3.ListObjectVersionsInput{Bucket: aws.String(m.cfg.Bucket), Prefix: aws.String(s3KeyPrefix(path.Join(m.cfg.Prefix, name), level))}
		err := listVersions(ctx, api, in, func(out *s3.ListObjectVersionsOutput) bool {
			for _, v := range out.Versions {
				if at := aws.ToTime(v.LastModified); at.After(newest) {
					newest = at
				}
			}
			pages++
			more = aws.ToBool(out.IsTruncated)
			return pages < emptiedPages
		})
		if err != nil && newest.IsZero() {
			m.log.Debug("backup: cannot look for old versions of an empty replica", "replica", name, "error", err)
			return
		}
		if !newest.IsZero() {
			from := "version_from"
			if more {
				from = "version_from_or_later" // the newest versions are listed last
			}
			m.log.Warn("backup: there is nothing to restore, but the bucket still holds old versions of this replica: it was purged, or someone deleted it. The app starts with an empty database. If nobody purged it, stop the app and restore with Config.AsOf",
				"replica", name, from, newest.UTC().Format(time.RFC3339))
			return
		}
	}
}

// asOfStall is how long a server may send nothing before a request of the
// AsOf client fails.
const asOfStall = time.Minute

// asOfHTTPClient has no limit on a whole request, which a large snapshot on
// a slow link would reach, only on every wait for the server.
func asOfHTTPClient(stall time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{Transport: stallTransport{stall: stall, next: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		MaxIdleConnsPerHost:   asOfHeads,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: stall,
	}}}
}

// stallTransport ends a response whose body brings nothing for stall.
type stallTransport struct {
	next  http.RoundTripper
	stall time.Duration
}

func (t stallTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	res, err := t.next.RoundTrip(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	b := &stallBody{ReadCloser: res.Body, cancel: cancel, stall: t.stall}
	res.Body = b
	return res, nil
}

type stallBody struct {
	io.ReadCloser
	cancel  context.CancelFunc
	stall   time.Duration
	stalled atomic.Bool
}

func (b *stallBody) Read(p []byte) (int, error) {
	t := time.AfterFunc(b.stall, func() {
		b.stalled.Store(true)
		b.cancel()
	})
	n, err := b.ReadCloser.Read(p)
	t.Stop()
	if err != nil && err != io.EOF && b.stalled.Load() {
		err = fmt.Errorf("the server sent nothing for %v", b.stall)
	}
	return n, err
}

func (b *stallBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}
