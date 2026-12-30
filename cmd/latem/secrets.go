package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/Abyssinia-Labs/latem/internal/config"
	"github.com/Abyssinia-Labs/latem/internal/logstream"
	"github.com/Abyssinia-Labs/latem/internal/secrets"
)

func newSecretsCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secrets",
		Short: "Store, list and remove the secrets this machine's jobs read",
		Long: `Store, list and remove the secrets this machine's jobs read.

A workflow reads ${{ secrets.NAME }}; the machine answers it, never a
control plane (INV-2, §15). A name is looked up most specific first: for a
job in an environment, <repo>__<env>__NAME, then <repo>__NAME, then NAME —
so --repo and --env say which jobs a value is for, and a value with neither
is for every job on the machine.

Values go in the macOS Keychain (service "latem") on a Mac, and in
~/.latem/secrets.env at mode 0600 everywhere else; --store picks one. Either
is read afresh by every run, so nothing needs a reload. A value never travels
as an argument: ` + "`set`" + ` reads it from stdin, or from a prompt that does not
echo, and ` + "`list`" + ` prints names and never values.`,
		Args: noArgs,
		RunE: func(c *cobra.Command, _ []string) error { return c.Help() },
	}
	cmd.AddCommand(newSecretsSetCommand(), newSecretsListCommand(), newSecretsRmCommand(),
		newSecretsRenameCommand(), newSecretsCopyCommand())
	return cmd
}

// scopeFlags are --repo and --env, shared by secrets and vars.
type scopeFlags struct {
	repo, env string
}

func (f *scopeFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.repo, "repo", "", "the repository it is for: its key, or owner/name (default: every repository)")
	cmd.Flags().StringVar(&f.env, "env", "", "the GitHub environment it is for (needs --repo)")
}

// secretScope is where a value applies, resolved against the config.
type secretScope struct {
	repo string // a [repos.*] key, or "" for the whole machine
	env  string
}

func (s secretScope) parts() []string {
	switch {
	case s.repo == "":
		return nil
	case s.env == "":
		return []string{s.repo}
	default:
		return []string{s.repo, s.env}
	}
}

func (s secretScope) String() string {
	switch {
	case s.repo == "":
		return "every repository"
	case s.env == "":
		return "repo " + s.repo
	default:
		return "repo " + s.repo + ", environment " + s.env
	}
}

// resolve turns --repo and --env into a scope. --repo must name a repository
// this machine builds: a secret scoped to a key nothing uses is a value no run
// will ever read.
func (f scopeFlags) resolve() (secretScope, error) {
	if f.env != "" && f.repo == "" {
		return secretScope{}, usageErrorf("--env needs --repo: an environment belongs to a repository")
	}
	if f.repo == "" {
		return secretScope{}, nil
	}
	key, err := resolveRepoKey(f.repo)
	if err != nil {
		return secretScope{}, err
	}
	return secretScope{repo: key, env: strings.TrimSpace(f.env)}, nil
}

// storedName is the name a value is filed under: name with the scope's
// parts, exactly as the run's lookup builds it (secrets.StoredName).
func storedName(name string, scope secretScope) (string, error) {
	if err := secrets.ValidName(name); err != nil {
		return "", usageErrorf("%v", err)
	}
	l := secrets.Lookup{Scope: scope.parts(), Name: name}
	if long := l.TooLong(); long != "" {
		return "", usageErrorf("%s. Give it a shorter name, here and in the workflow that reads it", long)
	}
	stored := l.String()
	if err := secrets.ValidName(stored); err != nil {
		// A repository key that starts with a digit makes a name no
		// provider can hold, and the run's lookup skips that scope.
		return "", fmt.Errorf("%s cannot scope a secret: %q is not a name a secret store can hold (%v); "+
			"re-add the repository under a --key that starts with a letter", scope, stored, err)
	}
	return stored, nil
}

