package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// Update publishes a state transition. It is idempotent by (run id, state):
// a broker receiving the same transition twice must treat the second as a
// no-op, because the agent replays unacknowledged transitions on reconnect.
//
// Runner, ExpiresAt, and CancelReason were added in amendment A8. Draft 02's
// Update could not express any of them, which left three columns of the §22
// schema unreachable through the [store.Store] interface that owns it: the
// deadline set on entering a waiting state, the reason a run was stopped, and
// which runner claimed the work. Each also belongs on the wire — a control
// plane showing a run wants all three.
type Update struct {
	State      RunState      `json:"state"`
	ExitCode   *int          `json:"exit_code,omitempty"`
	ErrorCode  ErrorCode     `json:"error_code,omitempty"`
	ErrorMsg   string        `json:"error_message,omitempty"`
	StartedAt  *time.Time    `json:"started_at,omitempty"`
	FinishedAt *time.Time    `json:"finished_at,omitempty"`
	Artifacts  []ArtifactRef `json:"artifacts,omitempty"`

	// Runner names the execution slot that claimed this run. It is not known
	// at Create time — gate 13 selects it during preparing, after the claim.
	Runner string `json:"runner,omitempty"`

	// ExpiresAt is the approval_ttl or queue_ttl deadline (§11). Set on
	// entering queued or awaiting_approval; a transition out of a waiting
	// state clears it. Only the caller knows the configured TTLs, which is
	// why this travels with the transition rather than being derived.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`

	// CancelReason echoes [CancelRequest.Reason] for audit and display. It
	// originated outside the trust boundary, so it is redacted and truncated
	// before it reaches here, exactly like ErrorMsg.
	CancelReason string `json:"cancel_reason,omitempty"`

	// RefNormalized is the fully-qualified ref that policy was matched against
	// (INV-5), and SHA is the commit it resolved to. Both are decided at gates
	// 7 and 9, long after the run row is created, and §22 has columns for
	// exactly this pair — but nothing could write them, so the audit trail
	// INV-5 exists to leave was permanently NULL (amendment A21).
	//
	// They belong on the wire as well as in the database: "requested as main,
	// built refs/heads/main at 3bf1261" is the answer to the only question
	// anyone asks about a surprising build.
	RefNormalized string `json:"ref_normalized,omitempty"`
	SHA           string `json:"sha,omitempty"`

	// Outputs are a workflow job's outputs:, evaluated as it ended, on its
	// terminal update only (A52). One that held a value the redactor knows is
	// dropped and named in the run's log, as GitHub drops an output carrying
	// a secret.
	Outputs map[string]string `json:"outputs,omitempty"`

	// Versions are the tools the job has and which version of each, on the
	// update to running of a job on a native runner (2.13, A127). They explain
	// a build and decide nothing. Sent only to a control plane that said 2.13.
	Versions []ToolVersion `json:"versions,omitempty"`

	// Tools are what came of each tool a setup asked for, in the order it was
	// asked, on its terminal update only (2.14, A124). Sent only to a control
	// plane that says 2.14.
	Tools []ToolResult `json:"tools,omitempty"`

	// Installs are the tools a job's commit needs and its machine lacks, with
	// what came of each before the first step: installed, or why not (2.15,
	// A128). On the update to running of a job on a native runner, and again on
	// its terminal one. Absent for a job that lacks nothing latem is sure of.
	// They explain a build and decide nothing. Sent only to a control plane
	// that said 2.15.
	Installs []JobInstall `json:"installs,omitempty"`

	// ReleaseUsed is whether the run used up a release, and Began whether its
	// first step was let through (2.17, A132). Both are on a run's terminal
	// update, false written out, and were on this machine's disk before what
	// they are about could happen: a false Began proves that nothing of the
	// job ran, a true one only that something may have. Absent is not known,
	// for a run that an agent from before 2.17 had. Sent only to a control
	// plane that says 2.17.
	ReleaseUsed *bool `json:"release_used,omitempty"`
	Began       *bool `json:"began,omitempty"`

	// Usage is the CPU and memory the job used, on its terminal update (2.18,
	// A134). Absent when no step ran, when the machine cannot tell, and on an
	// update made again after a restart. It explains a build and decides
	// nothing. Sent only to a control plane that said 2.18.
	Usage *ResourceUsage `json:"usage,omitempty"`
}

// UsageMethod is what a job's CPU and memory were read from.
type UsageMethod string

const (
	// UsageContainer is the job's own containers: all of the job, and nothing
	// else.
	UsageContainer UsageMethod = "container"
	// UsageProcesses is the processes the job's steps started and, on a Mac,
	// the simulators that booted while it ran. What a service that was already
	// running did for the job is not in it.
	UsageProcesses UsageMethod = "processes"
)

