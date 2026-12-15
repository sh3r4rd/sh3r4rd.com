package extractor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"github.com/sh3r4rd/sh3r4rd.com/infra/recruiter-dashboard/lambda-src/email-parser/internal/models"
)

// mockOpenAIClient implements OpenAIClient for testing.
type mockOpenAIClient struct {
	newFn     func(ctx context.Context, body openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error)
	callCount int
}

func (m *mockOpenAIClient) New(ctx context.Context, body openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error) {
	m.callCount++
	return m.newFn(ctx, body, opts...)
}

func TestExtract_Success(t *testing.T) {
	mock := &mockOpenAIClient{
		newFn: func(ctx context.Context, body openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error) {
			return &openai.ChatCompletion{
				Choices: []openai.ChatCompletionChoice{
					{
						Message: openai.ChatCompletionMessage{
							Content: `{"recruiter_first_name":"Jane","recruiter_last_name":"Smith","recruiter_email":"jane@google.com","company":"Google","job_title":"Staff Software Engineer","phone":"+16502530000","confidence":0.95}`,
						},
						FinishReason: "stop",
					},
				},
			}, nil
		},
	}

	ext := NewExtractor(mock)
	result := ext.Extract(context.Background(), "Test email body")

	if result.RecruiterFirstName != "Jane" {
		t.Errorf("expected RecruiterFirstName=Jane, got %s", result.RecruiterFirstName)
	}
	if result.RecruiterLastName != "Smith" {
		t.Errorf("expected RecruiterLastName=Smith, got %s", result.RecruiterLastName)
	}
	if result.RecruiterEmail != "jane@google.com" {
		t.Errorf("expected RecruiterEmail=jane@google.com, got %s", result.RecruiterEmail)
	}
	if result.Company != "Google" {
		t.Errorf("expected Company=Google, got %s", result.Company)
	}
	if result.JobTitle != "Staff Software Engineer" {
		t.Errorf("expected JobTitle=Staff Software Engineer, got %s", result.JobTitle)
	}
	if result.Confidence != 0.95 {
		t.Errorf("expected Confidence=0.95, got %f", result.Confidence)
	}
	if mock.callCount != 1 {
		t.Errorf("expected 1 API call, got %d", mock.callCount)
	}
}

func TestExtract_RetryThenSuccess(t *testing.T) {
	attempt := 0
	mock := &mockOpenAIClient{
		newFn: func(ctx context.Context, body openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error) {
			attempt++
			if attempt < 3 {
				return nil, fmt.Errorf("rate limited")
			}
			return &openai.ChatCompletion{
				Choices: []openai.ChatCompletionChoice{
					{
						Message: openai.ChatCompletionMessage{
							Content: `{"recruiter_first_name":"Bob","recruiter_last_name":"Test","recruiter_email":"bob@test.com","company":"TestCorp","job_title":"Engineer","phone":"","confidence":0.8}`,
						},
						FinishReason: "stop",
					},
				},
			}, nil
		},
	}

	ext := NewExtractor(mock)
	result := ext.Extract(context.Background(), "Test email")

	if result.RecruiterFirstName != "Bob" {
		t.Errorf("expected RecruiterFirstName=Bob after retry, got %s", result.RecruiterFirstName)
	}
	if mock.callCount != 3 {
		t.Errorf("expected 3 API calls (2 failures + 1 success), got %d", mock.callCount)
	}
}

func TestExtract_RetryExhaustion(t *testing.T) {
	mock := &mockOpenAIClient{
		newFn: func(ctx context.Context, body openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error) {
			return nil, fmt.Errorf("service unavailable")
		},
	}

	ext := NewExtractor(mock)
	result := ext.Extract(context.Background(), "Test email")

	if result.RecruiterFirstName != "Unknown" {
		t.Errorf("expected RecruiterFirstName=Unknown on exhaustion, got %s", result.RecruiterFirstName)
	}
	if result.Confidence != 0.0 {
		t.Errorf("expected Confidence=0.0 on exhaustion, got %f", result.Confidence)
	}
	if mock.callCount != 3 {
		t.Errorf("expected 3 API calls (all failed), got %d", mock.callCount)
	}
}

func TestExtract_NonRetryableFinishReason(t *testing.T) {
	mock := &mockOpenAIClient{
		newFn: func(ctx context.Context, body openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error) {
			return &openai.ChatCompletion{
				Choices: []openai.ChatCompletionChoice{
					{
						Message: openai.ChatCompletionMessage{
							Content: `{"truncated": true`,
						},
						FinishReason: "content_filter",
					},
				},
			}, nil
		},
	}

	ext := NewExtractor(mock)
	result := ext.Extract(context.Background(), "Test email")

	// Should break immediately on content_filter, return Unknown
	if result.RecruiterFirstName != "Unknown" {
		t.Errorf("expected Unknown on content_filter, got %s", result.RecruiterFirstName)
	}
	if mock.callCount != 1 {
		t.Errorf("expected 1 API call (no retry on content_filter), got %d", mock.callCount)
	}
}

