// Package clientkey counts what a client holds under its key, the one
// edge.ClientKey makes, for the limits of edge and live.
package clientkey

import (
	"net/netip"
	"strings"
)

// Widths are how many keys a client counts under.
const Widths = 3

// Share is how many times a single client's limit each of a key's widths
// may hold: an IPv6 subscriber often has a /56 or a /48 and can take a new
// /64 for every request, while the /64s in one may also be many people.
var Share = [Widths]int{1, 4, 8}

// Keys returns key and, for an IPv6 /64, the /56 and the /48 it is in. The
// others are "".
func Keys(key string) [Widths]string {
	keys := [Widths]string{key}
	if !strings.HasSuffix(key, "/64") {
		return keys
	}
	p, err := netip.ParsePrefix(key)
	if err != nil || !p.Addr().Is6() {
		return keys
	}
	for i, bits := range [...]int{56, 48} {
		wide, _ := p.Addr().Prefix(bits)
		keys[i+1] = wide.String()
	}
	return keys
}

// Counts is how many of a thing each key holds.
type Counts map[string]int

// Take counts one more under key, unless one of its widths holds its share
// of most already. most 0 is no limit.
func (c Counts) Take(key string, most int) bool {
	keys := Keys(key)
	for i, k := range keys {
		if k != "" && most > 0 && c[k] >= most*Share[i] {
			return false
		}
	}
	for _, k := range keys {
		if k != "" {
			c[k]++
		}
	}
	return true
}

// Release counts one less under key, after a Take that succeeded.
func (c Counts) Release(key string) {
	for _, k := range Keys(key) {
		if k == "" {
			continue
		}
		if c[k]--; c[k] <= 0 {
			delete(c, k)
		}
	}
}
