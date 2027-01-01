// Package accept reads Accept-Encoding for edge and sse.
package accept

import "strings"

// maxHeader is the longest Accept-Encoding that is read. Browsers send
// under 50 bytes; a longer header than this accepts nothing.
const maxHeader = 1 << 10

// Negotiate returns the one of codings (eight at most) that header rates
// highest, earlier ones winning ties, or "" when it accepts none. It reads
// the header once, whatever the number of codings. A coding's own entry
// counts, the first if there are more, else the entry "*".
func Negotiate(header string, codings []string) string {
	if header == "" || len(header) > maxHeader {
		return ""
	}
	var weights [8]int // in thousandths, plus 1: 0 is not listed
	wild := 0
	for part := range strings.SplitSeq(header, ",") {
		name, params, _ := strings.Cut(part, ";")
		name = strings.TrimSpace(name)
		if name == "*" {
			if wild == 0 {
				wild = weight(params) + 1
			}
			continue
		}
		for i, coding := range codings {
			if weights[i] == 0 && (strings.EqualFold(name, coding) || coding == "gzip" && strings.EqualFold(name, "x-gzip")) {
				weights[i] = weight(params) + 1
			}
		}
	}
	best, most := "", 1
	for i, coding := range codings {
		w := weights[i]
		if w == 0 {
			w = wild
		}
		if w > most {
			best, most = coding, w
		}
	}
	return best
}

// weight is the q of an entry's parameters in thousandths: 1000 without
// one, 0 for one that is no weight.
func weight(params string) int {
	for param := range strings.SplitSeq(params, ";") {
		k, v, _ := strings.Cut(param, "=")
		if strings.EqualFold(strings.TrimSpace(k), "q") {
			return thousandths(strings.TrimSpace(v))
		}
	}
	return 1000
}

// thousandths reads HTTP's qvalue (RFC 9110, 12.4.2): 0 or 1 with at most
// three decimals, and 0 for anything else.
func thousandths(s string) int {
	whole, frac, _ := strings.Cut(s, ".")
	if whole != "0" && whole != "1" || len(frac) > 3 {
		return 0
	}
	n := int(whole[0] - '0')
	for i := range 3 {
		d := 0
		if i < len(frac) {
			if frac[i] < '0' || frac[i] > '9' {
				return 0
			}
			d = int(frac[i] - '0')
		}
		n = n*10 + d
	}
	if n > 1000 {
		return 0
	}
	return n
}
