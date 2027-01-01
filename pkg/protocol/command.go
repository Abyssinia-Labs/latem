package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// CommandKind names an inbound verb. The set is closed at six values.
//
// Closing it is the mechanical half of INV-2: a control plane can ask the
// agent to start work it already knows how to do, to stop work it already
// started, to say what an event would start (A52), to send it a file the
// agent itself reported collecting (A120), to install tools of the agent's
// own list by name (A124), or to turn its own updates on or off and look for
// one now (A136), and there is nothing else it can say. Adding a kind
// requires a written threat model and a change to RUNNER_SPEC §5 — it is not a
// feature.
type CommandKind string

const (
	// CommandRun asks the agent to execute a named job. See [RunRequest].
	CommandRun CommandKind = "run"
	// CommandCancel asks the agent to stop a run it owns. See [CancelRequest].
	CommandCancel CommandKind = "cancel"
	// CommandPlan asks the agent which workflow runs an event starts. It
	// reads files and runs nothing. See [PlanRequest].
	CommandPlan CommandKind = "plan"
	// CommandFetch asks the agent for one artifact it reported, by the run
	// and the path it reported it under (A120). It runs nothing and names no
	// file the agent did not name first. See [FetchRequest].
	CommandFetch CommandKind = "fetch"
	// CommandSetup asks the agent to install tools by the names in its own
	// list (A124), which it does only while a person at the machine has allowed
	// it. See [SetupRequest].
	CommandSetup CommandKind = "setup"
	// CommandSelfUpdate turns the agent's updates on or off, or has it look for
	// one now (A136). It names no release. See [SelfUpdateRequest].
	CommandSelfUpdate CommandKind = "self_update"
)

// MaxArtifactPathLength bounds [FetchRequest.Path]. A path the agent reported
// is relative to its run's artifact directory; anything longer than this was
// never one.
const MaxArtifactPathLength = 1024

// MaxCancelReasonRunes bounds [CancelRequest.Reason]. The field is display
// text originating outside the trust boundary; the cap stops it being used as
// a channel for bulk data or as a way to blow up a log line.
const MaxCancelReasonRunes = 200

// MaxIDLength bounds a run identifier.
const MaxIDLength = 64

// idPattern is deliberately narrower than "any string". See [ValidateID].
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// ValidateID checks a run identifier from outside the trust boundary.
//
// A run id is not merely a label. The agent builds filesystem paths from it —
// work/<id>, logs/<id>.log, artifacts/<id>/ — and container and VM names,
// latem-run-<id>. An id containing "/" or ".." is therefore a path traversal
// with a control plane on the far end of it: `{"id": "../../../../tmp/x"}`
// gets a file written wherever the agent's user can write.
//
// RUNNER_SPEC's INV-3 enumerates validation for repo, ref, and inputs, and
// says nothing about id, which is how this was missed. The character class
// here excludes every separator and every dot, so no id can escape a
// directory or collide with "." and "..".
//
// Consumers should still keep their own defences — see logstream.NewFileSink —
// because a single validation point that everything else trusts is exactly the
// shape of the next incident.
func ValidateID(id string) error {
	switch {
	case id == "":
		return fmt.Errorf("protocol: run id is empty")
	case len(id) > MaxIDLength:
		return fmt.Errorf("protocol: run id is %d bytes, limit %d", len(id), MaxIDLength)
	case !idPattern.MatchString(id):
		return fmt.Errorf(
			"protocol: run id %q must match %s — ids become file and container names", id, idPattern)
	}
	return nil
}

// Command is one inbound message. Exactly one payload field is populated, and
// it is the one matching Kind.
type Command struct {
	Kind   CommandKind    `json:"kind"`
	Run    *RunRequest    `json:"run,omitempty"`
	Cancel *CancelRequest `json:"cancel,omitempty"`
	Plan   *PlanRequest   `json:"plan,omitempty"`
	Fetch  *FetchRequest  `json:"fetch,omitempty"`
	Setup  *SetupRequest  `json:"setup,omitempty"`

	SelfUpdate *SelfUpdateRequest `json:"self_update,omitempty"`
}

