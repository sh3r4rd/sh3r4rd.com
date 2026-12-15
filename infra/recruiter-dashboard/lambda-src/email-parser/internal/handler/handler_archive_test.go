package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"github.com/sh3r4rd/sh3r4rd.com/infra/recruiter-dashboard/lambda-src/email-parser/internal/archive"
	"github.com/sh3r4rd/sh3r4rd.com/infra/recruiter-dashboard/lambda-src/email-parser/internal/db"
	perrors "github.com/sh3r4rd/sh3r4rd.com/infra/recruiter-dashboard/lambda-src/email-parser/internal/errors"
	"github.com/sh3r4rd/sh3r4rd.com/infra/recruiter-dashboard/lambda-src/email-parser/internal/extractor"
	localssm "github.com/sh3r4rd/sh3r4rd.com/infra/recruiter-dashboard/lambda-src/email-parser/internal/ssm"
	"github.com/sh3r4rd/sh3r4rd.com/infra/recruiter-dashboard/lambda-src/email-parser/internal/tagger"
)

const archiveTestOpenAIResp = `{"recruiter_first_name":"Test","recruiter_last_name":"Recruiter","recruiter_email":"test@test.com","company":"TestCorp","job_title":"Engineer","phone":"","confidence":0.9}`

const archiveTestEmail = "From: test@test.com\r\nTo: me@test.com\r\nSubject: Test\r\nDate: Mon, 03 Mar 2026 10:00:00 +0000\r\n\r\nHello, this is a test email."

// archiveHarness records the order of AWS calls made while processing an event, so
// tests can assert what ran, what didn't, and in which order.
type archiveHarness struct {
	calls []string // e.g. "copy archive/raw/x", "get incoming/x", "put archive/clean/x.json", "dynamo", "openai", "tag incoming/x"

	copyErr error // returned by CopyObject when set
	putErr  error // returned by PutObject when set

	// copyErrFor limits copyErr to one destination key; empty means every copy fails.
	copyErrFor string

	duplicate    bool   // PutItem fails its condition, as when the row already exists
	openAIErr    error  // returned by every OpenAI call when set
	openAIHangs  bool   // every OpenAI call blocks until its context ends
	finishReason string // finish_reason of every OpenAI response; empty means "stop"
	ssmErr       error  // when set, the handler starts with no extractor and SSM fails

	receivedAts []string // received_at of every DynamoDB PutItem, in order

	lastCopy *s3.CopyObjectInput
	cleanDoc []byte
	lastTags map[string]string
	tagCtx   error // the context's error when the object was last tagged
}

