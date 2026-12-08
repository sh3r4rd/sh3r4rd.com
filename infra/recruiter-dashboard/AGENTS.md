# AGENTS.md — Recruiter Dashboard Infrastructure

Subdirectory instructions for Codex CLI when working in `infra/recruiter-dashboard/`.
These supplement the root [AGENTS.md](../../AGENTS.md).

## Quick Reference

```bash
# Go tests — email-parser
cd lambda-src/email-parser && go test -v -race ./...
cd lambda-src/email-parser && go vet ./...

# Go tests — api-handler
cd lambda-src/api-handler && RECRUITER_TABLE=test CORS_ALLOW_ORIGIN=http://localhost DATE_INDEX_NAME=date-index AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test AWS_REGION=us-east-1 go test -v -race ./...

# Lambda builds
make -C ../.. build-lambdas

# Backfill archive/clean/ from archive/raw/ (local CLI, never deployed; prints counts only)
cd lambda-src/email-parser && go run ./cmd/backfill --bucket <bucket> --table <table> --dry-run --reconcile
cd lambda-src/email-parser && go run ./cmd/backfill --bucket <bucket> --table <table> --kms-key-arn <full key ARN> --reconcile

# Terraform
terraform init
terraform validate
terraform fmt -check -recursive
terraform plan

# terraform.tfvars sync (SSM is the source of truth; the file is git-ignored)
make -C ../.. tf-vars-pull   # before plan/apply
make -C ../.. tf-vars-push   # after editing terraform.tfvars
make -C ../.. tf-vars-diff   # check drift vs SSM (exit 1 == drift)
```

## terraform.tfvars (sourced from SSM)

`terraform.tfvars` is git-ignored; its durable, versioned source of truth is the SSM SecureString parameter `/recruiter-dashboard/tfvars` (us-east-1). `scripts/tfvars.sh` mirrors the file to/from SSM (`pull`/`push`/`diff`) — Terraform code is unaware of it. Run `make tf-vars-pull` before `plan`/`apply` and `make tf-vars-push` after editing the file.

- `diff` exit codes — so it can gate a script or CI check: `0` no drift, `1` drift, `2` usage error, `3` nothing to compare (parameter not seeded, or no local file), `4` AWS call or `diff` itself failed. Only `1` means drift; `3` and `4` need different remedies.
- Push normalizes the file: CRs are stripped and trailing blank lines collapse to one newline (SSM stores LF only, and this keeps round-trips byte-stable).
- All three subcommands compare the *canonical* form, so a CRLF file is not perpetual drift. `pull` leaves a CRLF file's bytes on disk when it matches canonically rather than rewriting it.
- `pull` writes a timestamped `terraform.tfvars.<UTC>.bak` before overwriting; git-ignored, never auto-pruned.
- `TFVARS_ARGS=--force` skips confirmation prompts, e.g. `make tf-vars-push TFVARS_ARGS=--force`.

## Email Parsing Pipeline

SES receives email → stores raw email in S3 (`incoming/`) → triggers email-parser Lambda → checks SES verdicts → copies the raw email to `archive/raw/` (`internal/archive`, SSE-KMS; skipped for virus) → stops here if SPF, DKIM or spam FAILed → parses with `internal/parser` → extracts recruiter data via OpenAI (`internal/extractor`) → sanitizes fields (`internal/sanitizer`) → writes to DynamoDB (`internal/db`) → writes `archive/clean/` (`internal/archive`; only for a new DynamoDB row) → tags S3 object (`internal/tagger`)

## DynamoDB Schema

- **Table:** `recruiter-emails` (PROVISIONED billing, 15/15 RCU/WCU)
- **Primary key:** `id` (S, partition) + `received_at` (S, sort)
- **GSI `recruiter-index`:** `recruiter_email` (HASH) + `received_at` (RANGE)
- **GSI `date-index`:** `date_year` (HASH) + `date_day` (RANGE)

## Terraform Modules

| Module | Purpose |
|--------|---------|
| `modules/s3` | Email storage bucket (AES-256 default, SSE-C blocked), archive KMS key, `incoming/` expiry, `archive/` Intelligent-Tiering |
| `modules/dynamodb` | Recruiter emails table + GSIs |
| `modules/lambda` | Lambda function deployment (arm64) |
| `modules/iam` | Roles, policies, log group ARN construction |
| `modules/ses` | Email receiving on `inbox.sh3r4rd.com` |
| `modules/api-gateway` | REST API at `dashboard-api.sh3r4rd.com` |
| `modules/monitoring` | CloudWatch alarms, SNS alerts topic (email subscription) |
| `modules/budget` | Monthly AWS Budget (50/80/100% alerts) + Bedrock Cost Anomaly Detection, both via the alerts topic |

## Terraform Conventions

- Module pattern: `modules/<name>/main.tf`, `variables.tf`, `outputs.tf`
- `snake_case` for resource names and variables
- Add `description` to all variables and outputs
- Use `validation` blocks for input constraints
- No hardcoded ARNs or account IDs — use data sources or variables
- IAM module constructs log group ARNs from function names (not module outputs) to avoid circular dependencies

## API Handler

Serves the recruiter dashboard REST API with anonymized responses:

- `GET /recruiters` — List anonymized recruiter emails. Filters: `?company=X`, `?month=YYYY-MM`
- `GET /recruiters/{id}` — Single anonymized recruiter email
- `GET /stats` — Aggregate statistics (totalEmails, uniqueCompanies, byMonth, topJobTitles)
- Source: `main.go` (entry), `handler.go` (routing/queries), `anonymizer.go` (PII stripping)
- Env vars: `RECRUITER_TABLE`, `CORS_ALLOW_ORIGIN`, `DATE_INDEX_NAME`

## Go Conventions

- Entry points: `cmd/handler/main.go` (email-parser), `main.go` (api-handler)
- All internal logic in `internal/` packages (email-parser); api-handler uses flat package
- Initialize AWS clients once on cold start in `main.go`, reuse across invocations
- Define interfaces for AWS service clients (testability)
- Custom error types in `internal/errors/` (email-parser)
- Test naming: `TestFunctionName_scenario`
- Test fixtures in `testdata/` — never modify without explicit instruction
