package protocol

import "fmt"

// MaxReleaseIntentBytes bounds [Release.Intent]. It is what the control plane
// itself allows an intent: a large one lists every check behind the commit.
const MaxReleaseIntentBytes = 64 << 10

// MaxReleaseAssertionBytes bounds the three parts of a [ReleaseAssertion]
// together, as they are encoded. A passkey's are under one kilobyte.
const MaxReleaseAssertionBytes = 8 << 10

// Release is the owner's own signature over one job, carried beside the job it
// releases (A129, 2.16).
//
// It grants nothing by arriving. The machine verifies it against a public key
// that a person pinned at its terminal, compares what was signed with the job
// it is about to run, and uses it once. A control plane can carry one and
// cannot make one, which is why this field is not the approval INV-5 says a
// broker cannot grant. It is looked at only for a ref in the repository's
// release_refs, and all it can do there is let a job start that the pinned
// commit defines.
type Release struct {
	// Intent is the text that was signed, byte for byte.
	Intent    string           `json:"intent"`
	Assertion ReleaseAssertion `json:"assertion"`
}

// ReleaseAssertion is what a passkey answered, each part base64url without
// padding, as WebAuthn's JSON has them.
type ReleaseAssertion struct {
	AuthenticatorData string `json:"authenticator_data"`
	ClientData        string `json:"client_data"`
	Signature         string `json:"signature"`
}

// validate checks the sizes, before anything in it is decoded or parsed. What
// it says is the machine's to verify, and a release that fails there ends its
// run as [ErrRelease], with a reason for the owner to read; one too large to
// hold never becomes a run.
func (r Release) validate() error {
	if r.Intent == "" {
		return fmt.Errorf("protocol: run release has no intent")
	}
	if len(r.Intent) > MaxReleaseIntentBytes {
		return fmt.Errorf("protocol: run release intent is %d bytes, limit %d", len(r.Intent), MaxReleaseIntentBytes)
	}
	a := r.Assertion
	if a.AuthenticatorData == "" || a.ClientData == "" || a.Signature == "" {
		return fmt.Errorf("protocol: run release has no whole assertion")
	}
	if n := len(a.AuthenticatorData) + len(a.ClientData) + len(a.Signature); n > MaxReleaseAssertionBytes {
		return fmt.Errorf("protocol: run release assertion is %d bytes, limit %d", n, MaxReleaseAssertionBytes)
	}
	return nil
}