func (h *archiveHarness) count(prefix string) int {
	n := 0
	for _, c := range h.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (h *archiveHarness) indexOf(prefix string) int {
	for i, c := range h.calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func newArchiveTestHandler(t *testing.T, hns *archiveHarness, emailBody string) *Handler {
	t.Helper()
	t.Setenv("EMAIL_BUCKET", "test-bucket")
	t.Setenv("S3_KEY_PREFIX", "incoming")
	t.Setenv("SSM_OPENAI_KEY_NAME", "/test/openai-key")

	s3Read := &mockS3ReadClient{
		getObjectFn: func(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
			hns.calls = append(hns.calls, "get "+aws.ToString(params.Key))
			return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader(emailBody))}, nil
		},
	}
	s3Tag := &mockS3TagClient{
		putObjectTaggingFn: func(ctx context.Context, params *s3.PutObjectTaggingInput, optFns ...func(*s3.Options)) (*s3.PutObjectTaggingOutput, error) {
			hns.calls = append(hns.calls, "tag "+aws.ToString(params.Key))
			hns.tagCtx = ctx.Err()
			hns.lastTags = map[string]string{}
			for _, tag := range params.Tagging.TagSet {
				hns.lastTags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
			}
			return &s3.PutObjectTaggingOutput{}, nil
		},
	}
	s3Archive := &mockS3ArchiveClient{
		copyObjectFn: func(ctx context.Context, params *s3.CopyObjectInput, optFns ...func(*s3.Options)) (*s3.CopyObjectOutput, error) {
			key := aws.ToString(params.Key)
			hns.calls = append(hns.calls, "copy "+key)
			hns.lastCopy = params
			if hns.copyErr != nil && (hns.copyErrFor == "" || hns.copyErrFor == key) {
				return nil, hns.copyErr
			}
			return &s3.CopyObjectOutput{}, nil
		},
		putObjectFn: func(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
			hns.calls = append(hns.calls, "put "+aws.ToString(params.Key))
			body, err := io.ReadAll(params.Body)
			if err != nil {
				return nil, err
			}
			hns.cleanDoc = body
			if hns.putErr != nil {
				return nil, hns.putErr
			}
			return &s3.PutObjectOutput{}, nil
		},
	}
	dynamo := &mockDynamoDBClient{
		putItemFn: func(ctx context.Context, params *dynamodb.PutItemInput, optFns ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
			hns.calls = append(hns.calls, "dynamo")
			if v, ok := params.Item["received_at"].(*dbtypes.AttributeValueMemberS); ok {
				hns.receivedAts = append(hns.receivedAts, v.Value)
			}
			if hns.duplicate {
				return nil, &dbtypes.ConditionalCheckFailedException{Message: aws.String("The conditional request failed")}
			}
			return &dynamodb.PutItemOutput{}, nil
		},
	}
	openaiMock := &mockOpenAIClient{
		newFn: func(ctx context.Context, body openai.ChatCompletionNewParams, opts ...option.RequestOption) (*openai.ChatCompletion, error) {
			hns.calls = append(hns.calls, "openai")
			if hns.openAIHangs {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if hns.openAIErr != nil {
				return nil, hns.openAIErr
			}
			finishReason := hns.finishReason
			if finishReason == "" {
				finishReason = "stop"
			}
			return &openai.ChatCompletion{
				Choices: []openai.ChatCompletionChoice{{
					Message:      openai.ChatCompletionMessage{Content: archiveTestOpenAIResp},
					FinishReason: finishReason,
				}},
			}, nil
		},
	}

	h := NewHandler(
		s3Read,
		db.NewStore(dynamo, "test-table"),
		tagger.NewTagger(s3Tag),
		localssm.NewParameterFetcher(&mockSSMClient{
			getParameterFn: func(ctx context.Context, params *ssm.GetParameterInput, optFns ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
				hns.calls = append(hns.calls, "ssm")
				return nil, hns.ssmErr
			},
		}),
		archive.NewArchiver(s3Archive, testArchiveKMSKeyARN),
	)
	if hns.ssmErr == nil {
		h.extractor = extractor.NewExtractor(openaiMock)
	}
	return h
}

func TestHandleSESEvent_ArchiveByVerdict(t *testing.T) {
	tests := []struct {
		name         string
		spf          string
		dkim         string
		spam         string
		virus        string
		wantCopy     bool
		wantParse    bool
		wantRejected int
		wantSuccess  int
	}{
		{"all pass: archived and parsed", "PASS", "PASS", "PASS", "PASS", true, true, 0, 1},
		{"gray verdicts are not failures", "GRAY", "GRAY", "PASS", "PASS", true, true, 0, 1},
		{"spf fail: archived, not parsed", "FAIL", "PASS", "PASS", "PASS", true, false, 1, 0},
		{"dkim fail: archived, not parsed", "PASS", "FAIL", "PASS", "PASS", true, false, 1, 0},
		{"spam fail: archived, not parsed", "PASS", "PASS", "FAIL", "PASS", true, false, 1, 0},
		{"lowercase fail still rejects", "PASS", "PASS", "fail", "PASS", true, false, 1, 0},
		{"virus fail: not archived", "PASS", "PASS", "PASS", "FAIL", false, false, 1, 0},
		{"virus and spam fail: not archived", "PASS", "PASS", "FAIL", "FAIL", false, false, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hns := &archiveHarness{}
			h := newArchiveTestHandler(t, hns, archiveTestEmail)
			event := newTestSESEvent("verdict-msg")
			r := &event.Records[0].SES.Receipt
			r.SPFVerdict.Status, r.DKIMVerdict.Status, r.SpamVerdict.Status, r.VirusVerdict.Status = tt.spf, tt.dkim, tt.spam, tt.virus

			summary, err := h.HandleSESEvent(context.Background(), event)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := hns.count("copy archive/raw/verdict-msg") == 1; got != tt.wantCopy {
				t.Errorf("raw copied = %v, want %v (calls %v)", got, tt.wantCopy, hns.calls)
			}
			parsed := hns.count("get ") > 0 || hns.count("openai") > 0 || hns.count("put ") > 0 || hns.count("dynamo") > 0
			if parsed != tt.wantParse {
				t.Errorf("parsed = %v, want %v (calls %v)", parsed, tt.wantParse, hns.calls)
			}
			if summary.Rejected != tt.wantRejected || summary.Success != tt.wantSuccess {
				t.Errorf("summary = %+v, want rejected=%d success=%d", summary, tt.wantRejected, tt.wantSuccess)
			}
		})
	}
}

