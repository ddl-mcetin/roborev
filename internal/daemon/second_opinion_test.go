package daemon

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

const secondOpinionReview = `{"schema_version":4,"summary":"One issue.","verdict":"fail","findings":[{"severity":"medium","kind":"defect","confidence":0.8,"problem":"Synthetic problem.","fix":"Synthetic fix.","file":"a.go","start_line":1,"end_line":1}]}`

// finishedSecondOpinionSource enqueues a commit review and completes it with a
// structured result.
func finishedSecondOpinionSource(t *testing.T, db *storage.DB, repoID int64, sha string) *storage.ReviewJob {
	t.Helper()
	commit, err := db.GetOrCreateCommit(repoID, sha, "Author", "Subject", time.Now())
	require.NoError(t, err)
	job, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repoID, CommitID: commit.ID, GitRef: sha, Agent: "test"})
	require.NoError(t, err)
	claimed, err := db.ClaimJob("worker-1")
	require.NoError(t, err)
	require.Equal(t, job.ID, claimed.ID)
	require.NoError(t, db.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{
		Output: "One issue.", Verdict: storage.VerdictFail,
		StructuredOutput: jsontext.Value(secondOpinionReview),
	}))
	return job
}

func postSecondOpinion(t *testing.T, server *Server, jobID int64, agentName string) *httptest.ResponseRecorder {
	t.Helper()
	req := testutil.MakeJSONRequest(t, http.MethodPost, "/api/job/rerun", RerunJobRequest{
		JobID: jobID, Agent: agentName, SecondOpinion: true,
	})
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, req)
	return w
}