// FetchRequest asks for one artifact, by names the agent gave it (A120).
//
// RUNNER_SPEC §17 kept content on the machine; A120 lets a control plane ask
// for one file, once, on a person's or an agent's request. What it may name is
// narrower than a path: the agent looks up (RunID, Path) in its own artifacts
// table — an exact match against what it reported — and opens only a file it
// finds there, under its own artifact directory. Path is never joined to
// anything before that lookup succeeds. A path it did not report is answered
// E_ARTIFACT, the same as one retention removed.
//
// The bytes do not travel on the connection that carried this command. The
// agent dials a second one to its control plane, at a path built from its own
// configured URL and ID (see the remote broker's artifact stream), so a large
// file never stands between a heartbeat and the network, and the command
// carries no address.
type FetchRequest struct {
	// ID names this fetch. It is the path segment of the stream the agent
	// dials, so it is held to [ValidateID]'s class.
	ID string `json:"id"`
	// RunID is the run whose artifact it is.
	RunID string `json:"run_id"`
	// Path is the artifact's path as the agent reported it ([ArtifactRef.Path]).
	Path string `json:"path"`
}

// validate checks a fetch's shape. The lookup that decides what it may open is
// the agent's, against its own table.
func (f FetchRequest) validate() error {
	if err := ValidateID(f.ID); err != nil {
		return fmt.Errorf("protocol: fetch id: %w", err)
	}
	if err := ValidateID(f.RunID); err != nil {
		return fmt.Errorf("protocol: fetch run_id: %w", err)
	}
	return ValidateArtifactPath(f.Path)
}

// ValidateArtifactPath checks a path an artifact could have been reported
// under: relative, slash-separated, with no "." or ".." segment, no empty
// segment, no backslash and no control character. It is a shape check that
// refuses early; the lookup in the agent's own table is what decides.
func ValidateArtifactPath(p string) error {
	switch {
	case p == "":
		return fmt.Errorf("protocol: artifact path is empty")
	case len(p) > MaxArtifactPathLength:
		return fmt.Errorf("protocol: artifact path is %d bytes, limit %d", len(p), MaxArtifactPathLength)
	case !utf8.ValidString(p):
		return fmt.Errorf("protocol: artifact path is not UTF-8")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return fmt.Errorf("protocol: artifact path %q has a control character or a backslash", p)
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf(
				"protocol: artifact path %q must be relative, with no empty, %q or %q segment", p, ".", "..")
		}
	}
	return nil
}

// RunRequest is the complete set of data crossing the trust boundary inbound
// for an execution.
//
// Every field is a name or an identifier. None of them can express a command,
// a script, an image, an environment, a file path, an executor, a cache
// configuration, a timeout, or a label override — the agent resolves all of
// that from a registry it read from its own disk at the resolved commit
// (INV-5). Adding a field here is a security review.
type RunRequest struct {
	ID     string            `json:"id"`
	Repo   string            `json:"repo"`             // must exist in local config
	Job    string            `json:"job"`              // must exist in the registry
	Ref    string            `json:"ref"`              // validated per INV-3
	Inputs map[string]string `json:"inputs,omitempty"` // declared inputs only
	Origin Origin            `json:"origin"`           // audit only

	// The fields below are a workflow run's job (A52), and are all set or all
	// absent: Workflow names the file — the only path an inbound field may
	// name, and only by pattern — and Job is a job's id in it.

	Workflow string `json:"workflow,omitempty"`
	// SHA is the commit to build. It must be reachable from Ref: the job
	// builds what the event named, not whatever the branch says by the time
	// the job starts.
	SHA string `json:"sha,omitempty"`
	// Event is what started the run, as data.
	Event *Event `json:"event,omitempty"`
	// Needs are the results and outputs of the jobs this one needs.
	Needs map[string]NeedResult `json:"needs,omitempty"`
	// WorkflowRunID, RunNumber and RunAttempt are the workflow run's, shared by
	// its jobs: github.run_id, github.run_number, github.run_attempt.
	WorkflowRunID string `json:"workflow_run_id,omitempty"`
	RunNumber     int64  `json:"run_number,omitempty"`
	RunAttempt    int64  `json:"run_attempt,omitempty"`
	// Token is a GitHub installation token minted for this job alone, scoped
	// by its permissions. The agent holds it in memory only — it is stripped
	// before the request is made durable — and registers it with the
	// redactor before the first step (A52, §12 as narrowed).
	Token string `json:"token,omitempty"`
	// FetchToken is a read-only GitHub token for this repository, minted for
	// the agent's own fetches and never given to a step (A72, 2.6). Token is no
	// use for that: it is cut down to the job's permissions, which may not
	// include reading the code. Held in memory only, as Token is.
	FetchToken string `json:"fetch_token,omitempty"`
	// Matrix is a matrix leg's values, a JSON object, as the plan reported
	// them (A55, 2.1). Data: the machine builds the leg only if it is one its
	// own expansion of the pinned commit's matrix yields.
	Matrix json.RawMessage `json:"matrix,omitempty"`
	// Release is the owner's signature over this one job (A129, 2.16), for a
	// ref in the repository's release_refs. The machine verifies it; without
	// a key pinned there it is refused.
	Release *Release `json:"release,omitempty"`
}

