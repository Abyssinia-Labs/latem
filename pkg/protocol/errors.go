package protocol

import "errors"

// ErrorCode is a stable identifier for why a run did not succeed. The web app
// maps these to human copy, so the strings are API and renaming one is a
// breaking change (RUNNER_SPEC §21).
type ErrorCode string

const (
	// Admission failures — the run never started.
	ErrUnknownRepo   ErrorCode = "E_UNKNOWN_REPO"
	ErrInvalidRef    ErrorCode = "E_INVALID_REF"
	ErrAmbiguousRef  ErrorCode = "E_AMBIGUOUS_REF"
	ErrUnknownJob    ErrorCode = "E_UNKNOWN_JOB"
	ErrNoRunner      ErrorCode = "E_NO_RUNNER"
	ErrBadInput      ErrorCode = "E_BAD_INPUT"
	ErrMissingSecret ErrorCode = "E_MISSING_SECRET"
	// ErrRelease is a job that came with its owner's release and may not run
	// by it (A129): the signature, what was signed, or a release used before.
	// The message says which. Not retryable: another attempt is another job,
	// and only the owner releases one.
	ErrRelease ErrorCode = "E_RELEASE"

	// Registry failures — the commit is checked out but unusable.
	ErrNoRegistry  ErrorCode = "E_NO_REGISTRY"
	ErrBadRegistry ErrorCode = "E_BAD_REGISTRY"

	// Environment failures — generally worth retrying.
	ErrSource   ErrorCode = "E_SOURCE"
	ErrExecutor ErrorCode = "E_EXECUTOR"
	ErrCache    ErrorCode = "E_CACHE"
	ErrDisk     ErrorCode = "E_DISK"

	// Execution outcomes.
	ErrStep        ErrorCode = "E_STEP"
	ErrTimeout     ErrorCode = "E_TIMEOUT"
	ErrStepTimeout ErrorCode = "E_STEP_TIMEOUT"
	ErrArtifact    ErrorCode = "E_ARTIFACT"
	ErrInterrupted ErrorCode = "E_INTERRUPTED"
	// ErrOOM is a step killed by the kernel's OOM killer, which the executor
	// has evidence for — the container's State.OOMKilled or its cgroup's
	// oom_kill count — rather than an exit of 137 alone (LAT-39). Retryable:
	// the commit may be fine, and another machine may have the memory.
	ErrOOM ErrorCode = "E_OOM"

	// Expiries — nobody acted in time.
	ErrApprovalExpired ErrorCode = "E_APPROVAL_EXPIRED"
	ErrQueueExpired    ErrorCode = "E_QUEUE_EXPIRED"

	// ErrSecretBackend means a secret store is unusable, as distinct from a
	// secret nobody configured: a locked keychain, `op` not signed in, a
	// world-readable secrets.env. It is retryable because the most common
	// instance — a Mac whose keychain is locked after a reboot — is a
	// machine condition that resolves without anyone editing a commit
	// (amendment A16).
	ErrSecretBackend ErrorCode = "E_SECRET_BACKEND"

	// Refusals of a setup (2.14, A124): nothing was installed. The last two
	// clear by themselves, so only they are retryable.

	// ErrSetupOff is a machine whose [agent] install_tools is off, not
	// written, or in a config.toml that does not load.
	ErrSetupOff ErrorCode = "E_SETUP_OFF"
	// ErrSetupUnknownTool is a name that is not on this agent's list, or not
	// for this machine's system. No part of the setup runs.
	ErrSetupUnknownTool ErrorCode = "E_SETUP_UNKNOWN_TOOL"
	// ErrSetupBusy is another setup waiting or running here.
	ErrSetupBusy ErrorCode = "E_SETUP_BUSY"
	// ErrSetupLimit is a machine that has started as many installs in 24 hours
	// as it will. The message says when the next may start.
	ErrSetupLimit ErrorCode = "E_SETUP_LIMIT"
	// ErrInstall is a setup of which at least one tool failed (A124).
	ErrInstall ErrorCode = "E_INSTALL"

	// ErrAgentDown is a CLI condition, not a run outcome, and never appears in
	// [Update.ErrorCode]. `latem run --wait` exits 3 with this when no agent is
	// listening (RUNNER_SPEC §7.3). It is declared here so the CLI and any
	// tooling reading its output share one spelling.
	ErrAgentDown ErrorCode = "E_AGENT_DOWN"
)