// ResourceUsage is the CPU and memory one job used, from its first step to its
// last (A134). Numbers only: no process, command or path is named.
//
// A field that is absent was not measured, and is never to be read as none.
type ResourceUsage struct {
	Method UsageMethod `json:"method"`
	// MeasuredMs is the time the numbers cover, and Samples how many times the
	// job was looked at in it.
	MeasuredMs int64 `json:"measured_ms"`
	Samples    int   `json:"samples"`

	// CPUMs is the CPU time used, of all cores together: over MeasuredMs, the
	// average number of cores.
	CPUMs int64 `json:"cpu_ms,omitempty"`
	// CPUP95 is how many cores the job kept busy in its busiest seconds: it was
	// at or below this for 95% of the time.
	CPUP95 float64 `json:"cpu_p95,omitempty"`
	// CPUWaitMs is for how much of the time at least one of the job's processes
	// had work and no CPU to do it on. Zero is a job that never waited.
	CPUWaitMs *int64 `json:"cpu_wait_ms,omitempty"`
	// CPUs is how many cores it could have used: its container's limit, or all
	// that Docker or the machine has.
	CPUs float64 `json:"cpus,omitempty"`

	// MemoryPeakBytes and MemoryP95Bytes are what the job held, without the
	// files the system keeps cached for it, which it can have back.
	MemoryPeakBytes int64 `json:"memory_peak_bytes,omitempty"`
	MemoryP95Bytes  int64 `json:"memory_p95_bytes,omitempty"`
	// MemoryTotalBytes is how much it could have held, as CPUs is.
	MemoryTotalBytes int64 `json:"memory_total_bytes,omitempty"`

	// Others is the most other jobs this agent ran steps for at one moment
	// meanwhile, and SharedMs for how long there was at least one. Whatever
	// else the machine was doing is not known here.
	Others   int   `json:"others"`
	SharedMs int64 `json:"shared_ms"`

	// Simulators is how many simulators are in the numbers, and
	// SimulatorsLeftOut how many are not, because they were running before the
	// job was: if it used one of those, it used more than this says.
	Simulators        int `json:"simulators,omitempty"`
	SimulatorsLeftOut int `json:"simulators_left_out,omitempty"`
}

// InstallReason is why a tool that a job needs was not installed for it.
type InstallReason string

const (
	// InstallPullRequest: the job is a pull request's, or runs for one of its
	// events. Nothing changes that, `latem approve` included.
	InstallPullRequest InstallReason = "pull_request"
	// InstallRef: the job's ref is no branch or tag that the repository's
	// allowed_refs names. `latem approve` let the commit build, and no more.
	InstallRef InstallReason = "ref"
	// InstallLocal: a `latem try` or a changes run, whose commit nobody pushed.
	InstallLocal InstallReason = "local"
	// InstallOff: the machine's install_tools is off.
	InstallOff InstallReason = "off"
	// InstallPerson: installing it is a person's to do, or to finish.
	InstallPerson InstallReason = "person"
	// InstallLimit: the machine has started as many installs in 24 hours as
	// it does unasked.
	InstallLimit InstallReason = "limit"
	// InstallDisk: the machine has less free than its runner asks for.
	InstallDisk InstallReason = "disk"
	// InstallBusy: another install on the machine did not end in time.
	InstallBusy InstallReason = "busy"
	// InstallFailedBefore: it failed for an earlier job in the last 24 hours.
	InstallFailedBefore InstallReason = "failed_before"
	// InstallFailed: it was tried for this job and failed.
	InstallFailed InstallReason = "failed"
	// InstallCancelled: the job was cancelled first.
	InstallCancelled InstallReason = "cancelled"
)

// JobInstall is one tool that a job needs and that a step would not find, or
// not in the version its commit asks for. It names a tool of latem's own list
// and says nothing in the installer's words: those are in the run's log.
type JobInstall struct {
	// Name is the tool as `latem setup apply` takes it: go, jdk-17, node-22.
	Name string `json:"name"`
	// Result is one of [ToolInstalled], [ToolPresent] (another job had just
	// installed it), [ToolYours], [ToolFailed] and [ToolNotTried].
	Result ToolOutcome `json:"result"`
	// Version is what a step finds now, when it is there and says so.
	Version string `json:"version,omitempty"`
	// Reason is set unless Result is installed or present. A reader that does
	// not know one treats it as "not installed".
	Reason InstallReason `json:"reason,omitempty"`
	// Other: the machine has the tool, in another version than the commit asks
	// for, so the job has one to run with either way.
	Other bool `json:"other,omitempty"`
	// StartedAt and FinishedAt are the install's own time, when there was one.
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
}

// Where a job's version of a tool is from.
const (
	// FromMachine is the machine's own.
	FromMachine = "machine"
	// FromLatem is a copy latem keeps, because the commit asks for it.
	FromLatem = "latem"
	// FromConfig is a copy latem keeps, because config.toml names it for the
	// repository.
	FromConfig = "config"
	// FromAction is whatever a setup action of the job puts there.
	FromAction = "action"
)

