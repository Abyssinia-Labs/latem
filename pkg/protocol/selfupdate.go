package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"time"
)

// SelfUpdateFrameKind is the envelope kind of a [SelfUpdateAsk] (2.19, A136).
const SelfUpdateFrameKind = "self_update"

// SelfUpdateAction is what a [SelfUpdateRequest] asks for. The set is closed.
type SelfUpdateAction string

const (
	// SelfUpdateOn and SelfUpdateOff write [agent] auto_update.
	SelfUpdateOn  SelfUpdateAction = "on"
	SelfUpdateOff SelfUpdateAction = "off"
	// SelfUpdateNow has the agent look for a release now, and install it as its
	// daily check would.
	SelfUpdateNow SelfUpdateAction = "now"
	// SelfUpdateStop ends an update that has not installed anything yet.
	SelfUpdateStop SelfUpdateAction = "stop"
)

func (a SelfUpdateAction) valid() bool {
	switch a {
	case SelfUpdateOn, SelfUpdateOff, SelfUpdateNow, SelfUpdateStop:
		return true
	}
	return false
}

// SelfUpdateRequest is the one thing a control plane may say about the agent's
// own binary (A136): on, off, now or stop.
//
// It has no field for a version, an address, a key, a file or a time. Which
// release there is the agent reads from the feed compiled into it, and it
// installs one only if it is newer and signed with the key compiled into it
// (RUNNER_SPEC §20). A machine whose config says [agent] web_updates = false
// refuses every one.
type SelfUpdateRequest struct {
	// ID is for the agent's log and the ack, and is held to [ValidateID].
	ID     string           `json:"id"`
	Action SelfUpdateAction `json:"action"`
	// Origin is display only, as a run's is.
	Origin Origin `json:"origin"`
}

func (r SelfUpdateRequest) validate() error {
	if err := ValidateID(r.ID); err != nil {
		return fmt.Errorf("protocol: self_update id: %w", err)
	}
	if !r.Action.valid() {
		return fmt.Errorf("protocol: self_update %s: unknown action %q", r.ID, r.Action)
	}
	return nil
}

// NewSelfUpdateCommand builds a self_update command.
func NewSelfUpdateCommand(r SelfUpdateRequest) Command {
	return Command{Kind: CommandSelfUpdate, SelfUpdate: &r}
}

// SelfUpdateAsk is the agent asking whether it may install a release it found
// by itself (2.19, A136). The answer is an [Ack]: ok is go ahead, and
// [ErrUpdateHeld] is not yet, because another machine of the same owner goes
// first. An answer can only put an update off. It cannot name another release.
//
// An update a person asked for is not asked about.
type SelfUpdateAsk struct {
	Version string `json:"version"` // "v0.22.0"
}

// releaseVersionPattern is a release's tag: what [SelfUpdateAsk.Version] and
// [SelfUpdateStatus.To] may be.
var releaseVersionPattern = regexp.MustCompile(`^v[0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5}$`)

// Validate checks the version's shape.
func (a SelfUpdateAsk) Validate() error {
	if !releaseVersionPattern.MatchString(a.Version) {
		return fmt.Errorf("protocol: self_update version %q is not a release's", a.Version)
	}
	return nil
}

// UnmarshalJSON decodes strictly, as [IDTokenRequest.UnmarshalJSON] does.
func (a *SelfUpdateAsk) UnmarshalJSON(b []byte) error {
	type wire SelfUpdateAsk
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var w wire
	if err := dec.Decode(&w); err != nil {
		return fmt.Errorf("protocol: decoding self_update ask: %w", err)
	}
	ask := SelfUpdateAsk(w)
	if err := ask.Validate(); err != nil {
		return err
	}
	*a = ask
	return nil
}

// SupportsSelfUpdate reports whether a control plane that said version v in its
// hello takes what 2.19 added.
func SupportsSelfUpdate(v string) bool { return versionAtLeast(v, 2, 19) }

// SelfUpdateState is where an update stands.
type SelfUpdateState string

const (
	// SelfUpdateDownloading: the release is being fetched and checked. The
	// machine still takes jobs.
	SelfUpdateDownloading SelfUpdateState = "downloading"
	// SelfUpdateWaiting: it takes no jobs, and waits for Runs to finish.
	SelfUpdateWaiting SelfUpdateState = "waiting"
	// SelfUpdateInstalling: the binary is being replaced. The next heartbeat
	// is the new one's.
	SelfUpdateInstalling SelfUpdateState = "installing"
	// SelfUpdateHeld: the control plane said that another machine goes first.
	SelfUpdateHeld SelfUpdateState = "held"
	// SelfUpdateLate: a run took longer than an update waits for.
	SelfUpdateLate SelfUpdateState = "late"
	// SelfUpdateFailed: it did not install, and Why says at what.
	SelfUpdateFailed SelfUpdateState = "failed"
	// SelfUpdateRefused: the release is not signed with the key this build
	// trusts.
	SelfUpdateRefused SelfUpdateState = "refused"
)

// SelfUpdateWhy is what an update failed at. A word of this list and never the
// error's own text, which can name a path of the machine: that is in its log.
type SelfUpdateWhy string

const (
	SelfUpdateWhyFeed     SelfUpdateWhy = "feed"     // the feed gave no answer
	SelfUpdateWhyDownload SelfUpdateWhy = "download" // the download, or what was in it
	SelfUpdateWhyInstall  SelfUpdateWhy = "install"  // replacing the binary
	SelfUpdateWhyRestart  SelfUpdateWhy = "restart"  // installed, and still the old process
	SelfUpdateWhyConfig   SelfUpdateWhy = "config"   // config.toml does not load
)

// SelfUpdateInstaller is who replaces this agent's binary.
type SelfUpdateInstaller string

const (
	SelfUpdateByLatem    SelfUpdateInstaller = "latem"
	SelfUpdateByHomebrew SelfUpdateInstaller = "homebrew"
	// SelfUpdateByHand is a build that cannot update itself: it trusts no
	// release key, or has no version to compare.
	SelfUpdateByHand SelfUpdateInstaller = "hand"
)

// SelfUpdateStatus is what a heartbeat says of updates (2.19, A136).
type SelfUpdateStatus struct {
	// Automatic is [agent] auto_update, as config.toml has it now.
	Automatic bool `json:"automatic"`
	// Web is whether a self_update would be obeyed: [agent] web_updates.
	Web       bool                `json:"web"`
	Installer SelfUpdateInstaller `json:"installer"`

	// State is where the last update stands, absent when there is nothing to
	// say. To is the release it is about, and Since when State began.
	State SelfUpdateState `json:"state,omitempty"`
	To    string          `json:"to,omitempty"`
	Since time.Time       `json:"since,omitzero"`
	// Runs is how many runs it waits for, while waiting.
	Runs int `json:"runs,omitempty"`
	// Why is there for failed alone.
	Why SelfUpdateWhy `json:"why,omitempty"`
	// CheckedAt is when the feed last answered.
	CheckedAt time.Time `json:"checked_at,omitzero"`
}