// secretStores are the places a value can go on this machine. keychain is nil
// off macOS.
type secretStores struct {
	keychain secrets.Store
	file     secrets.Store
	// openvault lists what the vault holds, and is read only when config.toml
	// says `[secrets] vault = true`. latem never writes to it: a value
	// goes in with `latem-vault set`, on whichever machine may write the
	// collection, and syncs from there (A86).
	openvault openVaultLister
}

// openVaultLister is [secrets.OpenVaultProvider]'s listings: the entries it
// holds, and a repository's variables (A96).
type openVaultLister interface {
	Index(ctx context.Context, repos []string) (*secrets.VaultIndex, error)
	Variables(ctx context.Context, collection string, envs func(string) bool) (secrets.Variables, error)
	// ThisDevice names this device as `latem-vault scope` takes it (A97).
	ThisDevice(ctx context.Context) (string, error)
	// KeyPassphrase reports whether this device's key opens with a
	// passphrase, and whether that could be told (A104).
	KeyPassphrase() (passphrase, known bool)
}

// onceOpenVault answers each listing once. A readiness beat reads the
// inventory once per repository (analyzeWorkflows), and each reading lists
// every repository's collection, so without it a beat would ask OpenVault for
// repositories squared. A secretStores lives for one command or one beat, and
// so does what this remembers.
type onceOpenVault struct {
	inner openVaultLister
	mu    sync.Mutex
	seen  map[string]onceAnswer
	vars  map[string]onceVars

	deviceAsked bool
	device      string
	deviceErr   error
}

type onceVars struct {
	vars secrets.Variables
	err  error
}

// ThisDevice asks the service once.
func (o *onceOpenVault) KeyPassphrase() (bool, bool) { return o.inner.KeyPassphrase() }

func (o *onceOpenVault) ThisDevice(ctx context.Context) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.deviceAsked {
		o.device, o.deviceErr = o.inner.ThisDevice(ctx)
		o.deviceAsked = true
	}
	return o.device, o.deviceErr
}

// Variables reads a collection's variables once, every environment's: each
// repository's jobs are checked against the same answer, in a readiness beat
// as in one command.
func (o *onceOpenVault) Variables(ctx context.Context, collection string, envs func(string) bool) (secrets.Variables, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	a, ok := o.vars[collection]
	if !ok {
		a.vars, a.err = o.inner.Variables(ctx, collection, nil)
		if o.vars == nil {
			o.vars = map[string]onceVars{}
		}
		o.vars[collection] = a
	}
	if a.err != nil || envs == nil {
		return a.vars, a.err
	}
	out := secrets.Variables{}
	for env, v := range a.vars {
		if envs(env) {
			out[env] = v
		}
	}
	return out, nil
}

type onceAnswer struct {
	index *secrets.VaultIndex
	err   error
}

func (o *onceOpenVault) Index(ctx context.Context, repos []string) (*secrets.VaultIndex, error) {
	key := strings.Join(slices.Sorted(slices.Values(repos)), "\x00")
	o.mu.Lock()
	defer o.mu.Unlock()
	if a, ok := o.seen[key]; ok {
		return a.index, a.err
	}
	index, err := o.inner.Index(ctx, repos)
	if o.seen == nil {
		o.seen = map[string]onceAnswer{}
	}
	o.seen[key] = onceAnswer{index, err}
	return index, err
}

// newSecretStores is a seam: a test must never write to, list, or delete from
// the Keychain of the machine running it, nor ask its OpenVault anything.
var newSecretStores = func(paths config.Paths) (secretStores, error) {
	st := secretStores{file: secrets.NewFileStore(paths.SecretsEnv)}
	if socket, err := secrets.OpenVaultSocket(os.Environ()); err == nil {
		st.openvault = &onceOpenVault{inner: secrets.NewOpenVaultProvider(socket, 0).WithCommand(vaultCommand())}
	}
	if runtime.GOOS == "darwin" {
		kc, err := secrets.NewKeychainStore("", secrets.ExecRunner{})
		if err != nil {
			return st, err
		}
		st.keychain = kc
	}
	return st, nil
}

