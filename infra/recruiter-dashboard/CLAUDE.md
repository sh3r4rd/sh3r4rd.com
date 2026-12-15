# Recruiter Dashboard Infrastructure

Scoped instructions for Claude Code when working in `infra/recruiter-dashboard/`.

## Commands

```bash
# Go tests — email-parser
cd lambda-src/email-parser && go test -v -race ./...

# Go tests — api-handler
cd lambda-src/api-handler && RECRUITER_TABLE=test CORS_ALLOW_ORIGIN=http://localhost DATE_INDEX_NAME=date-index AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test AWS_REGION=us-east-1 go test -v -race ./...

# Lambda builds
make -C ../.. build-lambdas

# Terraform
terraform init
terraform validate
terraform fmt -check -recursive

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

## Lambda Functions

### email-parser (`lambda-src/email-parser/`)

SES email -> S3 `incoming/` -> this Lambda -> verdict check -> copy raw to `archive/raw/` (SSE-KMS; skipped for virus) -> stop here if SPF/DKIM/spam FAIL -> parse -> extract via OpenAI (all attempts failed: fail the invocation, write no row) -> sanitize -> write to DynamoDB -> write `archive/clean/` (SSE-KMS; only for a new DynamoDB row) -> tag S3 object.

- Entry: `cmd/handler/main.go` (Lambda); `cmd/backfill/main.go` is a local CLI that regenerates `archive/clean/` from `archive/raw/` (`--reconcile`, `--force`, `--dry-run`, `--out-dir`), never deployed
- 11 internal packages: `handler`, `archive`, `backfill`, `ssm`, `sanitizer`, `extractor`, `models`, `parser`, `db`, `errors`, `tagger`
- Env vars: `RECRUITER_TABLE`, `EMAIL_BUCKET`, `S3_KEY_PREFIX`, `SSM_OPENAI_KEY_NAME`, `ARCHIVE_KMS_KEY_ARN` (full ARN of the archive KMS key)

#### Reprocessing emails

When extraction falls back to the all-"Unknown" result (e.g. the OpenAI model was retired), the row has `company` and `job_title` "Unknown" and `confidence` 0. Re-running the email alone is a no-op: `internal/db` writes with `attribute_not_exists(id) AND attribute_not_exists(received_at)`, so the re-run counts as a duplicate. `scripts/reprocess-emails.sh` (repo root) handles it, and must run only after the fix is deployed:

```bash
scripts/reprocess-emails.sh --table "$(terraform -chdir=infra/recruiter-dashboard output -raw dynamodb_table_name)" \
  --function "$(terraform -chdir=infra/recruiter-dashboard output -raw email_parser_function_name)" --dry-run <message-id>...
```

- Refuses any row that isn't the fallback (every extracted field "Unknown", confidence 0; no override), and deletes with a condition re-asserting the same state.
- Stops at the first email that fails after its row was deleted, leaves the remaining rows alone and prints their IDs.
- Reads the Lambda's configuration: exits if `RECRUITER_TABLE` isn't `--table`, and leaves an ID alone if its incoming email (`EMAIL_BUCKET`, `S3_KEY_PREFIX`) is gone, because the Lambda couldn't re-read it. It also requires a `parse-status` tag on that object, proof the Lambda got past the SES verdict checks; without one the ID is refused, so `--received-at` never pushes a rejected email through with synthetic PASS verdicts and no row is deleted that `--received-at` couldn't recover.
- Then invokes the Lambda synchronously with a synthetic SES event (`mail.timestamp` = the old `received_at`, all verdicts PASS) and checks the new row's `confidence`.
- One confirmation prompt covers every eligible ID; `--force` skips it.
- If the invoke fails the row stays deleted; rerun that ID with `--received-at <the printed received_at>`.
- An email whose extraction failed (the invocation errored and the `email-parser-errors` alarm fired) has no row at all. Find the log line `ERROR: extraction failed for email <id> (received_at=<RFC3339>): every OpenAI attempt failed; no row written`, or once the logs have expired read the `received-at` tag on `incoming/<id>` (`aws s3api get-object-tagging`; `error-reason` is `extraction_failed`), and rerun the ID with `--received-at` set to that value, unchanged. It is the sort key the Lambda would have written, so a still-pending Lambda retry writes the same key and the conditional write dedupes the two runs instead of creating two rows.
- An email OpenAI can never process (too long for the model, or stopped by its content filter) fails the same way on every run, including a reprocess, and never gets a row. The raw email stays in `archive/raw/`.
- No S3 cleanup: the re-run copies the same raw bytes to `archive/raw/` and overwrites `archive/clean/{id}.json` (the DynamoDB write is new).

### api-handler (`lambda-src/api-handler/`)

REST API serving anonymized recruiter data. PII is stripped from all responses.

- Source: `main.go` (entry), `handler.go` (routing/DynamoDB), `anonymizer.go` (PII stripping)
- Endpoints: `GET /recruiters` (`?company=`, `?month=YYYY-MM`), `GET /recruiters/{id}`, `GET /stats`
- Env vars: `RECRUITER_TABLE`, `CORS_ALLOW_ORIGIN`, `DATE_INDEX_NAME`

## Terraform Modules

8 modules in `modules/`: s3, dynamodb, lambda, iam, ses, api-gateway, monitoring, budget.

Module pattern: `main.tf`, `variables.tf`, `outputs.tf`. Use `snake_case`. Add `description` to all variables/outputs. No hardcoded ARNs. IAM constructs log group ARNs from function names to avoid circular deps.

## DynamoDB Schema

- **Table:** `recruiter-emails` (PROVISIONED, 15/15 RCU/WCU)
- **PK:** `id` (S) + `received_at` (S)
- **GSI `recruiter-index`:** `recruiter_email` + `received_at`
- **GSI `date-index`:** `date_year` + `date_day`
