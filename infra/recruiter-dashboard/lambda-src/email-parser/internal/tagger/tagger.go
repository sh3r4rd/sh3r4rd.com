package tagger

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const maxTagValueLen = 256

// S3Client defines the interface for S3 tagging operations (enables testing with mocks).
type S3Client interface {
	PutObjectTagging(ctx context.Context, params *s3.PutObjectTaggingInput, optFns ...func(*s3.Options)) (*s3.PutObjectTaggingOutput, error)
}

// Tagger applies parse status tags to S3 objects.
type Tagger struct {
	client S3Client
}

// NewTagger creates a new S3 object tagger.
func NewTagger(client S3Client) *Tagger {
	return &Tagger{client: client}
}

// TagResult holds the metadata to tag on an S3 object after parsing.
type TagResult struct {
	Status      string  // "success", "partial", or "failed"
	Company     string  // Extracted company name
	Sender      string  // Recruiter email address
	Confidence  float64 // Extraction confidence score
	ErrorReason string  // Error description (only on failure)

	// ReceivedAt is the received_at sort key a successful run would write, in RFC 3339.
	// Set only when extraction failed and no row holds it (#162).
	ReceivedAt string
}

// TagObject applies parse result tags to the specified S3 object.
// Tagging failures are logged but do not return an error.
func (t *Tagger) TagObject(ctx context.Context, bucket, key string, result TagResult) {
	tags := []types.Tag{
		{Key: aws.String("parse-status"), Value: aws.String(tagValue(result.Status))},
		{Key: aws.String("company"), Value: aws.String(tagValue(result.Company))},
		{Key: aws.String("sender"), Value: aws.String(tagValue(result.Sender))},
		{Key: aws.String("confidence"), Value: aws.String(tagValue(fmt.Sprintf("%.2f", result.Confidence)))},
		{Key: aws.String("parsed-at"), Value: aws.String(tagValue(time.Now().UTC().Format(time.RFC3339)))},
	}

	if result.ErrorReason != "" {
		tags = append(tags, types.Tag{
			Key:   aws.String("error-reason"),
			Value: aws.String(tagValue(result.ErrorReason)),
		})
	}

	if result.ReceivedAt != "" {
		tags = append(tags, types.Tag{
			Key:   aws.String("received-at"),
			Value: aws.String(tagValue(result.ReceivedAt)),
		})
	}

	_, err := t.client.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
		Tagging: &types.Tagging{
			TagSet: tags,
		},
	})
	if err != nil {
		log.Printf("WARNING: failed to tag S3 object s3://%s/%s: %v", bucket, key, err)
	}
}

// tagValue makes s safe to use as an S3 tag value. S3 rejects the whole tag set if one
// value has a character it doesn't allow, such as the comma in "Acme, Inc." (InvalidTag),
// so each run of disallowed characters and whitespace becomes one space.
func tagValue(s string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || strings.ContainsRune("+-=._:/@", r) {
			return r
		}
		return ' '
	}, s)
	return truncate(strings.Join(strings.Fields(cleaned), " "))
}

// truncate limits a string to the S3 tag value maximum length (256 characters).
func truncate(s string) string {
	runes := []rune(s)
	if len(runes) <= maxTagValueLen {
		return s
	}
	return string(runes[:maxTagValueLen])
}