// chosen is the one store --store names, or all of them.
func (s secretStores) chosen(choice string) ([]secrets.Store, error) {
	if choice == "" || choice == "auto" {
		return s.all(), nil
	}
	one, err := s.pick(choice)
	if err != nil {
		return nil, err
	}
	return []secrets.Store{one}, nil
}

// pick chooses the store --store names, defaulting to the platform's.
func (s secretStores) pick(choice string) (secrets.Store, error) {
	switch choice {
	case "", "auto":
		if s.keychain != nil {
			return s.keychain, nil
		}
		return s.file, nil
	case "keychain":
		if s.keychain == nil {
			return nil, usageErrorf("--store keychain: there is no Keychain on %s; use --store file", runtime.GOOS)
		}
		return s.keychain, nil
	case "file":
		return s.file, nil
	}
	return nil, usageErrorf("--store %q: one of keychain, file", choice)
}

// all lists the stores that exist here, in the order the chain reads them —
// secrets.env before the Keychain (§15).
func (s secretStores) all() []secrets.Store {
	out := []secrets.Store{s.file}
	if s.keychain != nil {
		out = append(out, s.keychain)
	}
	return out
}

func newSecretsSetCommand() *cobra.Command {
	var (
		scope scopeFlags
		store string
	)
	cmd := &cobra.Command{
		Use:   "set [--repo R] [--env E] NAME",
		Short: "Store a secret's value, read from stdin or a hidden prompt",
		Long: `Store a secret's value, read from stdin or a hidden prompt.

  latem secrets set --repo latem-cloud --env production CONVEX_DEPLOY_KEY
  pbpaste | latem secrets set CLOUDFLARE_API_TOKEN
  latem secrets set --repo app APP_STORE_CONNECT_KEY_P8 < AuthKey_ABC123.p8

Piped in, a one-line value loses its trailing newline — what echo and
pbpaste add — and a multi-line one, a PEM, is kept byte for byte. There is no
way to pass the value as an argument, because an argument is in your shell
history and in every user's process listing.

Setting a name that already has a value replaces it.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 {
				return usageErrorf("%s takes the NAME only; the value is read from stdin or the prompt, "+
					"never from the command line, where it would land in shell history", cmd.CommandPath())
			}
			return exactArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			sc, err := scope.resolve()
			if err != nil {
				return err
			}
			name := args[0]
			stored, err := storedName(name, sc)
			if err != nil {
				return err
			}
			paths := config.DerivePaths(configDir())
			stores, err := newSecretStores(paths)
			if err != nil {
				return err
			}
			dst, err := stores.pick(store)
			if err != nil {
				return err
			}

			value, err := readSecretValue(cmd.Context(), cmd.InOrStdin(), cmd.ErrOrStderr(), name, sc)
			if err != nil {
				return err
			}
			defer value.Zero()
			if err := secrets.Change(cmd.Context(), paths.Dir, func() error {
				return dst.Set(cmd.Context(), stored, value)
			}); err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			printf(out, "stored %s for %s, in the %s as %s\n", name, sc, storeWord(dst), stored)
			if logstream.TooShort(value) {
				printf(out, "\nwarning: values shorter than %d bytes are not redacted from build logs (§16)\n",
					logstream.MinRedactableLength)
			}
			if warning := setShadow(cmd.Context(), stores, dst, sc, name); warning != "" {
				printf(out, "\nwarning: %s\n", warning)
			}
			return nil
		},
	}
	scope.register(cmd)
	cmd.Flags().StringVar(&store, "store", "auto", "where to keep it: keychain (macOS default) or file (secrets.env)")
	return cmd
}

// setShadow is what keeps a job from the value that `secrets set` just put in
// dst, or "": it asks the stores' listings as a run asks the stores (A131), so
// what it says to remove is what a run reads instead. Nothing is said of a
// store that cannot be listed.
func setShadow(ctx context.Context, stores secretStores, dst secrets.Store, sc secretScope, name string) string {
	cfg, err := loadConfig()
	if err != nil {
		// A machine with no config yet has its stores all the same.
		cfg = &config.Config{Paths: config.DerivePaths(configDir())}
	}
	inv, err := secretInventory(ctx, cfg, stores)
	if err != nil {
		return ""
	}
	l := secrets.Lookup{Scope: sc.parts(), Name: name}
	found, err := secrets.FindAt(ctx, inv.chain(true), l)
	var unclear *secrets.UnclearNameError
	switch {
	case errors.As(err, &unclear):
		return fmt.Sprintf("a job that reads this value is refused all the same: %s has %s, which can be read as this secret "+
			"and as another one. Store this value there too, and the job gets it:\n  latem secrets set --store %s %s\n"+
			"Only if %s is an old value of this one, and no job reads it as the other, remove it instead:\n"+
			"  latem secrets rm --store %s --stored %s",
			storeIn(unclear.Store), unclear.Stored, unclear.Store, scopeArgs(sc, name), unclear.Stored, unclear.Store, unclear.Stored)
	case err != nil:
		return fmt.Sprintf("a job that reads this value is refused: %v", err)
	case !found.Held || found.Store == dst.Name():
		return ""
	case found.Store == secrets.VaultStore:
		where := inv.vault.Entry(l.Scope, name)
		return fmt.Sprintf("the vault holds %s, and is read first — this value is used only once it is "+
			"gone from there:\n  %s delete %s", where, vaultCommand(), where)
	}
	return fmt.Sprintf("%s also defines %s, and is read first — remove it so this value is used:\n"+
		"  latem secrets rm --store %s %s", storeIn(found.Store), l, found.Store, scopeArgs(sc, name))
}

// storeIn is storeWord for a store's name.
func storeIn(name string) string {
	if name == "keychain" {
		return "the Keychain"
	}
	return "secrets.env"
}

// storeWord names a store in a sentence.
func storeWord(s secrets.Store) string {
	if s.Name() == "keychain" {
		return "Keychain"
	}
	return "secrets.env"
}

// scopeArgs is the --repo/--env/NAME tail of a command line for a scope.
func scopeArgs(sc secretScope, name string) string {
	var b strings.Builder
	if sc.repo != "" {
		b.WriteString("--repo " + sc.repo + " ")
	}
	if sc.env != "" {
		b.WriteString("--env " + shellWord(sc.env) + " ")
	}
	return b.String() + name
}

// readSecretValue reads the value from a terminal without echoing it, or
// from whatever is piped in.
func readSecretValue(ctx context.Context, in io.Reader, prompt io.Writer, name string, sc secretScope) (secrets.Value, error) {
	var value []byte
	if f, ok := in.(*os.File); ok && isTerminal(f) {
		line, err := readHidden(ctx, f, prompt, fmt.Sprintf("value for %s (%s, not echoed)", name, sc))
		if err != nil {
			return nil, err
		}
		value = line
	} else {
		data, err := io.ReadAll(io.LimitReader(in, secrets.MaxFileSize+1))
		if err != nil {
			return nil, fmt.Errorf("reading the value from stdin: %w", err)
		}
		if len(data) > secrets.MaxFileSize {
			secrets.Value(data).Zero()
			return nil, fmt.Errorf("the value on stdin is larger than %d bytes", secrets.MaxFileSize)
		}
		value = trimPipedValue(data)
	}
	if len(value) == 0 {
		return nil, fmt.Errorf("no value arrived for %s; an empty secret is GitHub's unset one — "+
			"`latem secrets rm` removes a value instead", name)
	}
	if err := checkControl(name, value); err != nil {
		secrets.Value(value).Zero()
		return nil, fmt.Errorf("%w; nothing was stored. Type it again without moving the cursor, or pipe it in; "+
			"a binary file goes in base64-encoded, as GitHub would need it", err)
	}
	return secrets.Value(value), nil
}

// checkControl refuses a value with a control character in it other than tab
// and the line endings a PEM has. None belongs in a token, and the one that
// gets in is the escape an arrow key types at a prompt that does not echo:
// the token stored with it was refused by Cloudflare, a run later, with
// nothing to say why. The error names the character and never the value.
func checkControl(name string, value []byte) error {
	for i, b := range value {
		if (b >= 0x20 && b != 0x7f) || b == '\t' || b == '\n' || b == '\r' {
			continue
		}
		what, why := fmt.Sprintf("control character 0x%02x", b), ""
		switch b {
		case 0x1b:
			what, why = "an escape character", " (an arrow key types one, and so do a terminal's paste markers)"
		case 0x00:
			what = "a NUL byte"
		case 0x7f:
			what = "a DEL character"
		}
		return fmt.Errorf("the value for %s has %s at byte %d of %d%s", name, what, i+1, len(value), why)
	}
	return nil
}

// trimPipedValue drops the newline `echo` and `pbpaste` end a one-line value
// with. A value with a newline anywhere else is multi-line — a PEM — and its
// final newline is part of it.
func trimPipedValue(b []byte) []byte {
	if bytes.Count(b, []byte("\n")) != 1 || !bytes.HasSuffix(b, []byte("\n")) {
		return b
	}
	b = bytes.TrimSuffix(b, []byte("\n"))
	return bytes.TrimSuffix(b, []byte("\r"))
}

// isTerminal reports whether f is a character device other than /dev/null —
// a terminal, for the purposes of deciding to prompt. A stat, not a terminal
// library, for the reason useColor gives.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	// /dev/null is a character device too, and it is the stdin of a script
	// or a service that has none: a question there would read nothing.
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(info, null)
}

// readHidden prompts on prompt and reads one line from the terminal f with
// echo off, through stty(1) rather than a terminal library. The terminal's
// settings are restored on every path out, a cancelled context included.
//
// Canonical mode goes off with echo. The terminal's line discipline holds at
// most MAX_CANON bytes of a line — 1024 on macOS — and rings the bell at the
// rest, newline included, so a long token pasted at the prompt never arrived
// and the command waited for ever. Read a byte at a time instead, this does
// the editing a prompt needs: erase, kill the line, end of input.
func readHidden(ctx context.Context, f *os.File, prompt io.Writer, label string) ([]byte, error) {
	printf(prompt, "%s: ", label)
	saved, err := sttySettings(f)
	if err != nil {
		return nil, fmt.Errorf("reading the terminal's settings: %w; pipe the value in instead", err)
	}
	if err := stty(f, "-echo", "-icanon", "min", "1", "time", "0"); err != nil {
		_ = stty(f, saved)
		return nil, fmt.Errorf("turning off echo: %w; pipe the value in instead", err)
	}
	defer func() {
		_ = stty(f, saved)
		printf(prompt, "\n")
	}()

	type result struct {
		line []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		line, err := readTypedLine(bufio.NewReader(f))
		done <- result{line, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-done:
		if r.err != nil && !errors.Is(r.err, io.EOF) {
			return nil, r.err
		}
		return r.line, nil
	}
}

// readTypedLine reads one line from a terminal in non-canonical mode, applying
// the edits canonical mode would have: erase removes the last character
// rather than the last byte, ^U clears the line, ^D ends input.
func readTypedLine(r io.ByteReader) ([]byte, error) {
	var line []byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			return line, err
		}
		switch b {
		case '\n', '\r':
			return line, nil
		case 0x7f, 0x08: // DEL, BS
			if len(line) > 0 {
				_, n := utf8.DecodeLastRune(line)
				line = line[:len(line)-n]
			}
		case 0x15: // ^U
			line = line[:0]
		case 0x04: // ^D
			if len(line) == 0 {
				return line, io.EOF
			}
			return line, nil
		default:
			line = append(line, b)
		}
	}
}

// sttySettings is the terminal's state as `stty -g` prints it, which stty
// takes back as one argument.
func sttySettings(f *os.File) (string, error) {
	c := exec.Command("stty", "-g")
	c.Stdin = f
	out, err := c.Output()
	return strings.TrimSpace(string(out)), err
}

func stty(f *os.File, args ...string) error {
	// #nosec G204 -- args are the literals above, or what `stty -g` printed;
	// there is no shell.
	c := exec.Command("stty", args...)
	c.Stdin = f
	return c.Run()
}

func newSecretsListCommand() *cobra.Command {
	var scope scopeFlags
	cmd := &cobra.Command{
		Use:   "list [--repo R] [--env E]",
		Short: "List the secrets stored on this machine, by name and scope",
		Long: `List the secrets stored on this machine, by name and scope.

Names only, never values: nothing is decrypted to list them. The Keychain's
items are read from their attributes, secrets.env's from the names its lines
declare, and [secrets.commands] from config.toml. With [secrets] vault =
true, the vault's are listed too, as store "vault", from each repository's collection, and a
repository this machine has no collection for is named. LATEM_SECRET_* variables in
the agent's own environment answer too and are not listed: that environment
is the service manager's, not this shell's.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sc, err := scope.resolve()
			if err != nil {
				return err
			}
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			stores, err := newSecretStores(cfg.Paths)
			if err != nil {
				return err
			}
			inv, err := secretInventory(cmd.Context(), cfg, stores)
			if err != nil {
				return err
			}
			var rows [][]string
			unclear := 0
			for _, e := range inv.entries(cfg, sc) {
				if e.unclear {
					unclear++
				}
				where := strings.Join(e.stores, ", ")
				if !e.unclear {
					where += inv.answers(cmd.Context(), e)
				}
				rows = append(rows, []string{e.scopeLabel(), e.name, where})
			}
			inv.printOpenVault(cmd.ErrOrStderr(), sc)
			if len(rows) == 0 {
				printf(cmd.ErrOrStderr(), "no secrets stored for %s — `latem secrets set` stores one\n", sc)
				return nil
			}
			printTable(cmd.OutOrStdout(), []string{"SCOPE", "NAME", "STORE"}, rows)
			if unclear > 0 {
				printf(cmd.ErrOrStderr(), "\nno job is given a value listed with the scope \"?\": its name can be read in more "+
					"than one way. Say what it is with\n  latem secrets rename --stored STORED [--repo R] [--env E] NAME\n")
			}
			return nil
		},
	}
	scope.register(cmd)
	return cmd
}

