package storage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func secondOpinionOpts(t *testing.T, repoID int64, run string) (EnqueueOpts, EnqueueOpts) {
	t.Helper()
	runID := testUUID(run)
	member := EnqueueOpts{
		RepoID: repoID, GitRef: "base..head", Agent: "second", JobType: JobTypeRange,
		PanelRunUUID: &runID, PanelRole: PanelRoleMember, PanelMemberName: "second",
	}
	synthesis := EnqueueOpts{
		RepoID: repoID, GitRef: "base..head", Agent: "synth", JobType: JobTypeSynthesis,
		PanelRunUUID: &runID, PanelRole: PanelRoleSynthesis, ClaimBlocked: true,
	}
	return member, synthesis
}

func TestAttachSecondOpinionBuildsPanelAroundOriginal(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	repo := createRepo(t, db, "/tmp/second-opinion")
	original, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "base..head", Agent: "first", JobType: JobTypeRange})
	require.NoError(t, err)
	setStatus(t, db, original.ID, JobStatusDone)

	memberOpts, synthOpts := secondOpinionOpts(t, repo.ID, "second-opinion-run")
	member, synth, err := db.AttachSecondOpinion(t.Context(), original.ID, memberOpts, synthOpts)
	require.NoError(t, err)

	attached, err := db.GetJobByID(original.ID)
	require.NoError(t, err)
	require.NotNil(t, attached.PanelRunUUID)
	assert.Equal(testUUID("second-opinion-run"), *attached.PanelRunUUID)
	assert.Equal(PanelRoleMember, attached.PanelRole)
	assert.Equal(SecondOpinionPanelName, attached.PanelName)
	assert.Equal("first", attached.PanelMemberName)
	assert.Equal(0, attached.PanelMemberIndex)

	assert.Equal(1, member.PanelMemberIndex)
	assert.Equal("second", member.Agent)
	assert.Equal(PanelRoleSynthesis, synth.PanelRole)

	members, err := db.GetPanelMembers(testUUID("second-opinion-run"))
	require.NoError(t, err)
	require.Len(t, members, 2)
	assert.Equal(original.ID, members[0].ID)
	assert.Equal(member.ID, members[1].ID)

	// The original is already done, so synthesis waits only for the new member.
	require.NoError(t, db.MaybeReleasePanelSynthesis(testUUID("second-opinion-run")))
	assert.True(claimBlockedOf(t, db, synth.ID), "synthesis waits for the new member")
	setStatus(t, db, member.ID, JobStatusDone)
	require.NoError(t, db.MaybeReleasePanelSynthesis(testUUID("second-opinion-run")))
	assert.False(claimBlockedOf(t, db, synth.ID), "synthesis runs once both reviews are done")
}

func TestAttachSecondOpinionRefusesIneligibleOriginal(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	repo := createRepo(t, db, "/tmp/second-opinion-ineligible")

	queued, err := db.EnqueueJob(EnqueueOpts{RepoID: repo.ID, GitRef: "base..head", Agent: "first", JobType: JobTypeRange})
	require.NoError(t, err)
	memberOpts, synthOpts := secondOpinionOpts(t, repo.ID, "not-done-run")
	_, _, err = db.AttachSecondOpinion(t.Context(), queued.ID, memberOpts, synthOpts)
	require.ErrorIs(t, err, ErrSecondOpinionIneligible)

	setStatus(t, db, queued.ID, JobStatusDone)
	memberOpts, synthOpts = secondOpinionOpts(t, repo.ID, "first-run")
	_, _, err = db.AttachSecondOpinion(t.Context(), queued.ID, memberOpts, synthOpts)
	require.NoError(t, err)

	// A review already in a panel cannot take another second opinion.
	memberOpts, synthOpts = secondOpinionOpts(t, repo.ID, "second-run")
	_, _, err = db.AttachSecondOpinion(t.Context(), queued.ID, memberOpts, synthOpts)
	require.ErrorIs(t, err, ErrSecondOpinionIneligible)
	members, err := db.GetPanelMembers(testUUID("second-run"))
	require.NoError(t, err)
	assert.Empty(t, members, "a refused attach inserts nothing")
}
