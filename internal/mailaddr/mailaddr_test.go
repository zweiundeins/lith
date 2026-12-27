package mailaddr

import (
	"strings"
	"testing"
)

// The names are those of Python's idna codec and RFC 3492, section 7.1.
func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"ada@example.com":           "ada@example.com",
		"Ada@Example.COM":           "Ada@Example.COM",
		"root@localhost":            "root@localhost",
		"o'hara+x=1@ex-a_b.example": "o'hara+x=1@ex-a_b.example",
		"jürg@example.com":          "jürg@example.com",
		"a@müller.ch":               "a@xn--mller-kva.ch",
		"a@MÜLLER.ch":               "a@xn--mller-kva.ch",
		"a@mail.bücher.example":     "a@mail.xn--bcher-kva.example",
		"a@münchen-ost.de":          "a@xn--mnchen-ost-9db.de",
		"a@日本語.jp":                  "a@xn--wgv71a119e.jp",
		"a@почта.рф":                "a@xn--80a1acny.xn--p1ai",
		"a@他们为什么不说中文.example":       "a@xn--ihqwcrb4cv8a8dqg056pqjye.example",
		"a@3年b組金八先生.example":        "a@xn--3b-ww4c5e180e575a65lsy2b.example",
	} {
		if got, err := Clean(in); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{
		"", "a", "@x.ch", "a@", "a@.ch", "a@x..ch", "a@x.ch.", ".a@x.ch", "a..b@x.ch", "a b@x.ch", "a@x y.ch", "a>@x.ch", "a@x.ch>",
		"eve@evil.example@x.ch", "eve%evil.example@x.ch", "evil.example!eve@x.ch", "a\x00@x.ch", "a@x.ch\r\n", "a\xff@x.ch", "a\u202e@x.ch",
		"a@mu\u0308ller.ch", "a@x。ch", "a@[127.0.0.1]", "a@" + strings.Repeat("ü", 60) + ".ch",
	} {
		if got, err := Clean(bad); err == nil {
			t.Errorf("%q went through as %q", bad, got)
		}
	}
}

func FuzzClean(f *testing.F) {
	f.Add("ada@müller.ch")
	f.Fuzz(func(t *testing.T, s string) {
		a, err := Clean(s)
		if err != nil {
			return
		}
		if again, err := Clean(a); err != nil || again != a {
			t.Errorf("%q gave %q, which gives %q %v", s, a, again, err)
		}
		if strings.Count(a, "@") != 1 || strings.ContainsAny(a, "<> \r\n%!") {
			t.Errorf("%q gave %q", s, a)
		}
	})
}