func newSecretsRmCommand() *cobra.Command {
	var (
		scope  scopeFlags
		store  string
		asKept bool
	)
	cmd := &cobra.Command{
		Use:   "rm [--repo R] [--env E] NAME",
		Short: "Remove a secret's value",
		Long: `Remove a secret's value.

Removes it from every store that holds it under this scope, or from the one
--store names. A wider scope's value — the machine-wide NAME, when this was
--repo's — is not touched, and is what a run reads from now on if it exists.

With --stored, NAME is the whole name as the store has it, for one that
` + "`latem secrets list`" + ` shows with the scope "?".`,
		Args: exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if asKept && (scope.repo != "" || scope.env != "") {
				return usageErrorf("--stored takes the whole stored name, so it goes without --repo and --env")
			}
			sc, err := scope.resolve()
			if err != nil {
				return err
			}
			stored, of := args[0], "as it was stored"
			if !asKept {
				if stored, err = storedName(args[0], sc); err != nil {
					return err
				}
				of = sc.String()
			}
			paths := config.DerivePaths(configDir())
			stores, err := newSecretStores(paths)
			if err != nil {
				return err
			}
			targets, err := stores.chosen(store)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			removed := 0
			if err := secrets.Change(cmd.Context(), paths.Dir, func() error {
				for _, s := range targets {
					ok, err := s.Remove(cmd.Context(), stored)
					if err != nil {
						return err
					}
					if ok {
						removed++
						printf(out, "removed %s (%s) from the %s\n", args[0], of, storeWord(s))
					}
				}
				return nil
			}); err != nil {
				return err
			}
			if removed == 0 && asKept {
				return fmt.Errorf("nothing is stored as %s", stored)
			}
			if removed == 0 {
				return fmt.Errorf("no value for %s is stored for %s", args[0], sc)
			}
			return nil
		},
	}
	scope.register(cmd)
	cmd.Flags().StringVar(&store, "store", "auto", "remove from this store only: keychain or file")
	cmd.Flags().BoolVar(&asKept, "stored", false, "NAME is the whole name as the store has it")
	return cmd
}

