// Package versions reads which version of a tool a repository asks for
// (A127): the files it pins one in, and what each comes to.
//
// The files are a stranger's. They are read up to a bound and parsed without
// running anything, and what comes out is numbers and dots. Whatever is not
// of that shape comes out as a file that names no version latem can read, and
// its text goes no further than this package.
package versions

import (
	"cmp"
	"regexp"
	"strconv"
	"strings"

	"github.com/Abyssinia-Labs/latem/internal/tools"
)

// Version is a version's three numbers, one that was not said being 0.
type Version [3]int

var plain = regexp.MustCompile(`^(0|[1-9][0-9]{0,3})(\.(0|[1-9][0-9]{0,3})){0,2}$`)

// Parse reads one to three numbers with dots between them, and says how many
// there were.
func Parse(s string) (Version, int, bool) {
	var v Version
	if !plain.MatchString(s) {
		return v, 0, false
	}
	parts := strings.Split(s, ".")
	for i, p := range parts {
		v[i], _ = strconv.Atoi(p) // plain holds it to four digits
	}
	return v, len(parts), true
}

// Compare orders versions, as cmp.Compare.
func (v Version) Compare(o Version) int {
	for i := range v {
		if c := cmp.Compare(v[i], o[i]); c != 0 {
			return c
		}
	}
	return 0
}

func (v Version) String() string { return v.first(3) }

// first is v's first n numbers.
func (v Version) first(n int) string {
	out := make([]string, n)
	for i := range out {
		out[i] = strconv.Itoa(v[i])
	}
	return strings.Join(out, ".")
}

// after is the first version past those that begin with v's first n numbers.
func (v Version) after(n int) Version {
	var out Version
	copy(out[:n], v[:n])
	out[n-1]++
	return out
}

// Ask is what one file asks for of a tool.
type Ask struct {
	// Tool is its name on latem's list.
	Tool string
	// File is where it says so, and Key the part of a package.json.
	File, Key string
	// Pin is the version or the line it names: 1.3.3, 22. "" for a range.
	Pin string
	// Min is the least that will do, and Below what it has to stay under, the
	// zero Version for no such bound. An exact version and a line have both.
	Min, Below Version
	// Unread: the file names something, and it is no version latem can read.
	// None of the rest is set.
	Unread bool
	// Targets are the platforms a Rust project compiles for besides this
	// machine's own, as rust-toolchain.toml lists them.
	Targets []string
}

// Exact reports an ask for one version and no other.
func (a Ask) Exact() bool { return strings.Count(a.Pin, ".") == 2 }

// Met reports whether v will do.
func (a Ask) Met(v Version) bool {
	return !a.Unread && v.Compare(a.Min) >= 0 && (a.Below == Version{} || v.Compare(a.Below) < 0)
}

// Agrees reports whether some version would do for both.
func (a Ask) Agrees(b Ask) bool {
	if a.Unread || b.Unread {
		return true // nothing is known to differ
	}
	under := func(v, limit Version) bool { return limit == Version{} || v.Compare(limit) < 0 }
	return under(a.Min, b.Below) && under(b.Min, a.Below)
}

// short is v without the zeroes at its end: 22, 22.18.
func (v Version) short() string {
	n := 3
	for n > 1 && v[n-1] == 0 {
		n--
	}
	return v.first(n)
}

// Text is what is asked for, in latem's words and never the file's: 1.3.3,
// 22, >=22.18 <23. "" when it could not be read.
func (a Ask) Text() string {
	switch {
	case a.Unread:
		return ""
	case a.Pin != "":
		return a.Pin
	case a.Below == Version{}:
		return ">=" + a.Min.short()
	}
	return ">=" + a.Min.short() + " <" + a.Below.short()
}

// Where is the file, with the key of a package.json.
func (a Ask) Where() string {
	if a.Key == "" {
		return a.File
	}
	return a.File + "'s " + a.Key
}

// Choice is what latem would install to meet the ask: an exact version, or
// the line it is in or its least version is in, or a JDK by its number. False
// where that has no name on latem's list, as for a tool latem installs no
// version of.
func (a Ask) Choice() (tools.Choice, bool) {
	if a.Unread {
		return tools.Choice{}, false
	}
	names := []string{a.Tool + "-" + a.Pin}
	if a.Pin == "" {
		names = nil
		// The widest line of the least version that the upper bound leaves
		// whole: past it, the newest of the line might be too new.
		for n := 1; n <= 2; n++ {
			if a.Below == (Version{}) || a.Min.after(n).Compare(a.Below) <= 0 {
				names = append(names, a.Tool+"-"+a.Min.first(n))
			}
		}
	}
	for _, name := range names {
		if c, err := tools.Parse(name); err == nil {
			return c, true
		}
	}
	return tools.Choice{}, false
}

// pin is an ask for exactly what s names, one to three numbers.
func pin(s string) (Ask, bool) {
	v, n, ok := Parse(strings.TrimPrefix(s, "v"))
	if !ok {
		return Ask{}, false
	}
	return Ask{Pin: v.first(n), Min: v, Below: v.after(n)}, true
}

// atLeast is an ask for s or anything newer.
func atLeast(s string) (Ask, bool) {
	v, _, ok := Parse(s)
	return Ask{Min: v}, ok
}

var (
	// spaced is an operator npm lets stand apart from its version.
	spaced     = regexp.MustCompile(`([<>=~^])\s+([0-9v])`)
	comparator = regexp.MustCompile(`^(>=|>|<|=|\^|~)?v?([0-9.]+)((?:\.[xX*])*)$`)
)

// readRange reads the part of npm's ranges that is one span of versions. any
// is a range that takes every version, which asks for nothing.
func readRange(s string) (a Ask, any, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" || s == "*" || s == "x" || s == "X" {
		return Ask{}, true, true
	}
	if len(s) > 100 {
		return Ask{}, false, false
	}
	parts := strings.Fields(spaced.ReplaceAllString(s, "$1$2"))
	if len(parts) == 1 {
		if a, ok := pin(strings.TrimPrefix(parts[0], "=")); ok {
			return a, false, true
		}
	}
	low := false
	for _, p := range parts {
		m := comparator.FindStringSubmatch(p)
		if m == nil {
			return Ask{}, false, false
		}
		op, wild := m[1], m[3] != ""
		v, n, ok := Parse(m[2])
		if !ok || wild && n == 3 {
			return Ask{}, false, false
		}
		from, to := v, Version{}
		switch op {
		case ">=":
		case ">":
			from = v.after(n)
		case "<":
			from, to = Version{}, v
			if to == from {
				return Ask{}, false, false
			}
		case "", "=", "~":
			to = v.after(n)
			if op == "~" && n == 3 {
				to = v.after(2)
			}
			if op != "~" && wild && len(parts) == 1 {
				return Ask{Pin: v.first(n), Min: v, Below: to}, false, true
			}
		case "^":
			// Up to the first number that is not 0, as npm has it.
			at := 1
			for at < n && v[at-1] == 0 {
				at++
			}
			to = v.after(at)
		}
		low = low || op != "<"
		if from.Compare(a.Min) > 0 {
			a.Min = from
		}
		if to != (Version{}) && (a.Below == Version{} || to.Compare(a.Below) < 0) {
			a.Below = to
		}
	}
	if !low || a.Below != (Version{}) && a.Min.Compare(a.Below) >= 0 {
		return Ask{}, false, false // no least version, or none at all
	}
	return a, false, true
}
