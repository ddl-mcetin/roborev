package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"go.kenn.io/roborev/pkg/structuredreview"
)

// CodeRabbitAgent runs code reviews using the CodeRabbit CLI (`coderabbit`).
//
// Unlike the prompt-driven agents, CodeRabbit reviews the repository's git
// state directly and does not consume roborev's constructed review prompt.
// The review scope is derived from the job's git ref:
//
//   - "dirty"        -> --uncommitted   (working-tree changes)
//   - "start..end"   -> unsupported
//   - "<sha>"        -> --committed --base-commit <sha>^   (HEAD commit only)
//   - "" / "all"     -> default (all local changes)
//
// CodeRabbit runs in agent mode (--agent), which prints one JSON event per
// line. The adapter turns those events into a structured review document, the
// only review format roborev accepts. --fresh keeps CodeRabbit from reusing a
// local checkpoint, which would hide findings it reported before.
//
// CodeRabbit is a read-only reviewer that selects its own model, so agentic
// mode, model, and reasoning selection are no-ops.
type CodeRabbitAgent struct {
	Command   string         // The coderabbit command to run (default: "coderabbit")
	Reasoning ReasoningLevel // Recorded for display; CodeRabbit picks its own policy
}

// NewCodeRabbitAgent creates a new CodeRabbit agent.
func NewCodeRabbitAgent(command string) *CodeRabbitAgent {
	if command == "" {
		command = "coderabbit"
	}
	return &CodeRabbitAgent{Command: command, Reasoning: ReasoningStandard}
}

// WithReasoning records the level; CodeRabbit has no matching control.
func (a *CodeRabbitAgent) WithReasoning(level ReasoningLevel) Agent {
	clone := *a
	clone.Reasoning = level
	return &clone
}

// WithAgentic is a no-op: CodeRabbit is a read-only reviewer and never edits files.
func (a *CodeRabbitAgent) WithAgentic(agentic bool) Agent {
	return a
}

// WithModel is a no-op: CodeRabbit selects its own model.
func (a *CodeRabbitAgent) WithModel(model string) Agent {
	return a
}

func (a *CodeRabbitAgent) Name() string {
	return "coderabbit"
}

func (a *CodeRabbitAgent) CommandName() string {
	return a.Command
}

// ReviewOnly reports that CodeRabbit can only review a repository's git changes
// and cannot execute prompt-driven jobs.
func (a *CodeRabbitAgent) ReviewOnly() bool { return true }

func (a *CodeRabbitAgent) CommandLine() string {
	return a.Command + " " + strings.Join(codeRabbitBaseArgs(), " ")
}

// codeRabbitBaseArgs returns the invariant `coderabbit review` arguments,
// before scope flags derived from the job's git ref.
func codeRabbitBaseArgs() []string {
	return []string{"review", "--agent", "--fresh"}
}

// reviewArgs builds the full `coderabbit review` arguments for the given git
// ref, validating that the scope is one CodeRabbit can faithfully serve.
// CodeRabbit reviews the repository's *current* git state, so it only honors
// uncommitted (dirty) reviews and single-commit reviews whose target is the
// checked-out HEAD. Commit ranges and non-HEAD commits are refused rather than
// silently reviewing whatever is currently checked out.
func (a *CodeRabbitAgent) reviewArgs(ctx context.Context, repoPath, gitRef string) ([]string, error) {
	args := codeRabbitBaseArgs()
	switch {
	case gitRef == "" || gitRef == "all":
		// Review all local changes.
	case gitRef == "dirty":
		args = append(args, "--uncommitted")
	case strings.Contains(gitRef, ".."):
		return nil, fmt.Errorf("coderabbit cannot review commit ranges (%q); it reviews the current git state, not arbitrary ranges", gitRef)
	default:
		head, err := resolveCommit(ctx, repoPath, "HEAD")
		if err != nil {
			return nil, fmt.Errorf("coderabbit: resolve HEAD in %s: %w", repoPath, err)
		}
		target, err := resolveCommit(ctx, repoPath, gitRef)
		if err != nil {
			return nil, fmt.Errorf("coderabbit: resolve commit %q: %w", gitRef, err)
		}
		if target != head {
			return nil, fmt.Errorf("coderabbit can only review the checked-out HEAD commit; %q (%s) is not HEAD (%s) — it reviews live git state, not arbitrary commits", gitRef, shortSHA(target), shortSHA(head))
		}
		args = append(args, "--committed", "--base-commit", gitRef+"^")
	}
	return args, nil
}

// resolveCommit returns the full commit SHA that ref resolves to in repoPath.
func resolveCommit(ctx context.Context, repoPath, ref string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse %s: %w", ref, err)
	}
	sha := strings.TrimSpace(string(out))
	if sha == "" {
		return "", fmt.Errorf("git rev-parse %s: not a commit", ref)
	}
	return sha, nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// codeRabbitEvent is one line of `coderabbit review --agent` output. Only the
// fields the adapter uses are declared; unknown fields are ignored.
type codeRabbitEvent struct {
	Type                string `json:"type"`
	Severity            string `json:"severity"`
	Title               string `json:"title"`
	FileName            string `json:"fileName"`
	Comment             string `json:"comment"`
	StartLine           int    `json:"startLine"`
	EndLine             int    `json:"endLine"`
	CodegenInstructions string `json:"codegenInstructions"`
	Message             string `json:"message"`
}