// inventory is every stored secret name on the machine and where each is
// held. It is built from names alone: no value is kept, and none but
// secrets.env's is read, which has its names and its values in one file.
type inventory struct {
	// vault is what the vault holds for the configured repositories, nil when
	// it is not read or does not answer.
	vault *secrets.VaultIndex
	// flat are the stores that keep a value under one name, in the order a run
	// asks them, after the vault.
	flat []*secrets.Index
	// openvaultErr is why OpenVault could not be listed: most often, its
	// service is not running. Its names are then absent, and so is every
	// run's answer from it, so a list without them is the truth about what a
	// job would read now.
	openvaultErr error
}

// secretInventory lists stored names from every store and from
// [secrets.commands]. LATEM_SECRET_* variables are not in it: they are in the
// environment of the agent and not of this command.
func secretInventory(ctx context.Context, cfg *config.Config, stores secretStores) (inventory, error) {
	var inv inventory
	if cfg.Secrets.Vault && stores.openvault != nil {
		// Only the configured repositories' collections: the vault's others
		// are not latem's.
		inv.vault, inv.openvaultErr = stores.openvault.Index(ctx, slices.Sorted(maps.Keys(cfg.Repos)))
		if inv.openvaultErr != nil {
			inv.vault = nil
		}
	}
	for _, s := range stores.all() {
		if s == nil {
			continue // none configured: doctor reads needs, not secrets
		}
		x, err := secrets.IndexOf(ctx, s)
		if err != nil {
			return inv, err
		}
		inv.flat = append(inv.flat, x)
	}
	if len(cfg.Secrets.Commands) > 0 {
		inv.flat = append(inv.flat, secrets.NewIndex("command", slices.Collect(maps.Keys(cfg.Secrets.Commands))...))
	}
	return inv, nil
}

