package daemon

import (
	"context"
	"io"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

// reviewOnlyTestAgent stands in for CodeRabbit: it reviews git state and
// reports itself as review-only.
type reviewOnlyTestAgent struct{ calls atomic.Int32 }

func (a *reviewOnlyTestAgent) Name() string { return "review-only-test" }

func (a *reviewOnlyTestAgent) Review(context.Context, string, string, string, io.Writer) (string, error) {
	a.calls.Add(1)
	return `{"schema_version":4,"summary":"No issues found.","verdict":"pass","findings":[]}`, nil
}

func (a *reviewOnlyTestAgent) WithReasoning(agent.ReasoningLevel) agent.Agent { return a }
func (a *reviewOnlyTestAgent) WithAgentic(bool) agent.Agent                   { return a }
func (a *reviewOnlyTestAgent) WithModel(string) agent.Agent                   { return a }
func (a *reviewOnlyTestAgent) CommandLine() string                            { return a.Name() }
func (a *reviewOnlyTestAgent) ReviewOnly() bool                               { return true }

func TestWorkerRefusesReviewOnlyAgentForTaskJob(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	a := &reviewOnlyTestAgent{}
	agent.RegisterForTest(t, a)

	job, err := tc.DB.EnqueueJob(storage.EnqueueOpts{
		RepoID: tc.Repo.ID, Agent: a.Name(), JobType: storage.JobTypeTask, Prompt: "synthetic task",
	})
	require.NoError(t, err)
	claimed, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, claimed)

	tc.Pool.processJob(testWorkerID, claimed)

	updated := tc.assertJobStatus(t, job.ID, storage.JobStatusFailed)
	assert.Contains(t, updated.Error, "only supports code reviews")
	assert.Zero(t, a.calls.Load(), "a review-only agent must not run a task job")
}

func TestWorkerRunsReviewOnlyAgentForReviewJob(t *testing.T) {
	tc := newWorkerTestContext(t, 1)
	a := &reviewOnlyTestAgent{}
	agent.RegisterForTest(t, a)

	job := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), testWorkerID, a.Name())
	tc.Pool.processJob(testWorkerID, job)

	tc.assertJobStatus(t, job.ID, storage.JobStatusDone)
	assert.Equal(t, int32(1), a.calls.Load())
}
