package tui

import (
	"errors"
	"testing"

	gansi "charm.land/glamour/v2/ansi"
	"github.com/muesli/termenv"
	"github.com/stretchr/testify/assert"
)

func TestSafeRenderMarkdown(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	// A panic deep in the render stack must be recovered, not propagated
	// (otherwise it crashes the whole TUI via model.View).
	out, ok := safeRenderMarkdown(func(string) (string, error) { panic("nil pointer deref") }, "x")
	assert.False(ok)
	assert.Empty(out)

	// A render error reports ok=false.
	out, ok = safeRenderMarkdown(func(string) (string, error) { return "", errors.New("boom") }, "x")
	assert.False(ok)
	assert.Empty(out)

	// Success passes the rendered text through.
	out, ok = safeRenderMarkdown(func(s string) (string, error) { return s + "!", nil }, "hi")
	assert.True(ok)
	assert.Equal("hi!", out)
}

// TestRenderMarkdownLinesSurvivesRawANSI ensures a review body containing raw
// ANSI escape sequences (as CodeRabbit emits) never panics the renderer.
func TestRenderMarkdownLinesSurvivesRawANSI(t *testing.T) {
	t.Parallel()
	raw := "\x1b[1;35mCodeRabbit\x1b[0m review\n\x1b[32mNo findings\x1b[0m\n"
	assert.NotPanics(t, func() {
		lines := renderMarkdownLines(raw, 80, 80, gansi.StyleConfig{}, 4, termenv.Ascii)
		assert.NotEmpty(t, lines)
	})
}
