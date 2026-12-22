package datastar

import (
	"bytes"
	"crypto/sha512"
	"encoding/base64"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func sri(js []byte) string {
	sum := sha512.Sum384(js)
	return "sha384-" + base64.StdEncoding.EncodeToString(sum[:])
}

// TestVersion checks that the constants and VERSION describe the embedded
// builds: the release, the Starbase commit, the sizes and the hashes.
func TestVersion(t *testing.T) {
	version, err := os.ReadFile("VERSION")
	if err != nil {
		t.Fatal(err)
	}
	release, commit, _ := strings.Cut(Version, "+starbase.")
	if commit == "" || !bytes.Contains(version, []byte("at commit "+commit)) {
		t.Errorf("VERSION should name commit %q:\n%s", commit, version)
	}
	if release != PlainVersion || !bytes.Contains(version, []byte("at tag v"+PlainVersion+",")) {
		t.Errorf("the builds are of %s and %s, want one release, which VERSION names:\n%s", release, PlainVersion, version)
	}
	for _, b := range []struct {
		file, banner, integrity string
		js                      func() []byte
	}{
		{"datastar-rocket.js", "// Datastar v" + release + " + Rocket ", Integrity, JS},
		{"datastar.js", "// Datastar v" + PlainVersion + "\n", PlainIntegrity, PlainJS},
	} {
		js := b.js()
		if !bytes.HasPrefix(js, []byte(b.banner)) {
			t.Errorf("%s starts with %q, want %q", b.file, js[:min(len(js), 60)], b.banner)
		}
		if got := sri(js); got != b.integrity {
			t.Errorf("%s: its integrity is %s, the constant says %s", b.file, got, b.integrity)
		}
		line := fmt.Sprintf("\n%s\t%d bytes\t%s\n", b.file, len(js), sri(js))
		if !bytes.Contains(version, []byte(line)) {
			t.Errorf("VERSION should hold %q:\n%s", line, version)
		}
		js[0] = 'x'
		if b.js()[0] != '/' {
			t.Errorf("%s: the function returned the bytes it keeps", b.file)
		}
	}
}

// TestPlainIsASubset checks that a page can go from PlainJS to JS: both
// define the same plugins, and JS exports all that PlainJS does.
func TestPlainIsASubset(t *testing.T) {
	plugin := regexp.MustCompile(`name:"([a-zA-Z-]+)"`)
	plugins := func(js []byte) []string {
		var names []string
		for _, m := range plugin.FindAllSubmatch(js, -1) {
			names = append(names, string(m[1]))
		}
		slices.Sort(names)
		return names
	}
	if p, r := plugins(PlainJS()), plugins(JS()); len(p) < 20 || !slices.Equal(p, r) {
		t.Errorf("plugins of PlainJS: %q\nof JS: %q", p, r)
	}
	exported := regexp.MustCompile(` as ([a-zA-Z]+)[,}]`)
	exports := func(js []byte) []string {
		var names []string
		for _, m := range exported.FindAllSubmatch(js[bytes.LastIndex(js, []byte("export{")):], -1) {
			names = append(names, string(m[1]))
		}
		return names
	}
	plain, rocket := exports(PlainJS()), exports(JS())
	if len(plain) < 10 || !slices.Contains(rocket, "rocket") || slices.Contains(plain, "rocket") {
		t.Errorf("exports of PlainJS: %q\nof JS: %q", plain, rocket)
	}
	for _, name := range plain {
		if !slices.Contains(rocket, name) {
			t.Errorf("JS does not export %s", name)
		}
	}
}