// ToolVersion is one tool of a job: the version it has, whose that is, and
// what the repository asked for. Numbers, names of latem's own list and names
// of its version files, and never a path or a file's text.
type ToolVersion struct {
	// Tool is its name as `latem setup --tools` takes it, without a version.
	Tool string `json:"tool"`
	// Used is the version, "" when the tool did not say or is not there.
	Used string `json:"used,omitempty"`
	From string `json:"from"`
	// File is the file that asks and Asked what it asks for: "1.3.3", "22",
	// ">=22.18 <23". Asked is "" where the file names no version latem reads.
	Asked string `json:"asked,omitempty"`
	File  string `json:"file,omitempty"`
	// Differs: Used is not what was asked for, and Install is the name that
	// `latem setup apply` takes to change that, where there is one.
	Differs bool   `json:"differs,omitempty"`
	Install string `json:"install,omitempty"`
	// OtherFile is a second file that asks for something else, OtherAsked.
	OtherFile  string `json:"other_file,omitempty"`
	OtherAsked string `json:"other_asked,omitempty"`
}

// Ack is a transport's reply to an inbound [Command].
//
// Draft 02 made Command a one-way vocabulary, so every transport had to invent
// its own way of saying "accepted, run id r_123" or "refused, that run already
// finished". The local broker did; the WebSocket broker would have invented a
// different one, and the two would have disagreed about a case neither author
// had thought about (amendment A18).
//
// This is a reply, not a command: it carries no verb and cannot cause work.
type Ack struct {
	OK    bool   `json:"ok"`
	RunID string `json:"run_id,omitempty"`
	// Code is set when OK is false, and is one of the §21 codes.
	Code ErrorCode `json:"code,omitempty"`
	// Error is human-facing, already redacted.
	Error string `json:"error,omitempty"`

	// IDToken and ExpiresAt answer an [IDTokenRequest] the agent sent (2.11,
	// A121): the signed token, one printable word, and when it stops being
	// valid. Both or neither, and only when OK is true; a refusal carries an
	// E_ID_TOKEN_* code instead. The agent holds the token in memory only,
	// registers it with the job's redactor and hands it to the job that
	// asked. It never reaches a log, a file or a durable row.
	IDToken   string     `json:"id_token,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Validate checks that an ack's fields agree: a token and its expiry come
// together, only on an acceptance, and the token is one printable word of at
// most [MaxIDTokenBytes].
func (a Ack) Validate() error {
	if a.IDToken == "" && a.ExpiresAt == nil {
		return nil
	}
	switch {
	case !a.OK:
		return fmt.Errorf("protocol: an ack that refuses carries an id_token or expires_at")
	case a.IDToken == "":
		return fmt.Errorf("protocol: an ack carries expires_at and no id_token")
	case a.ExpiresAt == nil:
		return fmt.Errorf("protocol: an ack carries an id_token and no expires_at")
	case !validIDToken(a.IDToken):
		return fmt.Errorf("protocol: an ack's id_token is not one printable word of at most %d bytes",
			MaxIDTokenBytes)
	}
	return nil
}

// UnmarshalJSON decodes strictly, as [Command.UnmarshalJSON] does: an unknown
// field fails, and so does an ack whose fields disagree (see [Ack.Validate]).
// An ack is a reply rather than a verb, but it is still read from outside the
// trust boundary, and since 2.11 one of them carries a credential.
func (a *Ack) UnmarshalJSON(b []byte) error {
	type wire Ack

	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()

	var w wire
	if err := dec.Decode(&w); err != nil {
		return fmt.Errorf("protocol: decoding ack: %w", err)
	}
	ack := Ack(w)
	if err := ack.Validate(); err != nil {
		return err
	}
	*a = ack
	return nil
}

// ArtifactRef describes an artifact without carrying it.
//
// Content never crosses the boundary (RUNNER_SPEC §17). An .ipa is 50–300 MB
// and belongs on the machine that signed it, or in TestFlight — not relayed
// through a control plane that has no business holding it.
type ArtifactRef struct {
	Path      string     `json:"path"`
	SizeBytes int64      `json:"size_bytes"`
	SHA256    string     `json:"sha256"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Stream identifies where a log line came from.
type Stream string

const (
	// StreamStdout and StreamStderr are a step's own output.
	StreamStdout Stream = "stdout"
	StreamStderr Stream = "stderr"
	// StreamAgent is the agent narrating: step boundaries, teardown, and the
	// markers recording that log frames were dropped while disconnected.
	StreamAgent Stream = "agent"
)

// LogFrame is the unit of log transport.
//
// Seq is per-run and monotonic from 1. It is assigned at the point of
// emission, after redaction (§16) and before fan-out, which gives two
// properties worth stating plainly:
//
// A LogFrame that exists has already been redacted. Constructing one is the
// last step of the pipeline, not the first, so there is no path by which a
// new sink receives unredacted output (INV-4).
//
// Seq makes resumption non-duplicating. State transitions are idempotent by
// (run id, state); log lines are idempotent by nothing, so a reconnect that
// re-sent a buffer would duplicate exactly the output covering the outage.
// The server keeps the first frame it sees for a given (RunID, Seq) and
// discards later ones (§7.2).
type LogFrame struct {
	RunID  string    `json:"run_id"`
	Seq    uint64    `json:"seq"`
	Stream Stream    `json:"stream"`
	At     time.Time `json:"at"`
	Line   string    `json:"line"`
}
