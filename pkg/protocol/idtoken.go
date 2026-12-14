package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// IDTokenFrameKind is the envelope kind of an [IDTokenRequest] (2.11, A121).
//
// The envelope itself is the remote transport's, and this package has no type
// for it (see internal/broker/remote's frame); the kind is named here because
// it is part of the contract a control plane implements, as the request and
// the [Ack] fields that answer it are.
const IDTokenFrameKind = "id_token"

// IDTokenMajor and IDTokenMinor are the first protocol version that carries
// the id_token frame and the [Ack] fields that answer it (A121).
const (
	IDTokenMajor = 2
	IDTokenMinor = 11
)

// MaxAudienceLength bounds [IDTokenRequest.Audience], in bytes. An audience is
// printable ASCII, so bytes and characters are the same count.
const MaxAudienceLength = 256

// MaxIDTokenBytes bounds [Ack.IDToken]. An RS256 token is a header, the
// claims and a 256-byte signature, base64url-encoded: about 1.5 KB with the
// claims the issuer signs. The bound is well above that and well below a
// frame (MaxFrameBytes in the remote transport).
const MaxIDTokenBytes = 8192

// IDTokenRequest asks the control plane for an identity token for a job the
// agent is running (2.11, A121). It is agent-to-server: the agent sends it on
// a job's behalf, and the control plane answers it with an [Ack] that carries
// the token or a denial code.
//
// The job chooses the audience and nothing else. Every claim in the token is
// the control plane's own record of the run; RunID names that record, and
// the control plane checks that the run is this machine's and still running
// before it signs anything.
//
// This is not a command. The server still sends only hello, command and ack,
// and the inbound command set is unchanged (INV-2): an ack that carries a
// token answers a request the agent itself made.
type IDTokenRequest struct {
	// RunID is the run the token is for: a workflow job this agent is
	// running. Held to [ValidateID]'s class.
	RunID string `json:"run_id"`
	// Audience is the one verifier the token is for, the `aud` claim. It is
	// required: there is no default audience.
	Audience string `json:"audience"`
}

// Validate checks an id_token request's shape. Whether the run may have a
// token, and whether the audience is allowed, are the control plane's to
// decide.
func (r IDTokenRequest) Validate() error {
	if err := ValidateID(r.RunID); err != nil {
		return fmt.Errorf("protocol: id_token run_id: %w", err)
	}
	return ValidateAudience(r.Audience)
}

// UnmarshalJSON decodes strictly, as [Command.UnmarshalJSON] does: an unknown
// field fails, and so does a request that does not validate.
func (r *IDTokenRequest) UnmarshalJSON(b []byte) error {
	type wire IDTokenRequest

	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()

	var w wire
	if err := dec.Decode(&w); err != nil {
		return fmt.Errorf("protocol: decoding id_token request: %w", err)
	}
	req := IDTokenRequest(w)
	if err := req.Validate(); err != nil {
		return err
	}
	*r = req
	return nil
}

// audiencePattern is printable ASCII, space included: an audience is a URL or
// a URI-like name, and printable ASCII is what every verifier compares.
var audiencePattern = regexp.MustCompile(`^[ -~]+$`)

// ValidateAudience checks an audience: present, printable ASCII, at most
// [MaxAudienceLength] characters. The allowlist the control plane matches it
// against is what decides whether a token is minted for it.
func ValidateAudience(a string) error {
	switch {
	case a == "":
		return fmt.Errorf("protocol: id_token audience is empty; a token is always for a named verifier")
	case len(a) > MaxAudienceLength:
		return fmt.Errorf("protocol: id_token audience is %d bytes, limit %d", len(a), MaxAudienceLength)
	case !audiencePattern.MatchString(a):
		return fmt.Errorf("protocol: id_token audience must be printable ASCII")
	}
	return nil
}

// validIDToken reports a token the agent will hand to a job: one printable
// word, as a job's GitHub token is, of at most [MaxIDTokenBytes].
func validIDToken(t string) bool {
	return len(t) <= MaxIDTokenBytes && tokenPattern.MatchString(t)
}

// SupportsIDToken reports whether a control plane that said version v in its
// hello takes an id_token frame (2.11 or later, A121). The agent sends the
// frame to no other: an older control plane decodes the envelope strictly and
// would refuse it, and the job would wait for an answer that never comes.
//
// v is the hello's own protocol_version. An empty or malformed version says
// nothing, and nothing is sent.
func SupportsIDToken(v string) bool {
	return versionAtLeast(v, IDTokenMajor, IDTokenMinor)
}

// versionAtLeast compares a "major.minor" protocol version numerically, so
// 2.10 is after 2.9.
func versionAtLeast(v string, major, minor int) bool {
	majText, minText, ok := strings.Cut(v, ".")
	if !ok {
		return false
	}
	m, err1 := strconv.Atoi(majText)
	n, err2 := strconv.Atoi(minText)
	if err1 != nil || err2 != nil || m < 0 || n < 0 {
		return false
	}
	return m > major || (m == major && n >= minor)
}