func TestSecondOpinionCombinesWithOriginalReview(t *testing.T) {
	server, db, tmpDir := newTestServer(t)
	agent.RegisterForTest(t, &structuredWorkerTestAgent{name: "second-opinion-agent"})
	repo, err := db.GetOrCreateRepo(tmpDir)
	require.NoError(t, err)
	original := finishedSecondOpinionSource(t, db, repo.ID, "second-opinion-sha")

	w := postSecondOpinion(t, server, original.ID, "second-opinion-agent")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp struct {
		JobID   int64  `json:"job_id"`
		RunUUID string `json:"run_uuid"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

	assert := assert.New(t)
	synth, err := db.GetJobByID(resp.JobID)
	require.NoError(t, err)
	assert.True(synth.IsSynthesisJob())
	assert.True(synth.ClaimBlocked, "synthesis waits for the second review")
	require.NotNil(t, synth.PanelRunUUID)

	members, err := db.GetPanelMembers(*synth.PanelRunUUID)
	require.NoError(t, err)
	require.Len(t, members, 2)
	assert.Equal(original.ID, members[0].ID, "the original review is kept as member 0")
	assert.Equal(storage.JobStatusDone, members[0].Status)
	assert.Equal("second-opinion-agent", members[1].Agent)
	assert.Equal(storage.JobStatusQueued, members[1].Status)
	assert.Equal(original.GitRef, members[1].GitRef)

	// Asking again is refused: the original now belongs to a panel run.
	again := postSecondOpinion(t, server, original.ID, "second-opinion-agent")
	assert.Equal(http.StatusBadRequest, again.Code, again.Body.String())
}

func TestSecondOpinionRejectsUnusableRequests(t *testing.T) {
	server, db, tmpDir := newTestServer(t)
	agent.RegisterForTest(t, &structuredWorkerTestAgent{name: "second-opinion-other"})
	repo, err := db.GetOrCreateRepo(tmpDir)
	require.NoError(t, err)
	original := finishedSecondOpinionSource(t, db, repo.ID, "second-opinion-reject")

	same := postSecondOpinion(t, server, original.ID, "test")
	assert.Equal(t, http.StatusBadRequest, same.Code)
	assert.Contains(t, same.Body.String(), "different agent")

	missing := postSecondOpinion(t, server, original.ID, "")
	assert.Equal(t, http.StatusBadRequest, missing.Code)

	commit, err := db.GetOrCreateCommit(repo.ID, "second-opinion-queued", "Author", "Subject", time.Now())
	require.NoError(t, err)
	queued, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, CommitID: commit.ID, GitRef: "second-opinion-queued", Agent: "test"})
	require.NoError(t, err)
	notDone := postSecondOpinion(t, server, queued.ID, "second-opinion-other")
	assert.Equal(t, http.StatusBadRequest, notDone.Code)
	assert.Contains(t, notDone.Body.String(), "finished standalone review")
}

// TestSecondOpinionSynthesisCombinesBothReviews runs the whole flow: the
// original finished review and a new review by another agent both reach the
// synthesis, which keeps the findings from each.
func TestSecondOpinionSynthesisCombinesBothReviews(t *testing.T) {
	assert := assert.New(t)
	tc := newWorkerTestContext(t, 1)
	agent.RegisterForTest(t, &structuredWorkerTestAgent{
		name:   "second-opinion-member",
		result: jsontext.Value(`{"schema_version":4,"summary":"One issue.","verdict":"fail","findings":[{"severity":"high","kind":"defect","confidence":0.9,"problem":"Second reviewer finding.","fix":"Fix two.","file":"b.go","start_line":2,"end_line":2}]}`),
	})
	synthAgent := &synthesisEntrypointTestAgent{
		name:   "second-opinion-synth",
		result: `{"schema_version":4,"summary":"Combined.","verdict":"fail","findings":[{"severity":"high","kind":"defect","confidence":0.9,"problem":"Second reviewer finding.","fix":"Fix two.","file":"b.go","start_line":2,"end_line":2,"sources":[2]},{"severity":"medium","kind":"defect","confidence":0.8,"problem":"Synthetic problem.","fix":"Synthetic fix.","file":"a.go","start_line":1,"end_line":1,"sources":[1]}]}`,
	}
	agent.RegisterForTest(t, synthAgent)

	claimed := tc.createAndClaimJobWithAgent(t, testutil.GetHeadSHA(t, tc.TmpDir), testWorkerID, "test")
	require.NoError(t, tc.DB.CompleteJobResult(claimed.ID, "test", storage.ReviewCompletion{
		Output: "One issue.", Verdict: storage.VerdictFail, StructuredOutput: jsontext.Value(secondOpinionReview),
	}))
	original, err := tc.DB.GetJobByID(claimed.ID)
	require.NoError(t, err)

	runUUID := uuid.New()
	member := panelRerunMemberOpts(*original, runUUID, "", nil, original.Source)
	member.Agent, member.PanelMemberName = "second-opinion-member", "second-opinion-member"
	synthesis, err := secondOpinionSynthesisOpts(original, member.Agent, config.DefaultConfig(), runUUID, "", nil)
	require.NoError(t, err)
	synthesis.Agent, synthesis.Model = synthAgent.name, ""
	memberJob, _, err := tc.DB.AttachSecondOpinion(t.Context(), original.ID, member, synthesis)
	require.NoError(t, err)

	next, err := tc.DB.ClaimJob(testWorkerID)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, memberJob.ID, next.ID, "the synthesis waits; the new review runs first")
	tc.Pool.processJob(testWorkerID, next)
	tc.assertJobStatus(t, memberJob.ID, storage.JobStatusDone)

	synth := releaseAndClaimSynthesis(t, tc, runUUID)
	tc.Pool.processSynthesisJob(t.Context(), testWorkerID, synth)
	tc.assertJobStatus(t, synth.ID, storage.JobStatusDone)

	assert.Contains(synthAgent.synthPrompt, "Synthetic problem.", "the original review reaches synthesis")
	assert.Contains(synthAgent.synthPrompt, "Second reviewer finding.", "the new review reaches synthesis")
	combined, err := tc.DB.GetReviewByJobID(synth.ID)
	require.NoError(t, err)
	assert.Contains(combined.Output, "Synthetic problem.")
	assert.Contains(combined.Output, "Second reviewer finding.")
}