// Answers about the agent's own updates (2.19, A136). None is a run outcome, so
// none appears in [Update.ErrorCode], and [ErrorCode.Valid] reports false for
// each. The first three refuse a self_update; the last answers a
// [SelfUpdateAsk].
const (
	// ErrUpdateOff is a machine whose config says [agent] web_updates = false.
	ErrUpdateOff ErrorCode = "E_UPDATE_OFF"
	// ErrUpdateUnavailable is an agent that cannot replace itself: Homebrew
	// installed it, or it is a build that trusts no release key.
	ErrUpdateUnavailable ErrorCode = "E_UPDATE_UNAVAILABLE"
	// ErrUpdateConfig is a config.toml the agent could not change, or that
	// does not load.
	ErrUpdateConfig ErrorCode = "E_UPDATE_CONFIG"
	// ErrUpdateHeld is a control plane saying that another machine goes first.
	ErrUpdateHeld ErrorCode = "E_UPDATE_HELD"
)

// Denials of an identity token (2.11, A121). These answer an
// [IDTokenRequest] in a refusing [Ack]'s Code; none is a run outcome, so none
// appears in [Update.ErrorCode], and [ErrorCode.Valid] reports false for each.
// The agent tells the job which one, and what to change.
//
// #nosec G101 -- error codes, not credentials: gosec reads "TOKEN" in a name as one.
const (
	// ErrIDTokenUnknownJob is a request from a job the agent does not know or
	// that has ended. The agent decides it, and answers the job 401.
	ErrIDTokenUnknownJob ErrorCode = "E_ID_TOKEN_UNKNOWN_JOB"
	// ErrIDTokenUnsupported is a job that cannot ask: not a control-plane
	// workflow job, or not on the native executor.
	ErrIDTokenUnsupported ErrorCode = "E_ID_TOKEN_UNSUPPORTED"
	// ErrIDTokenAudience is an audience that is missing, malformed, or not in
	// the repository's allowlist for the job's environment.
	ErrIDTokenAudience ErrorCode = "E_ID_TOKEN_AUDIENCE"
	// ErrIDTokenDisabled is issuance switched off, or no active signing key.
	ErrIDTokenDisabled ErrorCode = "E_ID_TOKEN_DISABLED"
	// ErrIDTokenMachine is a machine token that is invalid, revoked, or not
	// this machine's.
	ErrIDTokenMachine ErrorCode = "E_ID_TOKEN_MACHINE"
	// ErrIDTokenNotRunning is a run that does not exist, is on another
	// machine, or is not running.
	ErrIDTokenNotRunning ErrorCode = "E_ID_TOKEN_NOT_RUNNING"
	// ErrIDTokenNotWorkflow is a run that is not a workflow job of its
	// workflow run's current attempt.
	ErrIDTokenNotWorkflow ErrorCode = "E_ID_TOKEN_NOT_WORKFLOW"
	// ErrIDTokenTenant is an installation that is missing or not the run's
	// tenant's.
	ErrIDTokenTenant ErrorCode = "E_ID_TOKEN_TENANT"
	// ErrIDTokenPermission is a job without `id-token: write`.
	ErrIDTokenPermission ErrorCode = "E_ID_TOKEN_PERMISSION"
	// ErrIDTokenFork is a job of a pull request, a fork's or the repository's
	// own, or at a ref that is neither a branch nor a tag. The name is older
	// than the rule.
	ErrIDTokenFork ErrorCode = "E_ID_TOKEN_FORK"
	// ErrIDTokenEnvironment is a job whose environment's rules no longer
	// allow its ref, or that lacks an approval its environment requires.
	ErrIDTokenEnvironment ErrorCode = "E_ID_TOKEN_ENVIRONMENT"
	// ErrIDTokenLimit is a job that has already been issued as many tokens
	// as one job may have.
	ErrIDTokenLimit ErrorCode = "E_ID_TOKEN_LIMIT"
)

