package run

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Abyssinia-Labs/latem/internal/release/releasetest"
	"github.com/Abyssinia-Labs/latem/pkg/protocol"
)

// everyContext is a workflow whose step reads each of the names in github, one
// by one, and what it can read of the others.
func everyContext(github []string) string {
	b := strings.TrimSuffix(jobWith("environment: production"), "steps: [{run: ./deploy.sh}]\n") +
		"steps:\n      - run: ./deploy.sh\n        env:\n" +
		"          READ_secrets__GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}\n" +
		"          READ_github__token: ${{ github.token }}\n" +
		"          READ_secrets: ${{ secrets.DEPLOY_KEY }}\n" +
		"          READ_runner: ${{ runner.name }}-${{ runner.os }}-${{ runner.arch }}\n" +
		"          READ_vars: ${{ vars.REGION }}\n"
	for _, name := range github {
		b += "          READ_github__" + name + ": ${{ toJSON(github." + name + ") }}\n"
	}
	return b
}

// contextNames are the contexts a released job's expressions have, and every
// name in github.
func contextNames(h *releaseHarness, o *Orchestrator, req protocol.RunRequest) (contexts, github []string) {
	x := &execution{o: o, req: req, runner: &o.runners[0]}
	x.run.ID = req.ID
	all := x.workflowScope().Contexts
	return slices.Sorted(maps.Keys(all)), slices.Sorted(maps.Keys(all["github"].(map[string]any)))
}

// outsideOf is the same released job as another control plane could send it:
// every field that is not compared with what was signed says something else.
// Each field of a run is in one of the two, so a new one has to be thought of.
func outsideOf(t *testing.T, req protocol.RunRequest) protocol.RunRequest {
	t.Helper()
	compared := []string{"Repo", "Job", "Ref", "Inputs", "Workflow", "SHA", "RunAttempt", "Matrix", "Release"}
	change := map[string]func(*protocol.RunRequest){
		"ID":            func(r *protocol.RunRequest) { r.ID = "another" },
		"WorkflowRunID": func(r *protocol.RunRequest) { r.WorkflowRunID = "wr-another" },
		"RunNumber":     func(r *protocol.RunRequest) { r.RunNumber += 1000 },
		"Token":         func(r *protocol.RunRequest) { r.Token = "ghs_another0123456789another0123456789" },
		"FetchToken":    func(r *protocol.RunRequest) { r.FetchToken = "ghs_fetchanother0123456789another01234" },
		"Needs": func(r *protocol.RunRequest) {
			r.Needs = map[string]protocol.NeedResult{"another": {Result: protocol.NeedSuccess}}
		},
		"Origin": func(r *protocol.RunRequest) {
			r.Origin = protocol.Origin{Kind: "manual", Actor: "another", RequestedAt: time.Unix(1, 0)}
		},
		"Event": func(r *protocol.RunRequest) {
			r.Event = &protocol.Event{Name: "push", Ref: "refs/heads/another", SHA: strings.Repeat("d", 40), Actor: "another",
				BaseRef: "another", HeadRef: "another", Payload: []byte(`{"after":"another","another":true}`)}
		},
	}
	for f := range reflect.TypeFor[protocol.RunRequest]().Fields() {
		if (change[f.Name] == nil) == !slices.Contains(compared, f.Name) {
			t.Errorf("RunRequest.%s: is it compared with what the owner signed, or said by the control plane alone? Say so here, "+
				"and in A129's table if a job can read it", f.Name)
		}
	}
	for _, f := range change {
		f(&req)
	}
	return req
}

// readBy is everything a released job's step was given, by the name that
// A129's table has for it.
func readBy(t *testing.T, github []string, change func(protocol.RunRequest) protocol.RunRequest) map[string]string {
	t.Helper()
	h := newReleaseHarness(t, "docker")
	h.cfg.Repos["app"].Vars = map[string]string{"REGION": "eu"}
	file := everyContext(github)
	req := h.deploy("run1")
	req.Release = h.passkey.Release(h.intentFor(file).Text())
	succeeded(t, h.start(h.build(), change(req), file))

	out := map[string]string{"GITHUB_EVENT_PATH": string(h.env.runSpec().Event)}
	maps.Copy(out, h.env.runSpec().Env)
	for name, v := range h.env.executed()[0].Env {
		out[strings.Replace(strings.TrimPrefix(name, "READ_"), "__", ".", 1)] = v
	}
	return out
}

// The owner is told which of the values a released job reads they did not
// sign. This is what keeps that list whole.
func TestRelease_WhatNobodySignedIsWhatTheTableSays(t *testing.T) {
	sources := releasetest.Sources(t)
	h := newReleaseHarness(t, "docker")
	contexts, github := contextNames(h, h.build(), h.deploy("run1"))
	for _, name := range contexts {
		if name != "github" && sources[name] == "" {
			t.Errorf("a released job can read the context %s, which A129's table does not have", name)
		}
	}

	first := readBy(t, github, func(r protocol.RunRequest) protocol.RunRequest { return r })
	other := readBy(t, github, func(r protocol.RunRequest) protocol.RunRequest { return outsideOf(t, r) })
	// These are empty, as the table's notes say, and stay so.
	empty := []string{"github.actor", "github.triggering_actor", "github.base_ref", "github.head_ref"}
	for _, name := range slices.Sorted(maps.Keys(first)) {
		who, differs := sources[name], first[name] != other[name]
		switch {
		case slices.Contains(empty, name):
			if first[name] != `""` || other[name] != `""` {
				t.Errorf("%s is %s and %s, and the page says it is empty", name, first[name], other[name])
			}
		case who == "":
			t.Errorf("a released job reads %s, which A129's table does not have: who says it?", name)
		case differs && who != releasetest.Outside:
			t.Errorf("another control plane changed %s from %q to %q, and A129's table has it as %q", name, first[name], other[name], who)
		case !differs && who == releasetest.Outside:
			t.Errorf("%s is %q whoever sends the job, and A129's table has it as from outside", name, first[name])
		}
	}
	for _, name := range slices.Sorted(maps.Keys(other)) {
		if _, ok := first[name]; !ok {
			t.Errorf("%s is there only when another control plane sends the job", name)
		}
	}
	// The rest of this machine's own come from its executor, and a context that
	// has nothing for this job, such as needs, is no variable.
	for name, who := range sources {
		variable := strings.ToUpper(name) == name || strings.Contains(name, ".")
		if _, read := first[name]; variable && !read && who != releasetest.Machine {
			t.Errorf("A129's table has %s, which no released job reads", name)
		}
	}
	if !json.Valid([]byte(first["github.event"])) || !strings.Contains(first["github.event"], fixRef) {
		t.Errorf("github.event is %s", first["github.event"])
	}
}
