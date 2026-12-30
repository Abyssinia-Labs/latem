package release

import "fmt"

// JobFacts are what of a job can put it out of reach of every release, because
// its owner would sign less than it goes by. A run asks as it learns them, and
// `latem workflows check` of the job as a checkout has it.
type JobFacts struct {
	Matrix         bool // it is one leg of a matrix
	PullRequest    bool // it builds a pull request
	Called         bool // it is declared in a workflow that the triggered one calls
	ReadsArtifacts bool // it downloads what another job uploaded
	// OutputsOf is a job that it comes after and that hands it outputs.
	OutputsOf string
}

// NoRelease is why no release covers such a job, or "" when one can.
func (f JobFacts) NoRelease() string {
	switch {
	case f.Matrix:
		return "it is one of a matrix"
	case f.PullRequest:
		return "it builds a pull request"
	case f.ReadsArtifacts:
		return "it downloads another job's files"
	case f.Called:
		return "it is a job of a workflow that this one calls"
	case f.OutputsOf != "":
		return fmt.Sprintf("job %q hands it outputs", f.OutputsOf)
	}
	return ""
}
