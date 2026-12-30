package release_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Abyssinia-Labs/latem/internal/release"
	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
)

func TestParseKey_TakesAPasskeysKeyAndShowsItsFingerprint(t *testing.T) {
	p := releasetest.New(t)
	k, err := release.ParseKey(p.PublicKey(), releasetest.Origin)
	if err != nil {
		t.Fatalf("ParseKey: %v", err)
	}
	if got := k.Fingerprint(); len(got) != 19 || strings.Count(got, "-") != 3 || got != strings.ToUpper(got) {
		t.Errorf("fingerprint %q is not four groups of four", got)
	}
}

// Every key here is one byte or one field away from a good one.
func TestParseKey_RefusesWhatIsNotExactlyAnES256Key(t *testing.T) {
	p := releasetest.New(t)
	good := p.COSE()
	x, y := p.Point()
	at := func(i int, b byte) []byte {
		out := bytes.Clone(good)
		out[i] = b
		return out
	}
	offCurve := bytes.Clone(good)
	offCurve[len(offCurve)-1] ^= 1
	zeros := append(bytes.Clone(good[:10]), make([]byte, 32)...)
	zeros = append(append(zeros, 0x22, 0x58, 0x20), make([]byte, 32)...)
	twice := append(append([]byte{}, good[:10]...), x...)
	twice = append(append(twice, 0x21, 0x58, 0x20), x...)
	long := append([]byte{0xb8, 0x05}, good[1:]...)

	for name, raw := range map[string][]byte{
		"a point off the curve":           offCurve,
		"the point 0, 0":                  zeros,
		"another key type":                at(2, 0x01),
		"another algorithm":               at(4, 0x27),
		"another curve":                   at(6, 0x02),
		"an entry it does not have":       at(5, 0x24),
		"one coordinate twice":            twice,
		"a coordinate cut short":          good[:len(good)-1],
		"a coordinate of another length":  at(9, 0x1f),
		"a coordinate as text":            at(8, 0x78),
		"something after it":              append(bytes.Clone(good), 0),
		"six entries":                     at(0, 0xa6),
		"a length that could be shorter":  long,
		"a map of no given length":        at(0, 0xbf),
		"the point alone":                 append(append([]byte{4}, x...), y...),
		"one byte":                        {0xa5},
		"a number where bytes should be":  at(8, 0x18),
		"bytes where a number should be":  at(2, 0x42),
		"a label written in a longer way": append(append([]byte{0xa5, 0x18, 0x01}, good[2:]...), 0),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := release.ParseKey(releasetest.Encode(raw), releasetest.Origin); err == nil {
				t.Error("it was taken")
			}
		})
	}
}

func TestParseKey_ReadsBase64urlInOneFormOnly(t *testing.T) {
	good := releasetest.New(t).PublicKey()
	// 77 bytes leave two characters whose last four bits are nothing.
	last := good[len(good)-1]
	for name, text := range map[string]string{
		"empty": "", "padding": good + "=", "a line break": good[:10] + "\n" + good[10:],
		"a space": " " + good, "the other alphabet": "+/" + good[2:],
		"bits left over": good[:len(good)-1] + string(last+1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := release.ParseKey(text, releasetest.Origin); err == nil {
				t.Error("it was taken")
			}
		})
	}
}

func TestParseKey_TakesAnOriginAsABrowserWritesIt(t *testing.T) {
	key := releasetest.New(t).PublicKey()
	for origin, ok := range map[string]bool{
		"https://gatherd.dev": true, "https://gatherd.example:8443": true,
		"": false, "gatherd.dev": false, "http://gatherd.dev": false, "https://gatherd.dev/": false,
		"https://Gatherd.dev": false, "https://user@gatherd.dev": false, "https://gatherd.dev?x": false, "https://": false,
	} {
		if _, err := release.ParseKey(key, origin); (err == nil) != ok {
			t.Errorf("origin %q: %v", origin, err)
		}
	}
}
