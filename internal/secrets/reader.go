package secrets

import (
	"context"
	"strings"
)

// A Reader is a job as its secrets are looked up: the one answer to which of
// the machine's secrets it gets, and in which order they are tried. The runner
// asks it, and so do `latem workflows check`, `latem try` and `latem store
// check`, so that none of them has a rule of its own (A131).
//
// The zero Reader is a job of .latem/jobs.yaml: it has no repository to be
// asked for, and reads what is stored for the whole machine.
type Reader struct {
	// Repo is the [repos.*] key, and Env the job's environment, "" for none.
	Repo, Env string
	// From is what the callers of a called workflow's job pass each of its
	// secrets as, by upper-cased name (A82). Nil is a job nothing called.
	From map[string]string
	// Released is a job that runs for a release, which reads its environment's
	// secrets and nothing wider (A129).
	Released bool
}

// Passed is the name the job's own name is read as outside its environment:
// itself, or for a called workflow's job what its callers pass it as, "" for
// nothing.
func (r Reader) Passed(name string) string {
	if r.From == nil {
		return name
	}
	return r.From[strings.ToUpper(name)]
}

// Lookups is where name is looked for, most specific first (A50): under the
// job's environment and repository, its repository, then the machine. A called
// workflow's job (A82) reads its own environment's secrets as its own, as on
// GitHub, and every other one as the name its callers passed it as, without the
// environment, which a caller never has; one no caller passed is looked up as
// nothing.
//
// The scope is kept as its parts, not flattened, so that OpenVault can read
// the repository's own collection (A86).
func (r Reader) Lookups(name string) []Lookup {
	var out []Lookup
	if r.Repo != "" && r.Env != "" {
		out = append(out, Lookup{Scope: []string{r.Repo, r.Env}, Name: name})
	}
	if r.Released {
		return out
	}
	if name = r.Passed(name); name == "" {
		return out
	}
	if r.Repo != "" {
		out = append(out, Lookup{Scope: []string{r.Repo}, Name: name})
	}
	return append(out, Lookup{Name: name})
}

// Found is what a job gets for a name.
type Found struct {
	// Held is whether it gets a value. Without one the name reads as empty in
	// a workflow, and a job of .latem/jobs.yaml is refused.
	Held bool
	// Store is the store it comes from, and File whether it is a file (A88).
	Store string
	File  bool
}

// Find is what the job gets for name from p, which is asked as a run asks it.
// An error is what stops the run: an [UnclearNameError], a name defined twice,
// a store that does not answer. The value is zeroed here, and over a
// [NewChain] of [Index]es there is none.
func (r Reader) Find(ctx context.Context, p Provider, name string) (Found, error) {
	set, _, err := ResolveAs(ctx, p, unregistered{}, []string{name}, r.Lookups)
	if err != nil {
		return Found{}, err
	}
	defer set.Zero()
	if set.Len() == 0 {
		return Found{}, nil
	}
	_, file := set.FileName(name)
	store, _, _ := strings.Cut(set.Source(name), " ")
	return Found{Held: true, Store: store, File: file}, nil
}

// unregistered is for a value that is zeroed before anything could print it.
type unregistered struct{}

func (unregistered) Register([]byte) {}
