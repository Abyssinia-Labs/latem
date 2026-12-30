package secrets

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// A flat store — the Keychain, secrets.env, pass, LATEM_SECRET_*,
// [secrets.commands] — holds a value under one name, and a job asks for one by
// a repository, an environment and a name (A50). This file is how the one is
// made of the other so that it can be read back in one way only (A131).
//
// Most stored names are [ScopedName]'s: app__production__KEY. That is clear as
// long as "__" is in it once for each part before the name and nowhere else.
// A secret called MY__KEY, or an environment called pro--duction, breaks it:
// app__MY__KEY is MY__KEY of the repository app and KEY of its environment MY.
// Those are stored in the exact form instead, [exactName].

// exactPrefix starts a stored name in the exact form. Three underscores are in
// no clear [ScopedName]: they would be two separators that overlap.
const exactPrefix = "latem___"

// StoredName is the name a flat store holds name under, for the given scope
// parts, a repository and then its environment. No two scopes and names have
// the same one, where parts that [ScopedName] writes alike are the same part:
// prod-eu and prod_eu are one environment.
func StoredName(name string, scope ...string) string {
	if plain := ScopedName(name, scope...); isClear(plain, len(scope)) {
		return plain
	}
	return exactName(name, scope...)
}

// isClear reports whether a [ScopedName] of so many parts can be read back in
// one way: it has that many separators, counting ones that overlap, since
// app___KEY is _KEY of app and KEY of app_.
func isClear(stored string, parts int) bool { return separators(stored) == parts }

func separators(s string) (n int) {
	for i := 0; i+len(ScopeSeparator) <= len(s); i++ {
		if s[i:i+len(ScopeSeparator)] == ScopeSeparator {
			n++
		}
	}
	return n
}

// exactName is the exact form: each part with its underscores written "_0",
// so that "__" is only ever between two parts.
func exactName(name string, scope ...string) string {
	parts := make([]string, 0, len(scope)+1)
	for _, p := range append(foldAll(scope), name) {
		parts = append(parts, strings.ReplaceAll(p, "_", "_0"))
	}
	return exactPrefix + strings.Join(parts, ScopeSeparator)
}

// foldAll is each part as [ScopedName] writes it.
func foldAll(scope []string) []string {
	out := make([]string, 0, len(scope)+1)
	for _, p := range scope {
		out = append(out, strings.TrimSuffix(ScopedName("", p), ScopeSeparator))
	}
	return out
}

// ParseStored reads a stored name back: the scope's parts as [ScopedName]
// writes them, and the secret's name. It is false for one that can be read in
// more than one way, which no job is given.
//
// A name of one part or two is said to be a repository's. Whether the machine
// has that repository only its config knows: MY__KEY reads as KEY of MY.
func ParseStored(stored string) (scope []string, name string, ok bool) {
	parts := strings.Split(stored, ScopeSeparator)
	if rest, exact := strings.CutPrefix(stored, exactPrefix); exact {
		parts = exactParts(rest)
	}
	scope, name = parts[:len(parts)-1], parts[len(parts)-1]
	if len(scope) > 2 || validName(name) != nil || StoredName(name, scope...) != stored {
		return nil, "", false
	}
	return scope, name, true
}

// exactParts undoes [exactName] after its prefix, from left to right, as
// "__0" is a separator and then a zero. What is not in that form comes back as
// parts that make another name.
func exactParts(s string) []string {
	parts := []string{""}
	for s != "" {
		take, add := 1, s[:1]
		switch {
		case strings.HasPrefix(s, ScopeSeparator):
			parts, s = append(parts, ""), s[len(ScopeSeparator):]
			continue
		case strings.HasPrefix(s, "_0"):
			take, add = 2, "_"
		}
		parts[len(parts)-1] += add
		s = s[take:]
	}
	return parts
}

// UnclearNameError is a value that a store holds under a name that can be
// read in more than one way, so that it may be another repository's or
// environment's. It is not given to the job (A131). It names no value.
type UnclearNameError struct {
	// Stored is the name in the store, and Store the store: "file".
	Stored, Store string
	// Asked is what the job was looking for.
	Asked Lookup
}

func (e *UnclearNameError) Error() string {
	asked := e.Asked.describe()
	msg := fmt.Sprintf("%s holds a value as %s, and that name can be read in more than one way, so no job gets it as %s",
		storeTitle(e.Store), e.Stored, asked)
	only := "If"
	if scope, name, ok := ParseStored(e.Stored); ok && len(scope) > 0 {
		msg += fmt.Sprintf(". It is how %s is stored: if that is what it is, leave it as it is", Lookup{scope, name}.describe())
		only = "Only if"
	}
	return fmt.Sprintf("%s. %s it is meant as %s, the person who runs this machine %s",
		msg, only, asked, RenameAdvice(e.Store, e.Stored, e.Asked))
}

// TooLong says that no store can hold l's value: its stored name would be over
// [MaxNameLength] bytes. A shorter name helps, for the secret as the workflow
// reads it, since the stored one is made of it. It is "" for one that fits.
func (l Lookup) TooLong() string {
	n := len(l.String())
	if n <= MaxNameLength {
		return ""
	}
	return fmt.Sprintf("the name is too long: %s would be stored under %d bytes, and a store takes %d",
		l.describe(), n, MaxNameLength)
}

// shorter stands for the name that a person has to choose.
const shorter = "SHORTER_NAME"