// CancelRequest carries an identifier and nothing executable.
//
// It exists because RUNNER_SPEC §11 defines a cancelled state reachable by
// broker cancellation, and because the hosted product promises a Stop button
// on a phone. Its entire effect is to cancel the context of work the agent
// itself started; it cannot name a job, a ref, a command, or a machine.
type CancelRequest struct {
	ID    string `json:"id"`
	Actor string `json:"actor,omitempty"`
	// Reason is display only. It is truncated to [MaxCancelReasonRunes] on
	// decode, never interpolated, never passed to a shell, and passes through
	// the redactor before it is logged or persisted (§16).
	Reason string `json:"reason,omitempty"`
}

// Origin records who asked, for audit and display.
//
// Nothing here is trusted. RequestedAt in particular is a timestamp from
// another machine's clock and must not be used for ordering, expiry, or any
// other decision — the agent stamps its own times (§22).
type Origin struct {
	Kind        string    `json:"kind"` // "manual" | "webhook" | "schedule" | "cli"
	Actor       string    `json:"actor,omitempty"`
	RequestedAt time.Time `json:"requested_at"`
}

// NewRunCommand builds a run command. Used by the local broker, which
// constructs commands directly rather than decoding them.
func NewRunCommand(r RunRequest) Command {
	return Command{Kind: CommandRun, Run: &r}
}

// NewPlanCommand builds a plan command.
func NewPlanCommand(p PlanRequest) Command {
	return Command{Kind: CommandPlan, Plan: &p}
}

// NewFetchCommand builds a fetch command.
func NewFetchCommand(f FetchRequest) Command {
	return Command{Kind: CommandFetch, Fetch: &f}
}

// NewCancelCommand builds a cancel command with its reason already normalized.
func NewCancelCommand(c CancelRequest) Command {
	c.Normalize()
	return Command{Kind: CommandCancel, Cancel: &c}
}

// Normalize applies the bounds this type promises. It is called on decode and
// by [NewCancelCommand], so no path can produce an over-long reason.
func (c *CancelRequest) Normalize() {
	if utf8.RuneCountInString(c.Reason) > MaxCancelReasonRunes {
		runes := []rune(c.Reason)
		c.Reason = string(runes[:MaxCancelReasonRunes])
	}
}

