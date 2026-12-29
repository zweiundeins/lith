package live

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// idRun is a run of the characters that session and tab ids are made of,
// at least as long as 120 random bits in base64url.
var idRun = regexp.MustCompile(`[A-Za-z0-9_-]{20,}`)

// logID is a view's key, a stream's id or a notice's key for the log. Apps
// put session and tab ids in them, and a session id signs in whoever reads
// it: a long run with a digit or a capital becomes the first 8 hex digits
// of its SHA-256, which is also what Caddy's hash filter writes. Short
// names and row ids stay as they are.
func logID(s string) string {
	return idRun.ReplaceAllStringFunc(s, func(id string) string {
		if !strings.ContainsAny(id, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			return id
		}
		sum := sha256.Sum256([]byte(id))
		return hex.EncodeToString(sum[:4])
	})
}
