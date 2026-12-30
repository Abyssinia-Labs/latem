package versions

import (
	"github.com/Abyssinia-Labs/latem/internal/tools"
)

// Here is what a machine has of one tool, as a job about to start finds it.
type Here struct {
	// Own is the machine's own version, as the tool says it: "" where it is
	// not there or did not answer.
	Own string
	// Itself: the machine's own fetches the version the asking file wants, as
	// Go and rustup do for their own files. It is always the right one.
	Itself bool
	// Copy is latem's copy for an exact version or a line, and whether it has
	// one. Nil has none.
	Copy func(tools.Choice) (tools.Choice, bool)
	// Config is latem's copy of what [repos.<key>] tools names, or nil.
	Config *tools.Choice
}

// Use is what a job gets of one tool, and why.
type Use struct {
	// Copy is latem's copy to put first on the job's PATH; nil leaves the
	// machine's own.
	Copy *tools.Choice
	// Version is the one that is used, or "" when nobody knows.
	Version string
	// Asked is the file that decides, nil where none asks, and Other the first
	// one that wants a version Asked's would not do for.
	Asked, Other *Ask
	// Met: what is used is what was asked for. True where nothing was, or
	// nothing latem can read.
	Met bool
	// Config: Copy is there because config.toml names it, and not the commit.
	Config bool
}

// Install is what would close the gap when the job does not get what its
// commit asks for: the name `latem setup apply` takes. False where there is
// no gap, or nothing of latem's would close it.
//
// This is what a job's own install asks (LAT-55): one name for each tool, and
// never anything but a name of latem's list with a version in it.
func (u Use) Install() (tools.Choice, bool) {
	if u.Met || u.Asked == nil {
		return tools.Choice{}, false
	}
	return u.Asked.Choice()
}

// Choose is the rule of A127: which version a job gets, from what its commit
// asks for and what is here. asks are Read's.
func Choose(asks []Ask, h Here) Use {
	u := Use{Version: h.Own, Met: true}
	config := func() Use {
		u.Copy, u.Version, u.Config = h.Config, h.Config.Version, true
		return u
	}
	if len(asks) == 0 {
		if h.Config != nil {
			return config()
		}
		return u
	}
	a := asks[0]
	u.Asked = &a
	if a.Unread {
		// It wants something, and nobody knows what: nothing is known to be
		// wrong with what is here.
		if h.Config != nil {
			return config()
		}
		return u
	}
	for i := range asks[1:] {
		if o := asks[i+1]; !a.Agrees(o) {
			u.Other = &o
			break
		}
	}
	meets := func(version string) bool {
		v, _, ok := Parse(version)
		return ok && a.Met(v)
	}
	latems := func() bool {
		c, named := a.Choice()
		if !named || h.Copy == nil {
			return false
		}
		copied, here := h.Copy(c)
		if !here || !meets(copied.Version) {
			return false
		}
		u.Copy, u.Version = &copied, copied.Version
		return true
	}
	switch {
	case h.Config != nil && meets(h.Config.Version):
		return config()
	case h.Itself:
		return u
	case a.Exact() && latems(), meets(h.Own), latems():
		return u
	}
	u.Met = false
	if h.Config != nil {
		return config()
	}
	return u
}