func TestHandleSESEvent_RawCopyRunsBeforeParsing(t *testing.T) {
	hns := &archiveHarness{}
	h := newArchiveTestHandler(t, hns, archiveTestEmail)

	if _, err := h.HandleSESEvent(context.Background(), newTestSESEvent("order-msg")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []string{
		"copy archive/raw/order-msg",
		"get incoming/order-msg",
		"openai",
		"dynamo",
		"put archive/clean/order-msg.json",
		"tag incoming/order-msg",
	}
	if strings.Join(hns.calls, "|") != strings.Join(want, "|") {
		t.Errorf("call order =\n  %v\nwant\n  %v", hns.calls, want)
	}

	in := hns.lastCopy
	if aws.ToString(in.CopySource) != "test-bucket/incoming/order-msg" {
		t.Errorf("CopySource = %q", aws.ToString(in.CopySource))
	}
	if in.TaggingDirective != types.TaggingDirectiveReplace || in.Tagging != nil {
		t.Errorf("copy must carry no tags: directive=%q tagging=%v", in.TaggingDirective, in.Tagging)
	}
	if in.ServerSideEncryption != types.ServerSideEncryptionAwsKms || aws.ToString(in.SSEKMSKeyId) != testArchiveKMSKeyARN {
		t.Errorf("copy must use SSE-KMS with the archive key: %q %q", in.ServerSideEncryption, aws.ToString(in.SSEKMSKeyId))
	}
}

func TestHandleSESEvent_RawCopyFailureFailsInvocation(t *testing.T) {
	copyErr := errors.New("AccessDenied: simulated")
	hns := &archiveHarness{copyErr: copyErr}
	h := newArchiveTestHandler(t, hns, archiveTestEmail)

	summary, err := h.HandleSESEvent(context.Background(), newTestSESEvent("copy-fail-msg"))
	if err == nil {
		t.Fatal("expected an error so Lambda retries the invocation")
	}
	if !errors.Is(err, copyErr) {
		t.Errorf("error %v does not wrap the S3 error", err)
	}
	if !strings.Contains(err.Error(), "copy-fail-msg") {
		t.Errorf("error %q should name the message id", err)
	}
	if summary.Failed != 1 || summary.Success != 0 {
		t.Errorf("summary = %+v, want failed=1", summary)
	}
	for _, step := range []string{"get ", "openai", "put ", "dynamo", "tag "} {
		if hns.count(step) != 0 {
			t.Errorf("%q ran after a failed raw copy (calls %v)", step, hns.calls)
		}
	}
}

func TestHandleSESEvent_RawCopyFailureOnRejectedEmailFailsInvocation(t *testing.T) {
	hns := &archiveHarness{copyErr: errors.New("AccessDenied: simulated")}
	h := newArchiveTestHandler(t, hns, archiveTestEmail)
	event := newTestSESEvent("spam-copy-fail")
	event.Records[0].SES.Receipt.SpamVerdict.Status = "FAIL"

	summary, err := h.HandleSESEvent(context.Background(), event)
	if err == nil {
		t.Fatal("expected an error: spam is archived, so a failed copy must be retried")
	}
	if summary.Failed != 1 || summary.Rejected != 0 {
		t.Errorf("summary = %+v, want failed=1 rejected=0", summary)
	}
}

func TestHandleSESEvent_CleanWriteFailureDoesNotFailParse(t *testing.T) {
	hns := &archiveHarness{putErr: errors.New("AccessDenied: simulated")}
	h := newArchiveTestHandler(t, hns, archiveTestEmail)

	summary, err := h.HandleSESEvent(context.Background(), newTestSESEvent("clean-fail-msg"))
	if err != nil {
		t.Fatalf("a clean write failure must not fail the invocation: %v", err)
	}
	if summary.Success != 1 || summary.Failed != 0 {
		t.Errorf("summary = %+v, want success=1", summary)
	}
	if hns.count("copy archive/raw/clean-fail-msg") != 1 {
		t.Error("the raw copy should exist so the backfill can regenerate the record")
	}
	if hns.count("dynamo") != 1 {
		t.Error("the DynamoDB write should still happen")
	}
	if hns.lastTags["parse-status"] != "success" {
		t.Errorf("parse-status tag = %q, want success", hns.lastTags["parse-status"])
	}
}

func TestHandleSESEvent_CleanRecordContents(t *testing.T) {
	fixture, err := os.ReadFile("../../testdata/gmail_forward.eml")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	hns := &archiveHarness{}
	h := newArchiveTestHandler(t, hns, string(fixture))

	if _, err := h.HandleSESEvent(context.Background(), newTestSESEvent("forwarded-msg")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var rec archive.CleanRecord
	if err := json.Unmarshal(hns.cleanDoc, &rec); err != nil {
		t.Fatalf("clean record is not valid JSON: %v", err)
	}
	if rec.MessageID != "forwarded-msg" || rec.RawKey != "archive/raw/forwarded-msg" {
		t.Errorf("ids = %q / %q", rec.MessageID, rec.RawKey)
	}
	if rec.SchemaVersion != archive.SchemaVersion || rec.ParserVersion != archive.ParserVersion {
		t.Errorf("versions = %d / %q", rec.SchemaVersion, rec.ParserVersion)
	}
	if !rec.IsForwarded {
		t.Error("IsForwarded should be true for the Gmail forward fixture")
	}
	if strings.TrimSpace(rec.Body) == "" || rec.Headers.From == "" {
		t.Errorf("body/headers missing: from=%q body=%d bytes", rec.Headers.From, len(rec.Body))
	}
	if rec.ExtractionSource != archive.ExtractionSourceLive || rec.Extraction == nil {
		t.Fatalf("extraction = %+v (%q), want the live extraction", rec.Extraction, rec.ExtractionSource)
	}
	if rec.Extraction.Company != "TestCorp" || rec.Extraction.Confidence != 0.9 {
		t.Errorf("extraction = %+v", rec.Extraction)
	}
}

func TestHandleSESEvent_FatalErrorStillProcessesOtherRecords(t *testing.T) {
	hns := &archiveHarness{copyErr: errors.New("AccessDenied: simulated"), copyErrFor: "archive/raw/msg-bad"}
	h := newArchiveTestHandler(t, hns, archiveTestEmail)

	pass := events.SimpleEmailReceipt{
		SPFVerdict:   events.SimpleEmailVerdict{Status: "PASS"},
		DKIMVerdict:  events.SimpleEmailVerdict{Status: "PASS"},
		SpamVerdict:  events.SimpleEmailVerdict{Status: "PASS"},
		VirusVerdict: events.SimpleEmailVerdict{Status: "PASS"},
	}
	event := events.SimpleEmailEvent{Records: []events.SimpleEmailRecord{
		{SES: events.SimpleEmailService{Mail: events.SimpleEmailMessage{MessageID: "msg-bad"}, Receipt: pass}},
		{SES: events.SimpleEmailService{Mail: events.SimpleEmailMessage{MessageID: "msg-good"}, Receipt: pass}},
	}}

	summary, err := h.HandleSESEvent(context.Background(), event)
	if err == nil || !strings.Contains(err.Error(), "msg-bad") {
		t.Fatalf("error = %v, want one naming msg-bad", err)
	}
	if summary.Failed != 1 || summary.Success != 1 {
		t.Errorf("summary = %+v, want failed=1 success=1", summary)
	}
	if hns.count("put archive/clean/msg-good.json") != 1 {
		t.Errorf("msg-good should still be processed (calls %v)", hns.calls)
	}
}

func TestHandleSESEvent_DuplicateDoesNotOverwriteCleanRecord(t *testing.T) {
	hns := &archiveHarness{duplicate: true}
	h := newArchiveTestHandler(t, hns, archiveTestEmail)

	summary, err := h.HandleSESEvent(context.Background(), newTestSESEvent("dup-msg"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if summary.Duplicate != 1 {
		t.Errorf("summary = %+v, want duplicate=1", summary)
	}
	if hns.count("put archive/clean/") != 0 {
		t.Errorf("a duplicate must not rewrite the clean record (calls %v)", hns.calls)
	}
}

func TestHandleSESEvent_RetryWithoutDateKeepsReceivedAt(t *testing.T) {
	const noDateEmail = "From: test@test.com\r\nTo: me@test.com\r\nSubject: Test\r\n\r\nHello, this is a test email."
	sesTime := time.Date(2026, 3, 3, 10, 0, 0, 0, time.UTC)

	hns := &archiveHarness{}
	h := newArchiveTestHandler(t, hns, noDateEmail)
	event := newTestSESEvent("no-date-msg")
	event.Records[0].SES.Mail.Timestamp = sesTime

	// The same event delivered twice, as on a Lambda retry.
	for i := 0; i < 2; i++ {
		if _, err := h.HandleSESEvent(context.Background(), event); err != nil {
			t.Fatalf("delivery %d: unexpected error: %v", i+1, err)
		}
	}

	if len(hns.receivedAts) != 2 {
		t.Fatalf("got %d DynamoDB writes, want 2 (calls %v)", len(hns.receivedAts), hns.calls)
	}
	if hns.receivedAts[0] != hns.receivedAts[1] {
		t.Errorf("received_at differs between deliveries (%q, %q): a retry would get a new row and replace the clean record",
			hns.receivedAts[0], hns.receivedAts[1])
	}
	if want := sesTime.Format(time.RFC3339); !strings.HasPrefix(hns.receivedAts[0], want[:19]) {
		t.Errorf("received_at = %q, want the SES timestamp %s", hns.receivedAts[0], want)
	}
}

func TestReceivedAtFor(t *testing.T) {
	date := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	sesTime := time.Date(2026, 3, 3, 10, 0, 0, 0, time.FixedZone("x", 3600))

	tests := []struct {
		name    string
		date    time.Time
		sesTime time.Time
		want    time.Time
	}{
		{"Date header wins", date, sesTime, date},
		{"no Date: SES timestamp, in UTC", time.Time{}, sesTime, sesTime.UTC()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := receivedAtFor(tt.date, tt.sesTime)
			if !got.Equal(tt.want) || got.Location() != tt.want.Location() {
				t.Errorf("receivedAtFor = %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("neither: now", func(t *testing.T) {
		before := time.Now().UTC()
		got := receivedAtFor(time.Time{}, time.Time{})
		if got.Before(before) || got.After(time.Now().UTC()) {
			t.Errorf("receivedAtFor = %v, want about now", got)
		}
	})
}

// TestHandleSESEvent_ExtractionFailureFailsInvocation covers #162: when OpenAI never
// returns a usable extraction, the handler must fail the invocation (so Lambda retries and
// the email-parser-errors alarm fires) and must not write the all-"Unknown" fallback to
// DynamoDB or archive/clean/. The raw copy still runs first, so nothing is lost.
func TestHandleSESEvent_ExtractionFailureFailsInvocation(t *testing.T) {
	const messageID = "extract-fail-msg"

	tests := []struct {
		name            string
		openAIErr       error
		finishReason    string
		wantOpenAICalls int
		wantErr         bool
	}{
		{
			name:            "every attempt returns an error",
			openAIErr:       errors.New("404 model_not_found: simulated"),
			wantOpenAICalls: 3,
			wantErr:         true,
		},
		{
			name:            "non-retryable finish reason",
			finishReason:    "content_filter",
			wantOpenAICalls: 1,
			wantErr:         true,
		},
		{
			name:            "extraction succeeds",
			wantOpenAICalls: 1,
			wantErr:         false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hns := &archiveHarness{openAIErr: tt.openAIErr, finishReason: tt.finishReason}
			h := newArchiveTestHandler(t, hns, archiveTestEmail)

			var logs bytes.Buffer
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			summary, err := h.HandleSESEvent(context.Background(), newTestSESEvent(messageID))

			if got := hns.count("openai"); got != tt.wantOpenAICalls {
				t.Errorf("OpenAI calls = %d, want %d", got, tt.wantOpenAICalls)
			}
			if hns.count("copy archive/raw/"+messageID) != 1 {
				t.Errorf("the raw copy must run whatever extraction does (calls %v)", hns.calls)
			}

			if !tt.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if summary.Success != 1 || summary.Failed != 0 {
					t.Errorf("summary = %+v, want Success=1 Failed=0", summary)
				}
				if v, ok := hns.lastTags["received-at"]; ok {
					t.Errorf("received-at = %q, want no such tag when the row holds the value", v)
				}
				if hns.count("dynamo") != 1 || hns.count("put archive/clean/"+messageID+".json") != 1 {
					t.Errorf("a successful extraction must write the row and the clean record (calls %v)", hns.calls)
				}
				return
			}

			if err == nil {
				t.Fatal("err = nil, want an error so Lambda retries the invocation")
			}
			var extractionErr *perrors.ExtractionError
			if !errors.As(err, &extractionErr) {
				t.Errorf("err = %v (%T), want it to wrap *errors.ExtractionError", err, err)
			}
			if summary.Failed != 1 || summary.Success != 0 {
				t.Errorf("summary = %+v, want Failed=1 Success=0", summary)
			}
			if hns.count("dynamo") != 0 {
				t.Errorf("the Unknown fallback must not be written to DynamoDB (calls %v)", hns.calls)
			}
			if hns.count("put ") != 0 {
				t.Errorf("no archive/clean/ record may be written for a failed extraction (calls %v)", hns.calls)
			}
			if hns.lastTags["parse-status"] != "failed" || hns.lastTags["error-reason"] != "extraction_failed" {
				t.Errorf("tags = %v, want parse-status=failed error-reason=extraction_failed", hns.lastTags)
			}
			// The operator reprocesses with this exact value (scripts/reprocess-emails.sh
			// --received-at), so it must be the sort key a successful run would write: the
			// test email's Date header. The tag keeps it after the logs expire.
			if got := hns.lastTags["received-at"]; got != "2026-03-03T10:00:00Z" {
				t.Errorf("received-at tag = %q, want 2026-03-03T10:00:00Z", got)
			}
			wantLog := "extraction failed for email " + messageID + " (received_at=2026-03-03T10:00:00Z)"
			if !strings.Contains(logs.String(), wantLog) {
				t.Errorf("log does not contain %q:\n%s", wantLog, logs.String())
			}
		})
	}
}

// TestHandleSESEvent_HungExtractionStillRecorded: when OpenAI hangs until the Lambda is
// nearly out of time, extraction must stop early enough to log and tag the failure.
func TestHandleSESEvent_HungExtractionStillRecorded(t *testing.T) {
	const messageID = "extract-hang-msg"
	hns := &archiveHarness{openAIHangs: true}
	h := newArchiveTestHandler(t, hns, archiveTestEmail)

	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	ctx, cancel := context.WithTimeout(context.Background(), extractionReserve+100*time.Millisecond)
	defer cancel()
	_, err := h.HandleSESEvent(ctx, newTestSESEvent(messageID))

	var extractionErr *perrors.ExtractionError
	if !errors.As(err, &extractionErr) {
		t.Errorf("err = %v (%T), want it to wrap *errors.ExtractionError", err, err)
	}
	if ctx.Err() != nil {
		t.Error("the invocation's deadline passed before the failure was handled")
	}
	if hns.count("tag ") != 1 || hns.tagCtx != nil {
		t.Errorf("tag calls = %d with context error %v, want 1 on a live context", hns.count("tag "), hns.tagCtx)
	}
	if hns.lastTags["parse-status"] != "failed" || hns.lastTags["received-at"] == "" {
		t.Errorf("tags = %v, want parse-status=failed and a received-at", hns.lastTags)
	}
	if !strings.Contains(logs.String(), "extraction failed for email "+messageID) {
		t.Errorf("the failure was not logged:\n%s", logs.String())
	}
	if hns.count("dynamo") != 0 {
		t.Errorf("no row may be written (calls %v)", hns.calls)
	}
}

func TestHandleSESEvent_SSMFailureStillArchivesRaw(t *testing.T) {
	tests := []struct {
		name         string
		spam         string
		wantErr      bool
		wantRejected int
		wantFailed   int
	}{
		{name: "rejected email needs no key", spam: "FAIL", wantErr: false, wantRejected: 1},
		{name: "passing email fails after the copy", spam: "PASS", wantErr: true, wantFailed: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ssmErr := errors.New("ThrottlingException: simulated")
			hns := &archiveHarness{ssmErr: ssmErr}
			h := newArchiveTestHandler(t, hns, archiveTestEmail)
			event := newTestSESEvent("ssm-fail-msg")
			event.Records[0].SES.Receipt.SpamVerdict.Status = tt.spam

			summary, err := h.HandleSESEvent(context.Background(), event)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ssmErr) {
				t.Errorf("error %v does not wrap the SSM error", err)
			}
			if hns.count("copy archive/raw/ssm-fail-msg") != 1 {
				t.Errorf("the raw copy must run before the key lookup (calls %v)", hns.calls)
			}
			if summary.Rejected != tt.wantRejected || summary.Failed != tt.wantFailed {
				t.Errorf("summary = %+v", summary)
			}
			for _, step := range []string{"openai", "dynamo", "put "} {
				if hns.count(step) != 0 {
					t.Errorf("%q ran without an extractor (calls %v)", step, hns.calls)
				}
			}
		})
	}
}
