package tui

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
)

func TestRerunAgentPickerSecondOpinion(t *testing.T) { //nolint:paralleltest // global agent registry; the picker lists every registered agent
	registerRerunPickerAgent(t, "picker-current")
	registerRerunPickerAgent(t, "picker-second")
	var request map[string]any
	m := rerunPickerModel(t, func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		rerunOKHandler(w, r)
	})
	res, _ := m.handleRerunAgentKey()
	m = res.(model)
	m.rerunAgentSelected = slices.Index(m.rerunAgentOptions, "picker-second")
	require.GreaterOrEqual(t, m.rerunAgentSelected, 0)

	res, cmd := m.handleRerunAgentPickerKey(tea.KeyPressMsg{Code: 'c'})
	m = res.(model)
	require.NotNil(t, cmd)
	assert.Equal(t, viewQueue, m.currentView)
	// The original review is kept; the daemon answers with a new panel run.
	assert.Equal(t, storage.JobStatusDone, m.jobs[0].Status)
	assert.Equal(t, "picker-current", m.jobs[0].Agent)

	cmd()
	assert.InDelta(t, 42, request["job_id"], 0)
	assert.Equal(t, "picker-second", request["agent"])
	assert.Equal(t, true, request["second_opinion"])
}

func TestRerunAgentPickerSecondOpinionNeedsFinishedReview(t *testing.T) { //nolint:paralleltest // global agent registry; the picker lists every registered agent
	registerRerunPickerAgent(t, "picker-current")
	registerRerunPickerAgent(t, "picker-second")
	called := false
	m := rerunPickerModel(t, func(w http.ResponseWriter, r *http.Request) {
		called = true
		rerunOKHandler(w, r)
	})
	m.jobs[0].Status = storage.JobStatusFailed
	res, _ := m.handleRerunAgentKey()
	m = res.(model)
	m.rerunAgentSelected = slices.Index(m.rerunAgentOptions, "picker-second")
	require.GreaterOrEqual(t, m.rerunAgentSelected, 0)

	res, cmd := m.handleRerunAgentPickerKey(tea.KeyPressMsg{Code: 'c'})
	m = res.(model)
	assert.Nil(t, cmd, "a failed job has no review to combine")
	assert.False(t, called)
	assert.Equal(t, storage.JobStatusFailed, m.jobs[0].Status)
}
