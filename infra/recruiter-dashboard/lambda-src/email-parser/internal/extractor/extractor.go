package extractor

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"math/rand/v2"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"github.com/sh3r4rd/sh3r4rd.com/infra/recruiter-dashboard/lambda-src/email-parser/internal/models"
)

const (
	// modelName is the OpenAI model used for extraction. OpenAI shut down the previous
	// model, gpt-5-nano, on 2026-12-11; calls to it return 404 model_not_found (#160).
	modelName   = "gpt-6-luna"
	maxRetries  = 3
	baseBackoff = 500 * time.Millisecond

	// requestTimeout caps one attempt. Every attempt timing out plus the longest backoff
	// takes about 26s (3 x 8s + 2.25s), inside the Lambda's 30s timeout. gpt-6-luna
	// answered a short email in 1.1-2.5s when this was set (#160).
	requestTimeout = 8 * time.Second
)

var systemPrompt = `You are a data extraction assistant. Extract the following fields from the recruiter email body text provided. If a field cannot be determined, use "Unknown". Set confidence between 0.0 and 1.0 based on how certain you are about the extraction accuracy.

Extract:
- recruiter_first_name: The first name of the recruiter who sent the email
- recruiter_last_name: The last name of the recruiter who sent the email
- recruiter_email: The email address of the recruiter
- company: The company the recruiter works for or is recruiting for
- job_title: The job title or position being discussed
- phone: The recruiter's phone number (if present)
- confidence: Your confidence in the overall extraction accuracy (0.0-1.0)`

// extractionSchema defines the structured output JSON schema for OpenAI.
var extractionSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"recruiter_first_name": map[string]any{"type": "string"},
		"recruiter_last_name":  map[string]any{"type": "string"},
		"recruiter_email":      map[string]any{"type": "string"},
		"company":              map[string]any{"type": "string"},
		"job_title":            map[string]any{"type": "string"},
		"phone":                map[string]any{"type": "string"},
		"confidence":           map[string]any{"type": "number"},
	},
	"required":             []string{"recruiter_first_name", "recruiter_last_name", "recruiter_email", "company", "job_title", "phone", "confidence"},
	"additionalProperties": false,
}

// OpenAIClient defines the interface for OpenAI chat completion calls (enables testing with mocks).
type OpenAIClient interface {
	New(ctx context.Context, body openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error)
}

// Extractor handles recruiter data extraction using OpenAI structured outputs.
type Extractor struct {
	client OpenAIClient
}

// NewExtractor creates an Extractor with the given OpenAI client.
func NewExtractor(client OpenAIClient) *Extractor {
	return &Extractor{client: client}
}

// NewOpenAIClient creates an OpenAI client configured with the given API key. Each request
// is capped at requestTimeout, and the SDK's own retries (2 by default) are off: Extract
// already retries, and hidden retries would multiply the time one attempt can take.
func NewOpenAIClient(apiKey string) OpenAIClient {
	client := openai.NewClient(
		option.WithAPIKey(apiKey),
		option.WithRequestTimeout(requestTimeout),
		option.WithMaxRetries(0),
	)
	return &client.Chat.Completions
}

// Extract sends sanitized email body text to OpenAI and returns the extracted recruiter data.
// Retries up to 3 times with exponential backoff + jitter on transient failures.
// On retry exhaustion, returns an ExtractionResult with all fields set to "Unknown".
func (e *Extractor) Extract(ctx context.Context, emailBody string) models.ExtractionResult {
	result, _ := e.ExtractWithStatus(ctx, emailBody)
	return result
}

// ExtractWithStatus is Extract, but also reports whether OpenAI returned a usable result.
// ok is false when every attempt failed (or a non-retryable finish reason ended them) and
// the result is the all-"Unknown" fallback rather than a real extraction.
func (e *Extractor) ExtractWithStatus(ctx context.Context, emailBody string) (models.ExtractionResult, bool) {
	params := openai.ChatCompletionNewParams{
		Model: modelName,
		Messages: []openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage(systemPrompt),
			openai.UserMessage(emailBody),
		},
		ResponseFormat: openai.ChatCompletionNewParamsResponseFormatUnion{
			OfJSONSchema: &openai.ResponseFormatJSONSchemaParam{
				JSONSchema: openai.ResponseFormatJSONSchemaJSONSchemaParam{
					Name:   "recruiter_extraction",
					Strict: openai.Bool(true),
					Schema: extractionSchema,
				},
			},
		},
	}

retry:
	for attempt := range maxRetries {
		completion, err := e.client.New(ctx, params)
		if err != nil {
			log.Printf("OpenAI API attempt %d/%d failed: %v", attempt+1, maxRetries, err)
			sleepBackoff(ctx, attempt)
			continue
		}

		if len(completion.Choices) == 0 {
			log.Printf("OpenAI API attempt %d/%d: no choices returned", attempt+1, maxRetries)
			sleepBackoff(ctx, attempt)
			continue
		}

		choice := completion.Choices[0]

		// Handle finish reasons: "stop" and empty are success, "length" is
		// retryable (output truncated), everything else is non-retryable.
		finishReason := string(choice.FinishReason)
		switch finishReason {
		case "", "stop":
			// Proceed with parsing the response.
		case "length":
			log.Printf("OpenAI API attempt %d/%d: finish_reason %q, retrying", attempt+1, maxRetries, finishReason)
			sleepBackoff(ctx, attempt)
			continue
		default:
			log.Printf("OpenAI API attempt %d/%d: non-retryable finish_reason %q", attempt+1, maxRetries, finishReason)
			break retry
		}

		content := choice.Message.Content
		var extracted models.ExtractionResult
		if err := json.Unmarshal([]byte(content), &extracted); err != nil {
			log.Printf("OpenAI API attempt %d/%d: failed to parse response: %v", attempt+1, maxRetries, err)
			sleepBackoff(ctx, attempt)
			continue
		}

		return extracted, true
	}

	log.Printf("OpenAI API: all %d attempts exhausted, returning Unknown result", maxRetries)
	return models.UnknownResult(), false
}

// sleepBackoff applies exponential backoff with jitter before the next retry attempt.
// Returns early if the context is cancelled or its deadline expires.
func sleepBackoff(ctx context.Context, attempt int) {
	if attempt >= maxRetries-1 {
		return // No sleep after last attempt
	}
	backoff := time.Duration(math.Pow(2, float64(attempt))) * baseBackoff
	jitter := time.Duration(rand.Int64N(int64(backoff / 2)))
	timer := time.NewTimer(backoff + jitter)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
		return
	}
}

// ExtractWithKey creates a temporary OpenAI client with the given API key and extracts data.
func ExtractWithKey(ctx context.Context, apiKey, emailBody string) models.ExtractionResult {
	client := NewOpenAIClient(apiKey)
	ext := NewExtractor(client)
	return ext.Extract(ctx, emailBody)
}