func TestExtract_EmptyChoices(t *testing.T) {
	mock := &mockOpenAIClient{
		newFn: func(ctx context.Context, body openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error) {
			return &openai.ChatCompletion{
				Choices: []openai.ChatCompletionChoice{},
			}, nil
		},
	}

	ext := NewExtractor(mock)
	result := ext.Extract(context.Background(), "Test email")

	if result.RecruiterFirstName != "Unknown" {
		t.Errorf("expected Unknown on empty choices, got %s", result.RecruiterFirstName)
	}
}

func TestExtract_InvalidJSON(t *testing.T) {
	mock := &mockOpenAIClient{
		newFn: func(ctx context.Context, body openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error) {
			return &openai.ChatCompletion{
				Choices: []openai.ChatCompletionChoice{
					{
						Message: openai.ChatCompletionMessage{
							Content: `not valid json`,
						},
						FinishReason: "stop",
					},
				},
			}, nil
		},
	}

	ext := NewExtractor(mock)
	result := ext.Extract(context.Background(), "Test email")

	// All 3 attempts should fail parsing, then return Unknown
	if result.RecruiterFirstName != "Unknown" {
		t.Errorf("expected Unknown on invalid JSON, got %s", result.RecruiterFirstName)
	}
	if mock.callCount != 3 {
		t.Errorf("expected 3 API calls (all parse failures), got %d", mock.callCount)
	}
}

// TestExtract_RequestParams pins what every extraction request sends: the model and the
// strict JSON-schema response format. A retired model fails every call with 404
// model_not_found (#160), so a model change should be deliberate and show up here.
func TestExtract_RequestParams(t *testing.T) {
	var got openai.ChatCompletionNewParams
	mock := &mockOpenAIClient{
		newFn: func(ctx context.Context, body openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error) {
			got = body
			return &openai.ChatCompletion{
				Choices: []openai.ChatCompletionChoice{{
					Message:      openai.ChatCompletionMessage{Content: `{"recruiter_first_name":"Jane","recruiter_last_name":"Doe","recruiter_email":"jane@example.com","company":"Acme","job_title":"Engineer","phone":"","confidence":0.8}`},
					FinishReason: "stop",
				}},
			}, nil
		},
	}

	if _, ok := NewExtractor(mock).ExtractWithStatus(context.Background(), "Test email"); !ok {
		t.Fatal("ExtractWithStatus ok = false, want true")
	}

	if got.Model != "gpt-6-luna" {
		t.Errorf("Model = %q, want %q", got.Model, "gpt-6-luna")
	}
	schema := got.ResponseFormat.OfJSONSchema
	if schema == nil {
		t.Fatal("ResponseFormat.OfJSONSchema is nil, want a JSON-schema response format")
	}
	if schema.JSONSchema.Name != "recruiter_extraction" {
		t.Errorf("JSONSchema.Name = %q, want %q", schema.JSONSchema.Name, "recruiter_extraction")
	}
	if !schema.JSONSchema.Strict.Valid() || !schema.JSONSchema.Strict.Value {
		t.Error("JSONSchema.Strict is not true, want strict structured outputs")
	}
	if len(got.Messages) != 2 {
		t.Errorf("len(Messages) = %d, want 2 (system prompt + email body)", len(got.Messages))
	}
}

// TestNewOpenAIClient_BoundsEachAttempt checks the real client against a local server: one
// call sends one request even on a retryable status, and carries the request timeout. Both
// are needed to keep Extract's attempts inside the Lambda timeout.
func TestNewOpenAIClient_BoundsEachAttempt(t *testing.T) {
	var requests atomic.Int32
	var timeoutHeader atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		timeoutHeader.Store(r.Header.Get("X-Stainless-Timeout"))
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	t.Setenv("OPENAI_BASE_URL", server.URL)

	_, err := NewOpenAIClient("test-key").New(context.Background(), openai.ChatCompletionNewParams{Model: modelName})
	if err == nil {
		t.Fatal("err = nil, want the server's 500")
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("requests = %d, want 1 (SDK retries must be off)", got)
	}
	want := fmt.Sprintf("%d", int(requestTimeout.Seconds()))
	if got := timeoutHeader.Load(); got != want {
		t.Errorf("X-Stainless-Timeout = %v, want %q", got, want)
	}
}

func TestExtractWithStatus(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		wantOK bool
	}{
		{name: "usable result", err: nil, wantOK: true},
		{name: "every attempt fails", err: fmt.Errorf("service unavailable"), wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockOpenAIClient{
				newFn: func(ctx context.Context, body openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error) {
					if tt.err != nil {
						return nil, tt.err
					}
					return &openai.ChatCompletion{
						Choices: []openai.ChatCompletionChoice{{
							Message:      openai.ChatCompletionMessage{Content: `{"recruiter_first_name":"Jane","recruiter_last_name":"Doe","recruiter_email":"jane@example.com","company":"Acme","job_title":"Engineer","phone":"","confidence":0.8}`},
							FinishReason: "stop",
						}},
					}, nil
				},
			}

			result, ok := NewExtractor(mock).ExtractWithStatus(context.Background(), "Test email")
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok && result != models.UnknownResult() {
				t.Errorf("failed extraction = %+v, want the Unknown result", result)
			}
		})
	}
}