// idTokenDenials is the set of codes above.
var idTokenDenials = map[ErrorCode]bool{
	ErrIDTokenUnknownJob:  true,
	ErrIDTokenUnsupported: true,
	ErrIDTokenAudience:    true,
	ErrIDTokenDisabled:    true,
	ErrIDTokenMachine:     true,
	ErrIDTokenNotRunning:  true,
	ErrIDTokenNotWorkflow: true,
	ErrIDTokenTenant:      true,
	ErrIDTokenPermission:  true,
	ErrIDTokenFork:        true,
	ErrIDTokenEnvironment: true,
	ErrIDTokenLimit:       true,
}

// IDTokenDenial reports whether c is one of the codes that refuse an identity
// token (A121).
func (c ErrorCode) IDTokenDenial() bool { return idTokenDenials[c] }

// ErrNoAgent is the sentinel behind [ErrAgentDown], for errors.Is.
//
// The code names the condition for a human; this names it for a program. Both
// the local broker's client and the CLI need to recognise "nothing is
// listening" and each had defined its own value, which is two spellings of one
// condition waiting to disagree (amendment A20).
//
// The exit code stays in the CLI rather than here: §7.3 fixes it at 3, but an
// exit status is a property of a process, and this package is the wire.
var ErrNoAgent = errors.New("latem: no agent is listening on the local socket")

// errorInfo is the single source for the §21 table. Deriving both the terminal
// state and the retry hint from one map is deliberate: two independent switch
// statements over twenty codes drift, and the drift is invisible until a
// control plane offers a retry button for something that cannot succeed.
type errorInfo struct {
	state     RunState
	retryable bool
}

var errorTable = map[ErrorCode]errorInfo{
	ErrUnknownRepo:     {StateRejected, false},
	ErrInvalidRef:      {StateRejected, false},
	ErrAmbiguousRef:    {StateRejected, false},
	ErrUnknownJob:      {StateRejected, false},
	ErrNoRunner:        {StateRejected, false},
	ErrBadInput:        {StateRejected, false},
	ErrMissingSecret:   {StateRejected, false},
	ErrRelease:         {StateRejected, false},
	ErrApprovalExpired: {StateRejected, false},
	ErrQueueExpired:    {StateRejected, false},

	ErrSetupOff:         {StateRejected, false},
	ErrSetupUnknownTool: {StateRejected, false},
	ErrSetupBusy:        {StateRejected, true},
	ErrSetupLimit:       {StateRejected, true},

	ErrNoRegistry:  {StateFailed, false},
	ErrBadRegistry: {StateFailed, false},
	ErrStep:        {StateFailed, false},
	ErrArtifact:    {StateFailed, false},

	ErrSource:        {StateFailed, true},
	ErrExecutor:      {StateFailed, true},
	ErrCache:         {StateFailed, true},
	ErrDisk:          {StateFailed, true},
	ErrSecretBackend: {StateFailed, true},
	ErrOOM:           {StateFailed, true},
	ErrInstall:       {StateFailed, true},

	ErrTimeout:     {StateTimedOut, false},
	ErrStepTimeout: {StateTimedOut, false},

	ErrInterrupted: {StateInterrupted, true},
}

// Retryable reports whether a control plane may offer this as a one-click
// retry. Non-retryable codes need a human or a commit, and offering a retry
// for one is a worse experience than not offering it at all.
//
// [ErrAgentDown] is not a run outcome and reports false.
func (c ErrorCode) Retryable() bool { return errorTable[c].retryable }

// TerminalState returns the state a run reaches when it fails with this code.
// The zero RunState is returned for codes that are not run outcomes.
func (c ErrorCode) TerminalState() RunState { return errorTable[c].state }

// Valid reports whether c is a known run-outcome code.
func (c ErrorCode) Valid() bool {
	_, ok := errorTable[c]
	return ok
}

func (c ErrorCode) String() string { return string(c) }
