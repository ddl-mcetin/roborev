package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

// secondOpinion answers a rerun request with second_opinion set. It keeps a
// finished review, asks selectedAgent to review the same target, and lets a
// panel synthesis combine both reviews into one: every finding either reviewer
// reported, deduplicated, with its sources. The original becomes member 0 of
// the new panel run, so the combined review stands above both in the queue.
func (s *Server) secondOpinion(
	ctx context.Context, job *storage.ReviewJob, selectedAgent string,
) (*RerunJobOutput, error) {
	if selectedAgent == "" {
		return nil, huma.Error400BadRequest("second opinion needs an agent")
	}
	if job.Status != storage.JobStatusDone || !job.IsReviewJob() || job.IsSynthesisJob() ||
		job.PanelRunUUID != nil || job.PanelRole != "" {
		return nil, huma.Error400BadRequest("second opinion needs a finished standalone review")
	}
	if agent.CanonicalName(selectedAgent) == agent.CanonicalName(job.Agent) {
		return nil, huma.Error400BadRequest("second opinion needs a different agent")
	}
	jobUUID := uuid.Nil()
	if job.UUID != nil {
		jobUUID = *job.UUID
	}
	assignment, err := s.db.GetExperimentAssignmentInputForJobUUID(jobUUID)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load experiment assignment: %v", err))
	}
	if assignment != nil {
		return nil, huma.Error400BadRequest("experiment jobs cannot take a second opinion")
	}
	review, err := s.db.GetReviewByJobID(job.ID)
	if err != nil || len(review.StructuredOutput) == 0 {
		return nil, huma.Error400BadRequest("original review has no structured result to combine")
	}

	cfg := s.configWatcher.Config()
	// The same availability and capability checks as an alternate-agent rerun.
	selected, err := resolveRerunOpts(job, cfg, nil, selectedAgent)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	diff, err := s.db.GetJobDiffContent(job.ID)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load review diff: %v", err))
	}
	dirtyFiles, err := s.db.GetJobDirtyFiles(job.ID)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("load review dirty files: %v", err))
	}

	runUUID := uuid.New()
	member := panelRerunMemberOpts(*job, runUUID, diff, dirtyFiles, job.Source)
	member.Agent, member.Model = selected.Agent, selected.Model
	member.Provider, member.RequestedModel, member.RequestedProvider = "", "", ""
	member.BackupAgent, member.BackupModel = "", ""
	member.PanelMemberName, member.PanelMemberConfigJSON, member.NonVoting = selected.Agent, "", false

	synthesis, err := secondOpinionSynthesisOpts(job, selected.Agent, cfg, runUUID, diff, dirtyFiles)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	_, synthJob, err := s.db.AttachSecondOpinion(ctx, job.ID, member, synthesis)
	if err != nil {
		if errors.Is(err, storage.ErrSecondOpinionIneligible) {
			return nil, huma.Error409Conflict(err.Error())
		}
		return nil, huma.Error500InternalServerError(fmt.Sprintf("enqueue second opinion: %v", err))
	}
	s.broadcastRerunEnqueued(synthJob.ID, synthJob.UUID, job)

	resp := &RerunJobOutput{}
	resp.Body.Success = true
	resp.Body.JobID = synthJob.ID
	resp.Body.RunUUID = synthJob.PanelRunUUID
	return resp, nil
}

// secondOpinionSynthesisOpts builds the claim-blocked synthesis for a second
// opinion. It uses the configured synthesis agent, falling back to the fix
// workflow's agent, like other local panels. A review-only agent such as
// CodeRabbit cannot follow a synthesis prompt, so the original or the second
// reviewer runs synthesis instead.
func secondOpinionSynthesisOpts(
	job *storage.ReviewJob, secondAgent string, cfg *config.Config,
	runUUID uuid.UUID, diff string, dirtyFiles []string,
) (storage.EnqueueOpts, error) {
	repoCfg, err := config.LoadRepoConfig(job.RepoPath)
	if err != nil {
		return storage.EnqueueOpts{}, fmt.Errorf("load repo config: %w", err)
	}
	spec, err := config.ResolveCISynthesis(job.Reasoning, repoCfg, cfg)
	if err != nil {
		return storage.EnqueueOpts{}, fmt.Errorf("resolve synthesis agent: %w", err)
	}
	snapshot, err := synthesisJobConfig{}.encode()
	if err != nil {
		return storage.EnqueueOpts{}, fmt.Errorf("snapshot synthesis config: %w", err)
	}

	opts := panelRerunSynthesisOpts(job, runUUID, diff, dirtyFiles, job.Source)
	opts.Agent = agent.StorageNameFromConfig(spec.Agent, repoCfg, cfg)
	opts.Model, opts.Reasoning = spec.Model, spec.Reasoning
	opts.BackupAgent = agent.StorageNameFromConfig(spec.BackupAgent, repoCfg, cfg)
	opts.BackupModel = spec.BackupModel
	opts.Provider, opts.RequestedModel, opts.RequestedProvider = "", "", ""
	opts.PanelMemberConfigJSON = snapshot
	if strings.TrimSpace(opts.Agent) == "" || isReviewOnlyAgentName(opts.Agent) {
		switch {
		case !isReviewOnlyAgentName(job.Agent):
			opts.Agent = job.Agent
		case !isReviewOnlyAgentName(secondAgent):
			opts.Agent = secondAgent
		default:
			return storage.EnqueueOpts{}, errors.New("second opinion needs one agent that can synthesize; both are review-only")
		}
		opts.Model = ""
	}
	if isReviewOnlyAgentName(opts.BackupAgent) {
		opts.BackupAgent, opts.BackupModel = "", ""
	}
	return opts, nil
}

// isReviewOnlyAgentName reports whether name resolves to a review-only agent.
func isReviewOnlyAgentName(name string) bool {
	a, err := agent.Get(name)
	return err == nil && agent.IsReviewOnly(a)
}