// chain asks the inventory as a run asks the stores: the same [secrets.Chain],
// in the same order (A86), over what they list.
func (inv inventory) chain(vault bool) *secrets.Chain {
	var providers []secrets.Provider
	if vault && inv.vault != nil {
		providers = append(providers, inv.vault)
	}
	for _, x := range inv.flat {
		providers = append(providers, x)
	}
	return secrets.NewChain(providers...)
}

// find is what job gets for name, as the run would find it. An error is what
// the run would stop with.
func (inv inventory) find(ctx context.Context, job secrets.Reader, name string) (secrets.Found, error) {
	return job.Find(ctx, inv.chain(true), name)
}

// onlyInVault reports whether the vault alone holds name for job, so that
// without reading the vault it would read as unset (A97).
func (inv inventory) onlyInVault(ctx context.Context, job secrets.Reader, name string) bool {
	with, err := inv.find(ctx, job, name)
	if err != nil || !with.Held {
		return false
	}
	// Refused is as good as unset: the vault is what gives it to the job.
	without, err := job.Find(ctx, inv.chain(false), name)
	return err != nil || !without.Held
}

// printOpenVault says what the vault could not list for sc, by name: a
// service that is not running, or a repository this machine has no
// collection for.
func (inv inventory) printOpenVault(w io.Writer, sc secretScope) {
	if inv.openvaultErr != nil {
		printf(w, "%v — the vault's names are not listed\n", inv.openvaultErr)
		return
	}
	if inv.vault == nil {
		return
	}
	for _, repo := range inv.vault.Absent {
		if sc.repo == "" || sc.repo == repo {
			printf(w, "vault: this machine has no collection %s, so none of %s's secrets come from the vault here\n",
				repo, repo)
		}
	}
}