// codeRabbitDocument converts agent-mode events into a structured review. An
// error event, or output without a completion event, is an agent failure so
// retries and backup agents run instead of recording an empty pass.
func codeRabbitDocument(output []byte) (structuredreview.Document, error) {
	doc := structuredreview.Document{
		SchemaVersion: structuredreview.SchemaVersion,
		Findings:      []structuredreview.Finding{},
	}
	completed := false
	scanner := bufio.NewScanner(bytes.NewReader(output))
	// A single event line can exceed bufio's 64 KiB default; allow the whole output.
	scanner.Buffer(make([]byte, 0, 64*1024), len(output)+1)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var event codeRabbitEvent
		if err := json.Unmarshal(line, &event); err != nil {
			continue
		}
		switch event.Type {
		case "finding":
			doc.Findings = append(doc.Findings, codeRabbitFinding(event))
		case "error":
			return structuredreview.Document{}, fmt.Errorf("coderabbit: %s", event.Message)
		case "complete":
			completed = true
		}
	}
	if !completed {
		return structuredreview.Document{}, errors.New("coderabbit ended without completing the review")
	}
	if len(doc.Findings) == 0 {
		doc.Verdict = structuredreview.VerdictPass
		doc.Summary = "CodeRabbit found no issues."
	} else {
		doc.Verdict = structuredreview.VerdictFail
		doc.Summary = fmt.Sprintf("CodeRabbit reported %d finding(s).", len(doc.Findings))
	}
	return doc, nil
}

// codeRabbitUnstatedConfidence stands in for the confidence CodeRabbit does not
// report. It matches the value synthesis uses when no source states one; zero
// would mean "certainly not a real problem".
const codeRabbitUnstatedConfidence = 0.5

// codeRabbitFinding maps one finding event. CodeRabbit's severities are
// critical, major, minor, trivial, and info; trivial and info findings are
// improvements, and trivial ones are nits.
func codeRabbitFinding(event codeRabbitEvent) structuredreview.Finding {
	severity, kind := "low", structuredreview.KindImprovement
	switch strings.ToLower(event.Severity) {
	case "critical":
		severity, kind = "critical", structuredreview.KindDefect
	case "major":
		severity, kind = "high", structuredreview.KindDefect
	case "minor":
		severity, kind = "medium", structuredreview.KindDefect
	}
	problem := strings.TrimSpace(event.Comment)
	if problem == "" {
		problem = strings.TrimSpace(event.Title)
	}
	return structuredreview.Finding{
		Severity:   severity,
		Kind:       kind,
		Confidence: codeRabbitUnstatedConfidence,
		Nit:        strings.EqualFold(event.Severity, "trivial"),
		Problem:    problem,
		Fix:        codeRabbitFix(event),
		File:       event.FileName,
		StartLine:  event.StartLine,
		EndLine:    event.EndLine,
	}
}

// codeRabbitFix returns the instruction CodeRabbit gives for the finding: the
// last paragraph of codegenInstructions without its "Review comment at"
// heading. It falls back to the title, then a generic hint.
func codeRabbitFix(event codeRabbitEvent) string {
	paragraphs := strings.Split(strings.TrimSpace(event.CodegenInstructions), "\n\n")
	last := strings.TrimSpace(paragraphs[len(paragraphs)-1])
	if heading, rest, ok := strings.Cut(last, "\n"); ok && strings.HasPrefix(heading, "Review comment at") {
		last = strings.TrimSpace(rest)
	}
	switch {
	case last != "":
		return last
	case strings.TrimSpace(event.Title) != "":
		return strings.TrimSpace(event.Title)
	default:
		return "Address the problem described above."
	}
}

func (a *CodeRabbitAgent) Review(ctx context.Context, repoPath, commitSHA, prompt string, output io.Writer) (string, error) {
	// CodeRabbit reviews the repository's git state directly; roborev's prompt
	// is intentionally not piped in.
	args, err := a.reviewArgs(ctx, repoPath, commitSHA)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, a.Command, args...)
	cmd.Dir = repoPath
	tracker := configureSubprocess(ctx, cmd)

	var stdout, stderr bytes.Buffer
	if sw := newSyncWriter(output); sw != nil {
		cmd.Stdout = io.MultiWriter(&stdout, sw)
		cmd.Stderr = io.MultiWriter(&stderr, sw)
	} else {
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
	}

	runErr := cmd.Run()
	if runErr != nil {
		if ctxErr := contextProcessError(ctx, tracker, runErr, nil); ctxErr != nil {
			return "", ctxErr
		}
	}
	doc, err := codeRabbitDocument(stdout.Bytes())
	if err != nil {
		if runErr != nil {
			return "", fmt.Errorf("%w (exit: %w)\nstderr: %s", err, runErr, stderr.String())
		}
		return "", err
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("coderabbit: encode structured review: %w", err)
	}
	return string(encoded), nil
}

func init() {
	Register(NewCodeRabbitAgent(""))
}
