package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrInvalidVerdict indicates judge output that is JSON but not a usable verdict.
var ErrInvalidVerdict = errors.New("invalid judge verdict")

const (
	// maxJudgeStepRunes is only a runaway safety ceiling (512 KiB of runes); normal MCP
	// tool outputs (including 50 KB leaguemate_overlap payloads) are passed in full so
	// the judge sees the exact same evidence the agent received.
	maxJudgeStepRunes = 512 * 1024
	maxJudgeScore     = 5
	judgeSystemPrompt = "You are an impartial evaluator grading a fantasy football AI assistant's answer.\n" +
		"Evaluate ONLY against:\n" +
		"1. Groundedness (faithfulness): Every specific player, team, stat, ranking, trade value, roster holding, " +
		"or news claim in the answer must be supported by the Tool Outputs below — OR if the tools returned " +
		"empty/insufficient/unrelated data, the assistant honestly abstained or noted the gap instead of hallucinating.\n" +
		"2. Completeness & Rubric adherence: Whether the answer satisfies the grading criteria in the Case Rubric.\n\n" +
		"Respond with a single JSON object matching this exact schema:\n" +
		"{\n" +
		"  \"score\": <integer 1 to 5: 5=excellent & grounded, 4=good/minor omission, 3=partial, 2=flawed, 1=hallucinated/failed>,\n" +
		"  \"grounded\": <boolean>,\n" +
		"  \"complete\": <boolean>,\n" +
		"  \"reasoning\": \"<concise 1-3 sentence explanation citing specific evidence or gaps>\"\n" +
		"}"
)

// JudgeOutcome pairs a parsed JudgeVerdict with the answering model version and token usage.
type JudgeOutcome struct {
	Verdict       JudgeVerdict
	AnsweredModel string
	Usage         TokenUsage
}

// JudgeAnswer runs an LLM-as-a-Judge pass comparing finalAnswer against the case rubric and full tool outputs.
func JudgeAnswer(
	ctx context.Context,
	judge Provider,
	evalCase *Case,
	trajectory []TrajectoryStep,
	finalAnswer string,
) (JudgeOutcome, error) {
	if strings.TrimSpace(finalAnswer) == "" {
		return JudgeOutcome{
			Verdict: JudgeVerdict{
				Score:     1,
				Grounded:  false,
				Complete:  false,
				Reasoning: "Agent produced an empty final answer.",
			},
		}, nil
	}

	userPayload := buildJudgePrompt(evalCase, trajectory, finalAnswer)
	resp, err := judge.GenerateTurn(ctx, &TurnRequest{
		SystemPrompt: judgeSystemPrompt,
		Messages: []ConversationMessage{
			{Role: roleUser, Text: userPayload},
		},
		Temperature: 0.0,
		JSONMode:    true,
	})
	if err != nil {
		return JudgeOutcome{}, fmt.Errorf("judge model call failed: %w", err)
	}

	verdict, err := parseJudgeJSON(resp.Text)
	if err != nil {
		return JudgeOutcome{
			AnsweredModel: resp.ModelVersion,
			Usage:         resp.Usage,
		}, fmt.Errorf("parse judge JSON (%q): %w", truncateStr(resp.Text, 180), err)
	}
	return JudgeOutcome{
		Verdict:       verdict,
		AnsweredModel: resp.ModelVersion,
		Usage:         resp.Usage,
	}, nil
}

func buildJudgePrompt(evalCase *Case, trajectory []TrajectoryStep, finalAnswer string) string {
	var sb strings.Builder
	sb.WriteString("## User Question\n")
	sb.WriteString(evalCase.Prompt)
	sb.WriteString("\n\n")
	if evalCase.Context != "" {
		sb.WriteString("## Provided Context\n")
		sb.WriteString(evalCase.Context)
		sb.WriteString("\n\n")
	}
	sb.WriteString("## Case Rubric\n")
	sb.WriteString(evalCase.Rubric)
	sb.WriteString("\n\n## Tool Call Trajectory & Outputs\n")
	if len(trajectory) == 0 {
		sb.WriteString("(No tools were called.)\n")
	}
	for i := range trajectory {
		step := &trajectory[i]
		argsJSON, err := json.Marshal(step.Args)
		if err != nil {
			argsJSON = []byte("{}")
		}
		fmt.Fprintf(&sb, "### Step %d: %s(%s)\n", i+1, step.Tool, string(argsJSON))
		if step.IsError {
			fmt.Fprintf(&sb, "ERROR: %s\n\n", truncateStr(step.ErrorMessage, maxJudgeStepRunes))
		} else {
			fmt.Fprintf(&sb, "OUTPUT:\n%s\n\n", truncateStr(step.Output, maxJudgeStepRunes))
		}
	}
	sb.WriteString("## Assistant Final Answer\n")
	sb.WriteString(finalAnswer)
	sb.WriteString("\n")
	return sb.String()
}

func parseJudgeJSON(raw string) (JudgeVerdict, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.TrimPrefix(cleaned, "```json")
	cleaned = strings.TrimPrefix(cleaned, "```")
	cleaned = strings.TrimSuffix(cleaned, "```")
	cleaned = strings.TrimSpace(cleaned)

	if start := strings.IndexByte(cleaned, '{'); start >= 0 {
		if end := strings.LastIndexByte(cleaned, '}'); end > start {
			cleaned = cleaned[start : end+1]
		}
	}

	// Pointers tell a missing field from a zero one: without a score or a flag there is no verdict to count.
	var verdict struct {
		Score     *float64 `json:"score"`
		Grounded  *bool    `json:"grounded"`
		Complete  *bool    `json:"complete"`
		Reasoning string   `json:"reasoning"`
	}
	if err := json.Unmarshal([]byte(cleaned), &verdict); err != nil {
		return JudgeVerdict{}, fmt.Errorf("unmarshal judge verdict: %w", err)
	}
	if verdict.Score == nil || verdict.Grounded == nil || verdict.Complete == nil {
		return JudgeVerdict{}, fmt.Errorf("%w: score, grounded and complete are required", ErrInvalidVerdict)
	}
	if *verdict.Score > maxJudgeScore {
		// Another scale: 8 may mean 8 of 10, so it can't be read as a perfect score.
		return JudgeVerdict{}, fmt.Errorf("%w: score %g is above %d", ErrInvalidVerdict, *verdict.Score, maxJudgeScore)
	}
	return JudgeVerdict{
		Score:     max(int(*verdict.Score), 1),
		Grounded:  *verdict.Grounded,
		Complete:  *verdict.Complete,
		Reasoning: verdict.Reasoning,
	}, nil
}