// inventoryEntry is one stored name, decoded into its scope.
type inventoryEntry struct {
	scope  secretScope
	name   string
	stores []string
	// unclear is a name that can be read in more than one way, which no job
	// is given; name is then all of it (A131).
	unclear bool
}

func (e inventoryEntry) scopeLabel() string {
	switch {
	case e.unclear:
		return "?"
	case e.scope.repo == "":
		return "*"
	case e.scope.env == "":
		return e.scope.repo
	default:
		return e.scope.repo + " / " + e.scope.env
	}
}

// entries is what sc has in every store, by scope and name; the zero scope is
// all of it.
//
// The stores of flat names are read back from them. A repository is one this
// config has: its key's scoped form is what is stored. MY__KEY with no
// repository MY here is not read as anything, since it may be what a repository
// that was removed left behind. An environment comes back as it is stored,
// prod_eu for prod-eu, and is the one it is listed for in either spelling.
//
// The vault keeps the parts as they are, and finds each by its own spelling
// alone, so that is how it is listed.
func (inv inventory) entries(cfg *config.Config, sc secretScope) []inventoryEntry {
	repoOf := map[string]string{}
	for key := range cfg.Repos {
		repoOf[strings.TrimSuffix(secrets.ScopedName("", key), secrets.ScopeSeparator)] = key
	}
	var out []inventoryEntry
	add := func(e inventoryEntry, store string, inEnv bool) {
		if sc.repo != "" && (e.scope.repo != sc.repo || (sc.env != "" && !inEnv)) {
			return
		}
		if i := slices.IndexFunc(out, func(o inventoryEntry) bool {
			return o.scope == e.scope && o.name == e.name && o.unclear == e.unclear
		}); i >= 0 {
			out[i].stores = append(out[i].stores, store)
			return
		}
		e.stores = []string{store}
		out = append(out, e)
	}
	if inv.vault != nil {
		for _, l := range inv.vault.Listed() {
			e := inventoryEntry{name: l.Name, scope: secretScope{repo: l.Scope[0]}}
			if len(l.Scope) == 2 {
				e.scope.env = l.Scope[1]
			}
			add(e, secrets.VaultStore, e.scope.env == sc.env)
		}
	}
	for _, x := range inv.flat {
		for _, stored := range x.Names() {
			e := inventoryEntry{name: stored}
			scope, name, ok := secrets.ParseStored(stored)
			key := ""
			if len(scope) > 0 {
				key = repoOf[scope[0]]
			}
			switch {
			case !ok, len(scope) > 0 && key == "":
				e.unclear = true
			default:
				e.name, e.scope.repo = name, key
				if len(scope) == 2 {
					e.scope.env = scope[1]
				}
			}
			add(e, x.Name(), secrets.ScopedName("", e.scope.env) == secrets.ScopedName("", sc.env))
		}
	}
	slices.SortStableFunc(out, func(a, b inventoryEntry) int {
		return cmp.Or(strings.Compare(a.sortKey(), b.sortKey()), strings.Compare(a.scope.env, b.scope.env))
	})
	return out
}

// answers says which of an entry's stores a run reads, asked as a run asks
// them, when that is not plain from the row.
func (inv inventory) answers(ctx context.Context, e inventoryEntry) string {
	found, err := secrets.FindAt(ctx, inv.chain(true), secrets.Lookup{Scope: e.scope.parts(), Name: e.name})
	switch {
	case err != nil:
		return " (a job that reads it is refused)"
	case !found.Held:
		return " (empty)"
	case len(e.stores) > 1:
		return " (" + found.Store + " answers)"
	}
	return ""
}

// sortKey is the entry's name in a store of flat ones.
func (e inventoryEntry) sortKey() string {
	if e.unclear {
		return e.name
	}
	return secrets.StoredName(e.name, e.scope.parts()...)
}
