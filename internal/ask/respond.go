package ask

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/cloudwego/eino-ext/components/model/agenticopenai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/openai/openai-go/v3/packages/param"
	"github.com/openai/openai-go/v3/responses"
)

const finalResponseSchemaName = "diderot_answer"

// FinalResponse is the provider-constrained terminal value for a root Ask
// turn. Research remains ordinary tool calling; the final generation is
// emitted as strict JSON and projected to the user-visible answer at the
// persistence boundary.
type FinalResponse struct {
	Answer    string              `json:"answer"`
	Artifacts []ArtifactSelection `json:"artifacts"`
}

// finalResponseSchema is the JSON schema of FinalResponse, as each protocol's
// structured output takes it.
func finalResponseSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"answer": map[string]any{
				"type":        "string",
				"description": "The complete answer shown to the user.",
			},
			"artifacts": map[string]any{
				"type":        "array",
				"description": "Panel images to deliver with the answer; use an empty array when none belong.",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"artifact_id": map[string]any{"type": "string"},
						"title":       map[string]any{"type": "string"},
						"alt_text":    map[string]any{"type": "string"},
					},
					"required": []string{"artifact_id", "title", "alt_text"},
				},
			},
		},
		"required": []string{"answer", "artifacts"},
	}
}

// finalResponseModelOptions ask for the final answer as FinalResponse JSON:
// a Responses model reads the text format, and a ConfiguredModel on Messages
// turns the other option into output_config.format (withCallOptions). Each
// model ignores the option meant for the other.
func finalResponseModelOptions() []model.Option {
	format := responses.ResponseFormatTextConfigParamOfJSONSchema(finalResponseSchemaName, finalResponseSchema())
	format.OfJSONSchema.Strict = param.NewOpt(true)
	return []model.Option{
		agenticopenai.WithResponsesText(&responses.ResponseTextConfigParam{Format: format}),
		model.WrapImplSpecificOptFn(func(o *configuredModelOptions) { o.finalResponse = true }),
	}
}

// finalResponseOutputFormat is the final answer's schema as a Messages
// output_config.format.
func finalResponseOutputFormat() map[string]any {
	return map[string]any{"type": "json_schema", "schema": finalResponseSchema()}
}

func decodeFinalResponse(raw string) (FinalResponse, error) {
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	decoder.DisallowUnknownFields()
	var response FinalResponse
	if err := decoder.Decode(&response); err != nil {
		return FinalResponse{}, fmt.Errorf("decode terminal response: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err != nil {
			return FinalResponse{}, fmt.Errorf("decode terminal response trailer: %w", err)
		}
		return FinalResponse{}, errors.New("decode terminal response: trailing JSON value")
	}
	// response.Answer is decoded by encoding/json, which turns a literal
	// "\u0000" escape the model wrote (e.g. copied from a tool result) into
	// a real NUL byte (U+0000). FinalResponse.Answer becomes TurnResult.Reply
	// verbatim, and every surface that persists it writes to a plain
	// Postgres text column -- ask_messages via the recorder, but also
	// scheduled_report_runs.output (internal/scheduledreport/runner.go) and
	// pagerduty_investigations.output (internal/pagerduty/runner.go) -- all
	// of which reject a NUL byte outright (SQLSTATE 22021). Stripping it here,
	// at the one place every surface decodes the model's structured answer,
	// keeps Reply and the persisted transcript the same text and keeps the
	// answer from being discarded after a full, otherwise-successful run.
	response.Answer = stripNUL(response.Answer)
	if strings.TrimSpace(response.Answer) == "" {
		return FinalResponse{}, errors.New("terminal response answer is required")
	}
	if response.Artifacts == nil {
		return FinalResponse{}, errors.New("terminal response artifacts is required")
	}
	if err := validateArtifactSelectionShape(response.Artifacts); err != nil {
		return FinalResponse{}, err
	}
	return response, nil
}

// decodeFinalResponseMessage reads the final answer from the terminal
// message. With lenient, for a model that was sent no answer format
// (modelregistry.Model.AnswerFormatBlocksTools), a message that is not the
// JSON answer, even in a code fence, is the answer as it stands, with no
// artifacts.
func decodeFinalResponseMessage(msg *schema.AgenticMessage, lenient bool) (FinalResponse, error) {
	if msg == nil {
		return FinalResponse{}, errors.New("terminal assistant message is required")
	}
	var text string
	textBlocks := 0
	for _, block := range msg.ContentBlocks {
		if block == nil || block.AssistantGenText == nil {
			continue
		}
		textBlocks++
		generated := block.AssistantGenText
		if generated.OpenAIExtension != nil && generated.OpenAIExtension.Refusal != nil {
			reason := strings.TrimSpace(generated.OpenAIExtension.Refusal.Reason)
			if reason == "" {
				reason = "unspecified refusal"
			}
			return FinalResponse{}, fmt.Errorf("terminal response refused: %s", reason)
		}
		text = generated.Text
	}
	if textBlocks != 1 {
		return FinalResponse{}, fmt.Errorf("terminal assistant has %d text blocks; want 1", textBlocks)
	}
	if !lenient {
		return decodeFinalResponse(text)
	}
	if response, err := decodeFinalResponse(unfence(text)); err == nil {
		return response, nil
	}
	answer := strings.TrimSpace(stripNUL(text))
	if answer == "" {
		return FinalResponse{}, errors.New("terminal response answer is required")
	}
	return FinalResponse{Answer: answer, Artifacts: []ArtifactSelection{}}, nil
}

// unfence removes a Markdown code fence around the whole of text, which
// models often put around JSON they write themselves.
func unfence(text string) string {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "```") || !strings.HasSuffix(trimmed, "```") || len(trimmed) < 6 {
		return text
	}
	inner := strings.TrimSuffix(trimmed[3:], "```")
	if newline := strings.IndexByte(inner, '\n'); newline >= 0 && !strings.ContainsAny(inner[:newline], "{[") {
		inner = inner[newline+1:]
	}
	return inner
}