// RenameAdvice is what makes a value that store holds as stored readable as l.
func RenameAdvice(store, stored string, l Lookup) string {
	first := ""
	if long := l.TooLong(); long != "" {
		first = fmt.Sprintf("gives it a shorter name in the workflow, because %s, and then ", long)
		l.Name = shorter
	}
	switch store {
	case "file", "keychain":
		return first + "types: " + RenameCommand(stored, l)
	}
	return first + renameThere(store, l)
}

// Fixes are the refusal's remedies, a line each: the command, or for a store
// that latem doesn't write, what to change there. A name that is properly
// another secret's comes with both readings: moving that value would take it
// from the jobs that read it, so the command is there only with its condition,
// after what else mends this job.
func (e *UnclearNameError) Fixes() []string {
	l, set := e.Asked, SetCommand(e.Asked)
	switch {
	case l.TooLong() != "":
		l.Name, set = shorter, ""
	case e.Store == "env":
		// Asked before every other store, so only another variable is found.
		set = fmt.Sprintf("# set %s%s where the agent gets its environment", EnvPrefix, l)
	case e.Store == "file":
		// Asked before the Keychain, which is where the command would put it.
		set = command([]string{"latem", "secrets", "set", "--store", "file"}, l)
	}
	move := RenameCommand(e.Stored, l)
	if e.Store != "file" && e.Store != "keychain" {
		move = fmt.Sprintf("whoever runs this machine %s", renameThere(e.Store, l))
	}
	scope, name, ok := ParseStored(e.Stored)
	if !ok || len(scope) == 0 {
		if strings.HasPrefix(move, "latem ") {
			return []string{move}
		}
		return []string{fmt.Sprintf("# %s has %s: %s", storeTitle(e.Store), e.Stored, move)}
	}
	out := []string{fmt.Sprintf("# find out first which of the two the value in %s is. If it is %s, leave it",
		storeTitle(e.Store), Lookup{scope, name}.describe())}
	if set != "" {
		out[0] += ", and store this one beside it:"
		out = append(out, set)
	}
	return append(out, fmt.Sprintf("# only if it is meant as %s, and no job reads it as the other: %s", e.Asked.describe(), move))
}

func renameThere(store string, l Lookup) string {
	if store == "env" {
		return fmt.Sprintf("renames the variable to %s%s", EnvPrefix, l)
	}
	return "renames it there to " + l.String()
}

// RenameCommand is the command that has stored hold l's value from now on.
func RenameCommand(stored string, l Lookup) string {
	return command([]string{"latem", "secrets", "rename", "--stored", stored}, l)
}

// SetCommand is the command that stores a value for l.
func SetCommand(l Lookup) string { return command([]string{"latem", "secrets", "set"}, l) }

// SetFix is a line that says how to store a value for l: [SetCommand], or for
// a name that no store can hold, what to do first.
func SetFix(l Lookup) string {
	if advice := l.ShorterName(); advice != "" {
		return "# " + advice
	}
	return SetCommand(l)
}

// ShorterName is what to do about a name that is [Lookup.TooLong], or "".
func (l Lookup) ShorterName() string {
	long := l.TooLong()
	if long == "" {
		return ""
	}
	return "give it a shorter name in the workflow, because " + long
}

func command(words []string, l Lookup) string {
	for i, flag := range []string{"--repo", "--env"} {
		if i < len(l.Scope) {
			words = append(words, flag, shellQuote(l.Scope[i]))
		}
	}
	return strings.Join(append(words, l.Name), " ")
}

// shellQuote quotes w for a shell when it needs it: an environment's name is
// the workflow file's.
func shellQuote(w string) string {
	if w != "" && strings.Trim(w, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-.") == "" {
		return w
	}
	return "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
}

func storeTitle(store string) string {
	switch store {
	case "file":
		return "secrets.env"
	case "keychain":
		return "the Keychain"
	case "env":
		return "the agent's environment"
	case "command":
		return "[secrets.commands]"
	}
	return store
}

// describe is l in a person's words.
func (l Lookup) describe() string {
	switch len(l.Scope) {
	case 0:
		return l.Name + " of the whole machine"
	case 1:
		return fmt.Sprintf("%s of repository %s", l.Name, l.Scope[0])
	}
	return fmt.Sprintf("%s of repository %s in its environment %s", l.Name, l.Scope[0], l.Scope[1])
}

// resolveFlat asks p, a store of flat names, for l. A name whose plain form is
// not clear is read in the exact form alone. When only the plain one is there,
// that is an [UnclearNameError] and not a miss: a job whose secret reads as
// empty would go on without it.
func resolveFlat(ctx context.Context, p Provider, l Lookup) (Value, string, error) {
	stored, plain := l.String(), ScopedName(l.Name, l.Scope...)
	v, source, err := resolveStored(ctx, p, stored)
	if stored == plain || !errors.Is(err, ErrNotFound) {
		if err == nil && stored != plain {
			source += " as " + stored
		}
		return v, source, err
	}
	old, _, oldErr := resolveStored(ctx, p, plain)
	old.Zero()
	switch {
	case oldErr == nil:
		return nil, "", &UnclearNameError{Stored: plain, Store: p.Name(), Asked: l}
	case !errors.Is(oldErr, ErrNotFound):
		return nil, "", oldErr
	}
	return nil, "", err
}

// resolveStored asks p for a name as it is stored. One that no store can hold,
// such as that of a repository key starting with a digit, is a miss and not a
// failure: the next, wider scope may still answer.
func resolveStored(ctx context.Context, p Provider, stored string) (Value, string, error) {
	if err := validName(stored); err != nil {
		return nil, "", fmt.Errorf("%s: %w: %w", p.Name(), err, ErrNotFound)
	}
	return resolveFrom(ctx, p, stored)
}
