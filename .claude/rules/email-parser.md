---
paths:
  - "infra/recruiter-dashboard/lambda-src/email-parser/**"
---

# Email Parser Lambda

Processes incoming recruiter emails received via SES. Parses raw email, extracts recruiter data via OpenAI, and writes structured records to DynamoDB.

## Pipeline Flow

SES receives email -> stores raw email in S3 (`incoming/`) -> triggers this Lambda -> SES verdict check -> `internal/archive` copies the raw email to `archive/raw/` (skipped for virus; a failed copy fails the invocation) -> SPF/DKIM/spam FAIL stops here -> `internal/parser` parses raw email -> `internal/extractor` calls OpenAI to extract recruiter data (if every attempt fails, the invocation fails so Lambda retries; no row is written) -> `internal/sanitizer` cleans/validates fields -> `internal/db` writes to DynamoDB -> `internal/archive` writes `archive/clean/{id}.json` (only when the DynamoDB row is new, so a retry can't replace it; a failure only logs) -> `internal/tagger` tags S3 object with parse results

## Package Structure (`internal/`)

| Package | Purpose |
|---------|---------|
| `handler` | Lambda handler orchestration |
| `archive` | `archive/raw/` copies and `archive/clean/` records, SSE-KMS (`CleanRecord` format) |
| `backfill` | `cmd/backfill` logic: regenerate `archive/clean/` from `archive/raw/`, `--reconcile` from `incoming/` |
| `parser` | Raw email parsing (MIME) |
| `extractor` | OpenAI-based data extraction |
| `sanitizer` | Field cleaning and validation |
| `db` | DynamoDB write operations |
| `ssm` | Parameter Store client (OpenAI API key) |
| `tagger` | S3 object tagging with results |
| `models` | Shared data types (`email.go`, `extraction.go`) |
| `errors` | Custom error types |

## Entry Point

`cmd/handler/main.go` — Initializes AWS clients on cold start, wires dependencies.

`cmd/backfill/main.go` — Local CLI (never deployed; `make build-lambdas` builds only `cmd/handler`). Prints counts and failing keys, never email content.

## Environment Variables

- `RECRUITER_TABLE` — DynamoDB table name
- `EMAIL_BUCKET` — S3 bucket for incoming emails
- `S3_KEY_PREFIX` — S3 key prefix for emails
- `SSM_OPENAI_KEY_NAME` — Parameter Store path for OpenAI API key
- `ARCHIVE_KMS_KEY_ARN` — Full ARN of the archive KMS key (required; `main.go` exits without it)

## Testing

```bash
cd infra/recruiter-dashboard/lambda-src/email-parser
go test -v -race ./...
```

Test fixtures live in `testdata/` — never modify without explicit instruction.

## Patterns

- Interfaces for all AWS clients (S3, DynamoDB, SSM) for testability
- Custom error types in `internal/errors/` with `%w` wrapping
- Log errors at handler level, not in utility packages
- `context.Context` passed as first parameter throughout
