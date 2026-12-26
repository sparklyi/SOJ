package problem

const (
	AuthoringStepCreate    = "create"
	AuthoringStepStatement = "statement"
	AuthoringStepTestcase  = "testcase"
	AuthoringStepReview    = "review"

	AuthoringStepStatusDone = "done"
	AuthoringStepStatusTodo = "todo"
)

type ProblemAuthoringFlow struct {
	CurrentStep string                 `json:"current_step"`
	Remaining   int                    `json:"remaining"`
	Steps       []ProblemAuthoringStep `json:"steps"`
}

type ProblemAuthoringStep struct {
	Key    string `json:"key"`
	Status string `json:"status"`
}

// Checks are on-demand diagnostics, so they never gate the authoring steps.
func buildProblemAuthoringFlow(status string, blockers []ProblemAuthoringBlocker) ProblemAuthoringFlow {
	pending := map[string]bool{AuthoringStepReview: status != StatusInReview && status != StatusPublished}
	for _, blocker := range blockers {
		pending[blocker.Step] = true
	}
	var flow ProblemAuthoringFlow
	for _, key := range []string{AuthoringStepCreate, AuthoringStepStatement, AuthoringStepTestcase, AuthoringStepReview} {
		step := ProblemAuthoringStep{Key: key, Status: AuthoringStepStatusDone}
		if pending[key] {
			step.Status = AuthoringStepStatusTodo
			if flow.CurrentStep == "" {
				flow.CurrentStep = key
			}
			flow.Remaining++
		}
		flow.Steps = append(flow.Steps, step)
	}
	return flow
}