// Validate checks structural well-formedness: that the kind is known, that
// the payload matches it, and that an identifier is present.
//
// It deliberately does not check anything semantic. Whether Repo appears in
// local config, whether Ref survives the INV-3 regex, whether Job exists in
// the registry, and whether every input is declared are decided by
// internal/registry against state this package cannot see, as the ordered
// gate chain in RUNNER_SPEC §10. A Command that validates here is
// well-formed, not safe.
func (c Command) Validate() error {
	// other names a payload that does not belong to the kind, so a refusal
	// says which one.
	other := func(kind CommandKind) string {
		for _, p := range []struct {
			kind CommandKind
			set  bool
		}{{CommandRun, c.Run != nil}, {CommandCancel, c.Cancel != nil}, {CommandPlan, c.Plan != nil}, {CommandFetch, c.Fetch != nil}, {CommandSetup, c.Setup != nil}, {CommandSelfUpdate, c.SelfUpdate != nil}} {
			if p.set && p.kind != kind {
				return string(p.kind)
			}
		}
		return ""
	}
	switch c.Kind {
	case CommandRun:
		if c.Run == nil {
			return fmt.Errorf("protocol: command kind %q with no run payload", c.Kind)
		}
		if o := other(c.Kind); o != "" {
			return fmt.Errorf("protocol: command kind %q carries a %s payload", c.Kind, o)
		}
		if err := ValidateID(c.Run.ID); err != nil {
			return err
		}
		return c.Run.validateWorkflowRun()

	case CommandCancel:
		if c.Cancel == nil {
			return fmt.Errorf("protocol: command kind %q with no cancel payload", c.Kind)
		}
		if o := other(c.Kind); o != "" {
			return fmt.Errorf("protocol: command kind %q carries a %s payload", c.Kind, o)
		}
		return ValidateID(c.Cancel.ID)

	case CommandPlan:
		if c.Plan == nil {
			return fmt.Errorf("protocol: command kind %q with no plan payload", c.Kind)
		}
		if o := other(c.Kind); o != "" {
			return fmt.Errorf("protocol: command kind %q carries a %s payload", c.Kind, o)
		}
		if err := ValidateID(c.Plan.ID); err != nil {
			return err
		}
		if c.Plan.Repo == "" {
			return fmt.Errorf("protocol: plan %s names no repo", c.Plan.ID)
		}
		if c.Plan.FetchToken != "" && !validToken(c.Plan.FetchToken) {
			return fmt.Errorf("protocol: plan fetch_token is not one printable word")
		}
		return c.Plan.Event.validate()

	case CommandFetch:
		if c.Fetch == nil {
			return fmt.Errorf("protocol: command kind %q with no fetch payload", c.Kind)
		}
		if o := other(c.Kind); o != "" {
			return fmt.Errorf("protocol: command kind %q carries a %s payload", c.Kind, o)
		}
		return c.Fetch.validate()

	case CommandSetup:
		if c.Setup == nil {
			return fmt.Errorf("protocol: command kind %q with no setup payload", c.Kind)
		}
		if o := other(c.Kind); o != "" {
			return fmt.Errorf("protocol: command kind %q carries a %s payload", c.Kind, o)
		}
		return c.Setup.validate()

	case CommandSelfUpdate:
		if c.SelfUpdate == nil {
			return fmt.Errorf("protocol: command kind %q with no self_update payload", c.Kind)
		}
		if o := other(c.Kind); o != "" {
			return fmt.Errorf("protocol: command kind %q carries a %s payload", c.Kind, o)
		}
		return c.SelfUpdate.validate()

	case "":
		return fmt.Errorf("protocol: command has no kind")

	default:
		return fmt.Errorf(
			"protocol: unknown command kind %q; the inbound set is closed to %q, %q, %q, %q, %q and %q (INV-2)",
			c.Kind, CommandRun, CommandCancel, CommandPlan, CommandFetch, CommandSetup, CommandSelfUpdate)
	}
}

// UnmarshalJSON decodes strictly and rejects anything it does not recognise.
//
// Two properties matter here, and both are INV-2 obligations rather than
// stylistic choices:
//
// Unknown kinds fail. Go's default decoding would leave an unrecognised kind
// as an ordinary string and both payloads nil, which a careless caller could
// read as "nothing to do" — a silent no-op where a refusal belongs.
//
// Unknown fields fail, at every level, including inside the payloads. That
// costs forward compatibility: a control plane that adds a field breaks older
// agents loudly. At a trust boundary that is the trade worth making, and the
// spec already treats adding a field as a security review. The alternative is
// an agent that silently ignores part of what it was sent.
func (c *Command) UnmarshalJSON(b []byte) error {
	// A distinct type breaks the recursion into this method.
	type wire Command

	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()

	var w wire
	if err := dec.Decode(&w); err != nil {
		return fmt.Errorf("protocol: decoding command: %w", err)
	}

	cmd := Command(w)
	if err := cmd.Validate(); err != nil {
		return err
	}
	if cmd.Cancel != nil {
		cmd.Cancel.Normalize()
	}

	*c = cmd
	return nil
}
