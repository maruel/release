package main

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// releaseStartWorkflow is the product workflow that [repository.start]
// dispatches on the default branch.
const releaseStartWorkflow = "release-start.yml"

// sharedWorkflowPaths are the uses: targets, without the @ref suffix, that
// name the shared release workflow: by repository from a product, and by
// local path from this repository.
var sharedWorkflowPaths = []string{"./.github/workflows/release.yml", "maruel/release/.github/workflows/release.yml"}

// releaseWorkflow is the part of a product's release-start.yml that
// [repository.start] and [repository.preview] read. A copied workflow runs the
// tool in its own steps and so has no shared-workflow job.
type releaseWorkflow struct {
	On   workflowTriggers       `yaml:"on"`
	Jobs map[string]workflowJob `yaml:"jobs"`
}

// requireCI returns the push CI workflow that the first job, by name, calling
// the shared release workflow passes as require-ci. It returns "" when no job
// calls the shared workflow or passes it.
func (w *releaseWorkflow) requireCI() string {
	for _, name := range slices.Sorted(maps.Keys(w.Jobs)) {
		uses, _, _ := strings.Cut(w.Jobs[name].Uses, "@")
		if slices.ContainsFunc(sharedWorkflowPaths, func(p string) bool { return strings.EqualFold(p, uses) }) {
			return w.Jobs[name].With.RequireCI
		}
	}
	return ""
}

// checkInputs fails, naming each missing input, when the workflow_dispatch
// trigger does not declare every input in inputs: GitHub would reject the
// dispatch. branch names the default branch the workflow was read from.
func (w *releaseWorkflow) checkInputs(branch string, inputs map[string]string) error {
	var missing []string
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		if _, ok := w.On.WorkflowDispatch.Inputs[name]; !ok {
			missing = append(missing, strconv.Quote(name))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	noun := "input"
	pronoun := "it"
	if len(missing) > 1 {
		noun = "inputs"
		pronoun = "them"
	}
	return fmt.Errorf(".github/workflows/%s on %s must declare the workflow_dispatch %s %s; add %s as shown in https://github.com/maruel/release#adopt-the-release-workflow", releaseStartWorkflow, branch, noun, strings.Join(missing, ", "), pronoun)
}

type workflowTriggers struct {
	WorkflowDispatch dispatchTrigger `yaml:"workflow_dispatch"`
}

type dispatchTrigger struct {
	Inputs map[string]struct{} `yaml:"inputs"`
}

type workflowJob struct {
	Uses string               `yaml:"uses"`
	With sharedWorkflowInputs `yaml:"with"`
}

type sharedWorkflowInputs struct {
	RequireCI string `yaml:"require-ci"`
}
