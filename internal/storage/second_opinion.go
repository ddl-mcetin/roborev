package storage

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"
)

// SecondOpinionPanelName labels the panel runs AttachSecondOpinion creates.
const SecondOpinionPanelName = "second-opinion"

// ErrSecondOpinionIneligible reports that a job cannot take a second opinion:
// it is not a finished review, or it already belongs to a panel run.
var ErrSecondOpinionIneligible = errors.New("job is not a finished standalone review")

// AttachSecondOpinion turns a finished standalone review into member 0 of a
// new panel run, then inserts member (the same target reviewed by another
// agent) and the run's claim-blocked synthesis. All three changes commit
// together. The synthesis is released like any panel's: once the new member
// is terminal, since the original already is.
func (db *DB) AttachSecondOpinion(
	ctx context.Context, originalID int64, member, synthesis EnqueueOpts,
) (*ReviewJob, *ReviewJob, error) {
	if member.PanelRunUUID == nil || synthesis.PanelRunUUID == nil ||
		*member.PanelRunUUID != *synthesis.PanelRunUUID {
		return nil, nil, errors.New("second opinion member and synthesis need the same panel run UUID")
	}
	machineID, _ := db.GetMachineID()
	now := time.Now()

	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close()
	if err := beginImmediate(ctx, conn); err != nil {
		return nil, nil, err
	}
	committed := false
	defer func() {
		if !committed {
			if err := rollbackConn(conn); err != nil {
				log.Printf("jobs AttachSecondOpinion: rollback failed: %v", err)
			}
		}
	}()

	res, err := conn.ExecContext(ctx, `
		UPDATE review_jobs
		   SET panel_run_uuid = ?, panel_role = ?, panel_name = ?,
		       panel_member_name = agent, panel_member_index = 0, updated_at = ?
		 WHERE id = ? AND status = ? AND panel_run_uuid IS NULL
		   AND COALESCE(panel_role, '') = ''`,
		*member.PanelRunUUID, PanelRoleMember, SecondOpinionPanelName,
		now.Format(time.RFC3339), originalID, JobStatusDone)
	if err != nil {
		return nil, nil, fmt.Errorf("attach original review: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, nil, fmt.Errorf("attach original review: %w", err)
	} else if n != 1 {
		return nil, nil, ErrSecondOpinionIneligible
	}

	member.PanelName, member.PanelMemberIndex = SecondOpinionPanelName, 1
	synthesis.PanelName = SecondOpinionPanelName
	memberJobs, synthJob, err := db.enqueuePanelRunTx(
		ctx, conn, []EnqueueOpts{member}, synthesis, machineID, now,
	)
	if err != nil {
		return nil, nil, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, nil, err
	}
	committed = true
	return memberJobs[0], synthJob, nil
}
