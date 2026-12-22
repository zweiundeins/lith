package backup

import (
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// TestAsOfS3 runs testStolenKey against real buckets, each skipped unless
// its variables are set:
//
//   - LITH_BACKUP_TEST_LOCKED_BUCKET, a bucket with Object Lock, versioning
//     and a default retention, one day in compliance mode;
//   - LITH_BACKUP_TEST_VERSIONED_BUCKET, a versioned bucket without a lock,
//     where versions can be destroyed.
//
// Each takes the settings ConfigFromEnv reads under the same prefix (_ENDPOINT,
// _REGION, _ACCESS_KEY_ID, _SECRET_ACCESS_KEY, _FORCE_PATH_STYLE,
// _CONTENT_MD5, _PURGE_SETTLE), for the key a server has. A second key in
// _RECOVERY_ACCESS_KEY_ID and _RECOVERY_SECRET_ACCESS_KEY, which may only
// list and read versions, does the recovery; without it the first one does
// and its limits go unchecked. Everything lies under a fresh prefix. The test
// destroys it at the end, except on the locked bucket, where it stays, about
// 40 MB, until the retention ends and a lifecycle rule removes it.
func TestAsOfS3(t *testing.T) {
	for _, bucket := range []struct {
		env    string
		locked bool
	}{{"LITH_BACKUP_TEST_LOCKED_", true}, {"LITH_BACKUP_TEST_VERSIONED_", false}} {
		t.Run(bucket.env+"BUCKET", func(t *testing.T) {
			if os.Getenv(bucket.env+"BUCKET") == "" {
				t.Skip("not set")
			}
			cfg, err := ConfigFromEnv(bucket.env)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Prefix = fmt.Sprintf("lith-backup-test-%d", time.Now().UnixNano())
			b := attackedBucket{server: cfg, recovery: cfg, locked: bucket.locked, tick: func() { time.Sleep(1100 * time.Millisecond) }}
			if id := os.Getenv(bucket.env + "RECOVERY_ACCESS_KEY_ID"); id != "" {
				b.recovery.AccessKeyID, b.recovery.SecretAccessKey = id, os.Getenv(bucket.env+"RECOVERY_SECRET_ACCESS_KEY")
				b.readOnly = true
			}
			c := rawS3(t, newWith(t, cfg))
			t.Cleanup(func() {
				if bucket.locked {
					t.Logf("left under %s/ until its retention ends", cfg.Prefix)
				} else if err := destroyVersions(c, cfg.Bucket, cfg.Prefix+"/"); err != nil {
					t.Errorf("versions left under %s/: %v", cfg.Prefix, err)
				}
			})
			t.Run("times", func(t *testing.T) {
				testVersionTimes(t, c, rawS3(t, newWith(t, b.recovery)), cfg.Bucket, cfg.Prefix+"/times/x")
			})
			t.Run("stolen key", func(t *testing.T) { testStolenKey(t, b) })
		})
	}
}

// testVersionTimes checks what AsOf assumes of a listing: a key's versions
// newest first, the current one marked, and LastModified in the order of the
// writes and the same on a HEAD. It logs whether the listing has fractions
// of a second.
func testVersionTimes(t *testing.T, c, reader *s3.Client, bucket, key string) {
	var want []string // newest first
	write := func() {
		t.Helper()
		if err := putObject(c, bucket, key, []byte(fmt.Sprint(len(want)))); err != nil {
			t.Fatal(err)
		}
		for _, v := range versionsOf(t, c, bucket, key) {
			if v.latest {
				want = append([]string{v.id}, want...)
			}
		}
	}
	write()
	write()
	remove(t, c, bucket, key)
	write()
	time.Sleep(1100 * time.Millisecond)
	write()

	versions := versionsOf(t, reader, bucket, key)
	var got []string
	fractions := false
	for i, v := range versions {
		got = append(got, v.id)
		fractions = fractions || v.at.Nanosecond() != 0
		if v.latest != (i == 0) {
			t.Errorf("version %d of %d has IsLatest %v", i+1, len(versions), v.latest)
		}
		if i > 0 && v.at.After(versions[i-1].at) {
			t.Errorf("version %d is from %v, after the newer one's %v", i+1, v.at, versions[i-1].at)
		}
		out, err := reader.HeadObject(bg, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), VersionId: aws.String(v.id)})
		if err != nil {
			t.Fatal(err)
		}
		if at := aws.ToTime(out.LastModified); !at.Truncate(time.Second).Equal(v.at.Truncate(time.Second)) {
			t.Errorf("version %d: LastModified %v in the listing, %v on a HEAD", i+1, v.at, at)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("versions %v, want %v: newest first", got, want)
	}
	t.Logf("LastModified in the listing has fractions of a second: %v", fractions)
}

// destroyVersions deletes every version and delete marker under prefix.
func destroyVersions(c *s3.Client, bucket, prefix string) error {
	var ids []types.ObjectIdentifier
	err := listVersions(bg, c, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(prefix)}, func(out *s3.ListObjectVersionsOutput) bool {
		for _, v := range out.Versions {
			ids = append(ids, types.ObjectIdentifier{Key: v.Key, VersionId: v.VersionId})
		}
		for _, d := range out.DeleteMarkers {
			ids = append(ids, types.ObjectIdentifier{Key: d.Key, VersionId: d.VersionId})
		}
		return true
	})
	if err != nil {
		return err
	}
	for part := range slices.Chunk(ids, 1000) {
		out, err := c.DeleteObjects(bg, &s3.DeleteObjectsInput{Bucket: aws.String(bucket), Delete: &types.Delete{Objects: part, Quiet: aws.Bool(true)}})
		if err != nil {
			return err
		}
		if len(out.Errors) > 0 {
			return fmt.Errorf("%d not deleted, the first: %s", len(out.Errors), aws.ToString(out.Errors[0].Message))
		}
	}
	return nil
}
