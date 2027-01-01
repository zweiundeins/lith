// Package mailaddr checks mail addresses and brings them into the one form
// that lith/mail sends to and lith/mail/outbox stores.
package mailaddr

import (
	"errors"
	"fmt"
	"math"
	"net/mail"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Unwritable is the error of a mail that lith/mail refused without asking a
// server, inside the mail.Refused.
type Unwritable struct{ Err error }

func (u *Unwritable) Error() string { return u.Err.Error() }

func (u *Unwritable) Unwrap() error { return u.Err }

// Parse reads "ada@example.com" or "Ada <ada@example.com>", see Clean.
func Parse(s string) (*mail.Address, error) {
	a, err := mail.ParseAddress(s)
	if err != nil {
		return nil, err
	}
	a.Address, err = Clean(a.Address)
	return a, err
}

// Clean checks an address without a name and returns it with its domain in
// ASCII ("ada@müller.ch" as "ada@xn--mller-kva.ch"). It refuses what may not
// stand between the angle brackets of MAIL and RCPT as it is, and the old
// ways to route a mail: "eve@evil.example"@example.com, whose quotes
// mail.ParseAddress takes off, eve%evil.example@example.com and
// evil.example!eve@example.com, which a server for example.com may send on.
func Clean(a string) (string, error) {
	// Before any work on it: RFC 5321 has room for 254 bytes.
	if len(a) > maxAddress {
		return "", errTooLong
	}
	at := strings.LastIndexByte(a, '@')
	if at < 0 || !utf8.ValidString(a) {
		return "", fmt.Errorf("%q is no address", a)
	}
	for atom := range strings.SplitSeq(a[:at], ".") {
		if atom == "" || strings.ContainsFunc(atom, func(r rune) bool {
			return r <= ' ' || r == 0x7f || r > 0x7f && !unicode.IsPrint(r) || strings.ContainsRune("<>()[]\"\\,;:@%!", r)
		}) {
			return "", fmt.Errorf("%q has a local part that SMTP would need quoted, or that routes the mail on", a)
		}
	}
	domain, err := ascii(a[at+1:])
	if err != nil {
		return "", fmt.Errorf("%q: %w", a, err)
	}
	if at+1+len(domain) > maxAddress {
		return "", errTooLong
	}
	return a[:at+1] + domain, nil
}

const maxAddress = 254

var errTooLong = errors.New("the address is longer than 254 bytes")

// ascii returns a domain with each label that is not ASCII in its xn-- form
// (RFC 5891). A label with a combining mark, which would first have to be
// normalised, is refused rather than turned into another domain.
func ascii(domain string) (string, error) {
	labels := strings.Split(domain, ".")
	for i, l := range labels {
		plain := !strings.ContainsFunc(l, func(r rune) bool { return r >= 0x80 })
		// Each character takes a byte or more in the xn-- form, whose
		// encoding takes time in the square of the label's length.
		if utf8.RuneCountInString(l) > 63 {
			return "", errLabel
		}
		if !plain {
			l = strings.ToLower(l)
		}
		if l == "" || strings.ContainsFunc(l, func(r rune) bool {
			return r != '-' && r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}) {
			return "", errors.New("the domain is none, or has to be given in its xn-- form")
		}
		if !plain {
			labels[i] = "xn--" + punycode(l)
		}
		if len(labels[i]) > 63 {
			return "", errLabel
		}
	}
	return strings.Join(labels, "."), nil
}

var errLabel = errors.New("the domain has a label of more than 63 characters")

// punycode encodes a label as RFC 3492 says, section 6.3.
func punycode(label string) string {
	const base, tmin, tmax, skew, damp = 36, 1, 26, 38, 700
	runes := []rune(label)
	var out []byte
	for _, r := range runes {
		if r < 0x80 {
			out = append(out, byte(r))
		}
	}
	basic := len(out)
	if basic > 0 {
		out = append(out, '-')
	}
	n, delta, bias := rune(0x80), 0, 72
	for done := basic; done < len(runes); {
		// The smallest code point that is still to encode.
		next := rune(math.MaxInt32)
		for _, r := range runes {
			if r >= n {
				next = min(next, r)
			}
		}
		delta += int(next-n) * (done + 1)
		n = next
		for _, r := range runes {
			if r < n {
				delta++
			}
			if r != n {
				continue
			}
			q := delta
			for k := base; ; k += base {
				t := min(max(k-bias, tmin), tmax)
				if q < t {
					out = append(out, digit(q))
					break
				}
				out = append(out, digit(t+(q-t)%(base-t)))
				q = (q - t) / (base - t)
			}
			// Adapt the bias.
			if done == basic {
				delta /= damp
			} else {
				delta /= 2
			}
			done++
			delta += delta / done
			for bias = 0; delta > (base-tmin)*tmax/2; bias += base {
				delta /= base - tmin
			}
			bias += (base - tmin + 1) * delta / (delta + skew)
			delta = 0
		}
		delta++
		n++
	}
	return string(slices.Clip(out))
}

func digit(d int) byte {
	if d < 26 {
		return byte('a' + d)
	}
	return byte('0' + d - 26)
}
