package run

import (
	"context"
	"errors"

	"github.com/Abyssinia-Labs/latem/internal/idtoken"
)

// idTokenScope is the permission that lets a job ask for an identity token,
// at level write (A121).
const idTokenScope = "id-token"

// asksForIDToken reports a job whose permissions give `id-token: write`.
func (x *execution) asksForIDToken() bool {
	return x.resolved != nil && x.resolved.Job != nil && x.resolved.Job.Permissions[idTokenScope] == "write"
}

// fromControlPlane reports a workflow job that says a control plane sent it:
// not a `latem try` trial, which made its own commit, and not a job `latem
// run` asked for, which the control plane has no record of. The same test that
// decides which jobs had tokens to lose in a restart (A75). It is what the run
// row claims, and a local client chooses its origin kind; the proof is the
// remote broker's, asked by [idtoken.Server.Open].
func (x *execution) fromControlPlane() bool {
	return x.isWorkflowRun() && !x.run.IsLocal() && x.run.OriginKind != "cli"
}

// openIDTokens gives a job that may ask for an identity token its standing
// with the agent's loopback endpoint (A121): a request secret, registered
// with the job's redactor here, before any step, and the two variables
// actions read. A job that asked and may not is told why in its log and gets
// neither variable, so an action that needs one fails on its own terms
// rather than on an endpoint that would refuse it.
//
// The ticket is closed with the job's teardown: its secret answers 401 from
// then on, and the tokens it was given are dropped.
func (x *execution) openIDTokens() {
	if !x.asksForIDToken() {
		return
	}
	const none = "the job asked for id-token: write and gets no ACTIONS_ID_TOKEN_* variables: "
	switch {
	case x.run.IsLocal():
		x.note(none + "a `latem try` run has no workflow run on the control plane to vouch for it (A121)")
		return
	case !x.fromControlPlane():
		x.note(none + "only a workflow job the control plane sent may ask for an identity token (A121)")
		return
	case executorName(x.runner) != "native":
		x.note(none+"it runs on the %s executor, and only a native job reaches the agent's loopback "+
			"endpoint; run it on a native runner to deploy with an identity token (A121)", executorName(x.runner))
		return
	case x.o.idtokens == nil:
		x.note(none + "this agent has no control plane to ask (A121)")
		return
	}

	t, err := x.o.idtokens.Open(idtoken.Job{
		RunID:    x.run.ID,
		Note:     x.note,
		Register: x.red.Register,
	})
	if errors.Is(err, idtoken.ErrNotDelivered) {
		x.note(none + "the control plane did not send this run to this agent, so cannot vouch for it; " +
			"only a workflow job the control plane sent may ask for an identity token (A121)")
		return
	}
	if err != nil {
		x.note(none+"the agent's identity token endpoint could not start: %v", x.redact(err.Error()))
		return
	}
	x.idTokens = t
	x.onTeardown("identity token request secret", func(context.Context) error {
		t.Close()
		return nil
	})
	x.note("identity tokens: the job may ask for one through %s (A121)", idtoken.URLVar)
}

// idTokenEnv adds the two variables to a job's environment, when it has a
// ticket.
func (x *execution) idTokenEnv(env map[string]string) {
	if x.idTokens == nil {
		return
	}
	for k, v := range x.idTokens.Env() {
		env[k] = v
	}
}

// refusedInArtifacts is what no artifact of the job may contain (A121).
func (x *execution) refusedInArtifacts() [][]byte {
	if x.idTokens == nil {
		return nil
	}
	return x.idTokens.Forbidden()
}
