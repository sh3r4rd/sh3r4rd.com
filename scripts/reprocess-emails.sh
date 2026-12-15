#!/usr/bin/env bash
# reprocess-emails.sh: re-run the email-parser Lambda for emails whose extraction fell
# back to the all-"Unknown" result (company and job_title "Unknown", confidence 0).
#
#   scripts/reprocess-emails.sh --table <table> --function <lambda-name> \
#       [--region us-east-1] [--dry-run] [--force] <message-id>...
#   scripts/reprocess-emails.sh --table <table> --function <lambda-name> \
#       --received-at <RFC3339> <message-id>    # re-invoke only: the row is already gone
#
# Get the names from Terraform:
#   --table    "$(terraform -chdir=infra/recruiter-dashboard output -raw dynamodb_table_name)"
#   --function "$(terraform -chdir=infra/recruiter-dashboard output -raw email_parser_function_name)"
#
# Run it ONLY after the extraction model fix (#160) is deployed. Before that, a re-run
# just fails extraction again and recreates an "Unknown" row.
#
# Why the row is deleted first: internal/db writes with
# attribute_not_exists(id) AND attribute_not_exists(received_at), so re-running an email
# whose row exists only counts as a duplicate. For each message ID the script:
#   0. (once, before any ID) reads the Lambda's own configuration. RECRUITER_TABLE must
#      be --table, or the script would delete from one table while the Lambda writes to
#      another. EMAIL_BUCKET and S3_KEY_PREFIX say which email the Lambda will re-read:
#      s3://$EMAIL_BUCKET/${S3_KEY_PREFIX%/}/<id>, the same key handler.go builds;
#   1. queries the table by id (consistent read) and requires exactly one item;
#   2. refuses the ID unless that item is the fallback: every extracted field (company,
#      job_title, first_name, last_name, recruiter_email, phone) == "Unknown" and
#      confidence == 0. There is no override: a real extraction is never deleted. It
#      also requires the incoming email to still exist (head-object), because the Lambda
#      re-reads it, and to carry a parse-status tag, because --received-at needs the tag
#      to recover the email if the invoke fails. Otherwise the row is left alone;
#   3. prints the plan (id, received_at). --dry-run stops here and changes nothing;
#   4. asks once, before the first delete, to confirm every eligible ID (--force skips
#      the prompt, like `make tf-vars-push TFVARS_ARGS=--force`);
#   5. deletes the item by its full key, with the same fallback check as the delete's
#      condition, so a concurrent change is never deleted;
#   6. invokes the Lambda synchronously with a synthetic SES event: one record,
#      messageId = the id, mail.timestamp = the deleted row's received_at (an email with
#      no parseable Date header keeps the same sort key), every verdict PASS (these
#      emails were parsed before, so they passed the SES checks);
#   7. requires no FunctionError and a Summary with success == 1;
#   8. queries the row again and reports its confidence and whether company is still
#      "Unknown".
#
# The run stops at the first email that fails after its row was deleted: the cause
# (OpenAI down, model fix not deployed) probably affects the rest too, so their rows are
# left alone. The script prints the IDs it didn't attempt, ready for the next run.
#
# If step 6 or 7 fails, the row stays deleted (with #162, a failed extraction writes no
# row). Re-invoke that one email with --received-at set to the received_at the script
# printed for it. With --received-at the script requires that no row exists, that the
# incoming email exists and that it carries a parse-status tag, then skips the delete
# and runs steps 6 to 8. The tag proves the Lambda once got past the SES verdict
# checks: internal/tagger tags the incoming object only on paths after them, and
# rejected or virus emails return before any tagging. Without the tag the ID is
# refused, because the script would otherwise push it through with synthetic PASS
# verdicts.
#
# An email whose extraction failed after #162 never got a row: the Lambda returned an
# error and wrote nothing. Find it in the email-parser logs by the line
#   ERROR: extraction failed for email <id> (received_at=<RFC3339>): every OpenAI attempt failed; no row written
# or, once the logs have expired, by the tags error-reason=extraction_failed and
# received-at on its incoming object (aws s3api get-object-tagging). Pass that
# received_at, unchanged, to --received-at. It is the sort key the
# Lambda would have written, so it is also the key a still-pending Lambda retry of the
# same email writes: the conditional DynamoDB write then makes the two runs dedupe
# (the second counts as a duplicate) instead of creating two rows.
#
# No S3 cleanup is needed: the Lambda copies incoming/{id} to archive/raw/{id} again
# (the same bytes) and, because its DynamoDB write is new, overwrites
# archive/clean/{id}.json with WriteClean (not WriteCleanIfAbsent).
#
# Prints message IDs, received_at, counts, statuses and confidence only, never email
# content or other field values (the same rule as cmd/backfill). The fallback check reads
# the name, email and phone fields into a temporary directory that is removed on exit.
#
# Exit codes: 0 every ID succeeded (in --dry-run: every ID is eligible), 1 at least one
# ID was refused or failed, 2 usage error, missing prerequisite, or a Lambda
# configuration that is unusable or names another table (before any per-ID work; usage errors before any AWS call).
#
# Needs aws (CLI v2) and jq.

set -euo pipefail

usage() {
  awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
}

usage_error() {
  printf 'error: %s\n' "$1" >&2
  printf 'run %s --help for usage\n' "$0" >&2
  exit 2
}

# Same rule as ValidateMessageID in
# infra/recruiter-dashboard/lambda-src/email-parser/internal/archive/archive.go.
MESSAGE_ID_PATTERN='^[A-Za-z0-9][A-Za-z0-9._-]{0,255}$'
# The form internal/models writes received_at in (Go's time.RFC3339).
RFC3339_PATTERN='^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(Z|[+-][0-9]{2}:[0-9]{2})$'

# --- arguments ---------------------------------------------------------------

TABLE=""
FUNCTION_NAME=""
REGION="us-east-1"
DRY_RUN=0
FORCE=0
RECEIVED_AT=""
IDS=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    --table)
      [[ $# -ge 2 ]] || usage_error "--table needs a value"
      TABLE="$2"; shift ;;
    --function)
      [[ $# -ge 2 ]] || usage_error "--function needs a value"
      FUNCTION_NAME="$2"; shift ;;
    --region)
      [[ $# -ge 2 ]] || usage_error "--region needs a value"
      REGION="$2"; shift ;;
    --received-at)
      [[ $# -ge 2 ]] || usage_error "--received-at needs a value"
      RECEIVED_AT="$2"; shift ;;
    --dry-run) DRY_RUN=1 ;;
    --force) FORCE=1 ;;
    -h|--help) usage; exit 0 ;;
    --) shift; IDS+=("$@"); break ;;
    -*) usage_error "unknown option: $1" ;;
    *) IDS+=("$1") ;;
  esac
  shift
done

[[ -n "$TABLE" ]] || usage_error "--table is required"
[[ -n "$FUNCTION_NAME" ]] || usage_error "--function is required"
[[ -n "$REGION" ]] || usage_error "--region must not be empty"
[[ ${#IDS[@]} -gt 0 ]] || usage_error "at least one message ID is required"

for id in "${IDS[@]}"; do
  [[ "$id" =~ $MESSAGE_ID_PATTERN ]] ||
    usage_error "invalid message id (want letters, digits, '.', '_' or '-', max 256): $id"
done

DUPLICATES="$(printf '%s\n' "${IDS[@]}" | sort | uniq -d)"
[[ -z "$DUPLICATES" ]] || usage_error "message id given more than once: $(printf '%s' "$DUPLICATES" | tr '\n' ' ')"

if [[ -n "$RECEIVED_AT" ]]; then
  [[ ${#IDS[@]} -eq 1 ]] || usage_error "--received-at takes exactly one message ID"
  [[ "$RECEIVED_AT" =~ $RFC3339_PATTERN ]] ||
    usage_error "--received-at must be RFC 3339, e.g. 2026-12-01T15:04:05Z: $RECEIVED_AT"
fi

command -v aws >/dev/null || { echo "error: aws (AWS CLI v2) is required" >&2; exit 2; }
command -v jq >/dev/null || { echo "error: jq is required" >&2; exit 2; }

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT

# --- counters and helpers ----------------------------------------------------

CHECKED=0      # IDs whose row was looked up
REFUSED=0      # rows that are not the fallback, or --received-at IDs never tagged; left alone
DELETED=0      # fallback rows deleted
REPROCESSED=0  # IDs whose re-run wrote a real extraction
FAILED=0       # lookups, deletes, invokes or verifications that failed

say()  { printf '%s\n' "$*"; }
fail() { printf '  FAIL    %s\n' "$*" >&2; FAILED=$((FAILED + 1)); }

# The fields an extraction fills in, and the condition that they are all still the
# fallback's values. is_fallback applies the same rule to a row already read.
FIELD_NAMES='{"#co":"company","#jt":"job_title","#fn":"first_name","#ln":"last_name","#em":"recruiter_email","#ph":"phone","#cf":"confidence"}'
FALLBACK_CONDITION='#co = :unknown AND #jt = :unknown AND #fn = :unknown AND #ln = :unknown AND #em = :unknown AND #ph = :unknown AND #cf = :zero'

# query_rows <id> <output-file>: consistent-read Query by partition key, projecting only
# the key and the fields the safety check needs. They can include a name, email and phone:
# never print them.
# Writes the Items array to <output-file>. Returns non-zero if the AWS call failed.
query_rows() {
  local id="$1" out="$2" raw="$WORK_DIR/query.json"
  if ! aws dynamodb query \
      --region "$REGION" \
      --table-name "$TABLE" \
      --consistent-read \
      --key-condition-expression '#id = :id' \
      --projection-expression '#id, #ra, #co, #jt, #fn, #ln, #em, #ph, #cf' \
      --expression-attribute-names "$(jq -cn --argjson f "$FIELD_NAMES" '{"#id":"id","#ra":"received_at"} + $f')" \
      --expression-attribute-values "$(jq -cn --arg id "$id" '{":id":{"S":$id}}')" \
      --output json >"$raw"; then
    return 1
  fi
  jq '.Items' "$raw" >"$out"
}

# incoming_exists <id>: true if the email the Lambda will re-read still exists. The
# output (object metadata) is discarded; an AWS error (e.g. 404 or 403) goes to stderr.
incoming_exists() {
  aws s3api head-object \
    --region "$REGION" \
    --bucket "$EMAIL_BUCKET" \
    --key "$INCOMING_PREFIX/$1" \
    --output json >/dev/null
}

# parse_status <id>: prints the incoming object's parse-status tag, or nothing if it has
# none. Only that one tag is fetched (--query): the other tags hold company and sender.
# Returns non-zero if the AWS call failed.
parse_status() {
  local value
  value="$(aws s3api get-object-tagging \
    --region "$REGION" \
    --bucket "$EMAIL_BUCKET" \
    --key "$INCOMING_PREFIX/$1" \
    --query "TagSet[?Key=='parse-status'].Value | [0]" \
    --output text)" || return 1
  if [[ "$value" != "None" ]]; then printf '%s' "$value"; fi
}

# is_fallback <item-json-file> <index>: true if Items[index] is the all-"Unknown" fallback.
is_fallback() {
  jq -e --argjson i "$2" '
    .[$i] as $it
    | all($it.company, $it.job_title, $it.first_name, $it.last_name, $it.recruiter_email, $it.phone; .S == "Unknown")
      and (($it.confidence.N // "") | tonumber? // -1) == 0
  ' "$1" >/dev/null
}

# --- step 0: where the Lambda reads the email from (read-only) ----------------

if ! config="$(aws lambda get-function-configuration \
    --region "$REGION" \
    --function-name "$FUNCTION_NAME" \
    --query 'Environment.Variables.[EMAIL_BUCKET,S3_KEY_PREFIX,RECRUITER_TABLE]' \
    --output json)"; then
  echo "error: could not read the configuration of Lambda $FUNCTION_NAME (see the error above)" >&2
  exit 2
fi
EMAIL_BUCKET="$(printf '%s' "$config" | jq -r '(.[0]? // "")')"
S3_KEY_PREFIX="$(printf '%s' "$config" | jq -r '(.[1]? // "")')"
if [[ -z "$EMAIL_BUCKET" || -z "$S3_KEY_PREFIX" ]]; then
  echo "error: Lambda $FUNCTION_NAME has no EMAIL_BUCKET or S3_KEY_PREFIX environment variable" >&2
  exit 2
fi
LAMBDA_TABLE="$(printf '%s' "$config" | jq -r '(.[2]? // "")')"
if [[ "$LAMBDA_TABLE" != "$TABLE" ]]; then
  echo "error: --table is $TABLE, but Lambda $FUNCTION_NAME writes to ${LAMBDA_TABLE:-no table (RECRUITER_TABLE is not set)}" >&2
  exit 2
fi
# Same as handler.go: strings.TrimSuffix(keyPrefix, "/") + "/" + messageID.
INCOMING_PREFIX="${S3_KEY_PREFIX%/}"

# --- phase 1: look up and check every ID (read-only) -------------------------

mode="apply"
if [[ $DRY_RUN -eq 1 ]]; then mode="dry run"; fi
say "table=$TABLE function=$FUNCTION_NAME region=$REGION mode=$mode"
say "incoming emails: s3://$EMAIL_BUCKET/$INCOMING_PREFIX/<id>"

ELIGIBLE_IDS=()
ELIGIBLE_RECEIVED_AT=()
INVOKE_ONLY=0  # 1 when --received-at was given and no row exists

for id in "${IDS[@]}"; do
  say "$id"
  items="$WORK_DIR/items.json"
  if ! query_rows "$id" "$items"; then
    fail "$id: DynamoDB query failed"
    continue
  fi
  CHECKED=$((CHECKED + 1))
  count="$(jq 'length' "$items")"

  if [[ -n "$RECEIVED_AT" ]]; then
    if [[ "$count" -ne 0 ]]; then
      fail "$id: --received-at is only for an ID whose row is already deleted, but $count row(s) exist; run without --received-at"
      continue
    fi
    if ! incoming_exists "$id"; then
      fail "$id: $INCOMING_PREFIX/$id is missing or unreadable, so the Lambda can't re-read it; not invoked"
      continue
    fi
    if ! status="$(parse_status "$id")"; then
      fail "$id: could not read the tags of $INCOMING_PREFIX/$id; not invoked"
      continue
    fi
    if [[ -z "$status" ]]; then
      printf '  REFUSE  %s: %s has no parse-status tag, so the Lambda never processed it past the SES verdict checks; the script will not invoke it with synthetic PASS verdicts\n' "$id" "$INCOMING_PREFIX/$id" >&2
      REFUSED=$((REFUSED + 1))
      continue
    fi
    say "  PLAN    no row (parse-status=$status); invoke the Lambda with received_at=$RECEIVED_AT"
    ELIGIBLE_IDS+=("$id")
    ELIGIBLE_RECEIVED_AT+=("$RECEIVED_AT")
    INVOKE_ONLY=1
    continue
  fi

  if [[ "$count" -ne 1 ]]; then
    if [[ "$count" -eq 0 ]]; then
      fail "$id: no row found (if an earlier run deleted it, re-invoke with --received-at)"
    else
      fail "$id: expected exactly 1 row, found $count"
    fi
    continue
  fi

  received_at="$(jq -r '.[0].received_at.S // ""' "$items")"
  if [[ ! "$received_at" =~ $RFC3339_PATTERN ]]; then
    fail "$id: row has no usable received_at"
    continue
  fi

  if ! is_fallback "$items" 0; then
    confidence="$(jq -r '.[0].confidence.N // "missing"' "$items")"
    printf '  REFUSE  %s: not the all-"Unknown" fallback (confidence=%s); left alone\n' "$id" "$confidence" >&2
    REFUSED=$((REFUSED + 1))
    continue
  fi

  if ! incoming_exists "$id"; then
    fail "$id: $INCOMING_PREFIX/$id is missing or unreadable, so the Lambda can't re-read it; row left alone"
    continue
  fi
  if ! status="$(parse_status "$id")"; then
    fail "$id: could not read the tags of $INCOMING_PREFIX/$id; row left alone"
    continue
  fi
  if [[ -z "$status" ]]; then
    printf '  REFUSE  %s: %s has no parse-status tag, so --received-at could not recover the email if the invoke failed; row left alone\n' "$id" "$INCOMING_PREFIX/$id" >&2
    REFUSED=$((REFUSED + 1))
    continue
  fi

  say "  PLAN    delete row received_at=$received_at, then invoke the Lambda"
  ELIGIBLE_IDS+=("$id")
  ELIGIBLE_RECEIVED_AT+=("$received_at")
done

print_summary() {
  say "summary: checked=$CHECKED refused=$REFUSED deleted=$DELETED reprocessed=$REPROCESSED failed=$FAILED"
}

if [[ $DRY_RUN -eq 1 ]]; then
  say "dry run: nothing was deleted or invoked; ${#ELIGIBLE_IDS[@]} of ${#IDS[@]} ID(s) eligible"
  print_summary
  if [[ ${#ELIGIBLE_IDS[@]} -eq ${#IDS[@]} ]]; then exit 0; fi
  exit 1
fi

if [[ ${#ELIGIBLE_IDS[@]} -eq 0 ]]; then
  say "no eligible IDs; nothing to do"
  print_summary
  exit 1
fi

# --- phase 2: confirm once ---------------------------------------------------

if [[ $FORCE -ne 1 ]]; then
  if [[ $INVOKE_ONLY -eq 1 ]]; then
    prompt="Invoke $FUNCTION_NAME for ${#ELIGIBLE_IDS[@]} email(s)?"
  else
    prompt="Delete ${#ELIGIBLE_IDS[@]} row(s) from $TABLE and invoke $FUNCTION_NAME for each?"
  fi
  reply=""
  read -r -p "$prompt [y/N] " reply || true
  if [[ "$reply" != "y" && "$reply" != "Y" ]]; then
    say "aborted: nothing was deleted or invoked"
    print_summary
    exit 1
  fi
fi

# --- phase 3: delete, invoke, verify -----------------------------------------

# Once a row is deleted, or may be, a failure breaks out of the loop instead of going on to
# the next row (see the header). NEXT is the index of the first ID not attempted.
NEXT=0
for i in "${!ELIGIBLE_IDS[@]}"; do
  NEXT=$((i + 1))
  id="${ELIGIBLE_IDS[$i]}"
  received_at="${ELIGIBLE_RECEIVED_AT[$i]}"
  say "$id"

  # 5. Delete, re-asserting the fallback state so a concurrent change is never deleted.
  if [[ $INVOKE_ONLY -eq 0 ]]; then
    if ! aws dynamodb delete-item \
        --region "$REGION" \
        --table-name "$TABLE" \
        --key "$(jq -cn --arg id "$id" --arg ra "$received_at" '{"id":{"S":$id},"received_at":{"S":$ra}}')" \
        --condition-expression "$FALLBACK_CONDITION" \
        --expression-attribute-names "$FIELD_NAMES" \
        --expression-attribute-values '{":unknown":{"S":"Unknown"},":zero":{"N":"0"}}' \
        --output json >/dev/null; then
      # The delete may still have gone through: if its response is lost, the CLI's retry
      # fails the condition on the missing row. Look before saying what happened.
      items="$WORK_DIR/deleted-$i.json"
      if ! query_rows "$id" "$items"; then
        fail "$id: delete failed, and so did the check whether the row (received_at=$received_at) is still there; Lambda not invoked. If the row is gone, re-invoke with: --received-at $received_at $id"
        break
      fi
      if [[ "$(jq 'length' "$items")" -ne 0 ]]; then
        fail "$id: delete failed (a ConditionalCheckFailedException means the row changed since the check); the row is still there, Lambda not invoked"
        continue
      fi
      say "  NOTE    the delete reported an error, but the row is gone; going on as deleted"
    fi
    DELETED=$((DELETED + 1))
    say "  DELETED received_at=$received_at"
  fi

  # 6. Invoke synchronously with a synthetic SES event.
  payload="$WORK_DIR/payload-$i.json"
  response="$WORK_DIR/response-$i.json"
  meta="$WORK_DIR/invoke-$i.json"
  jq -n --arg id "$id" --arg ts "$received_at" '{
    Records: [{
      eventSource: "aws:ses",
      eventVersion: "1.0",
      ses: {
        mail: { messageId: $id, timestamp: $ts },
        receipt: {
          spfVerdict:   { status: "PASS" },
          dkimVerdict:  { status: "PASS" },
          spamVerdict:  { status: "PASS" },
          virusVerdict: { status: "PASS" }
        }
      }
    }]
  }' >"$payload"

  retry_hint="the row stays deleted; after fixing the cause, re-invoke with: --received-at $received_at $id"

  # AWS_MAX_ATTEMPTS=1: never let the CLI silently invoke the Lambda a second time.
  # The read timeout is above the Lambda's 30 s timeout.
  if ! AWS_MAX_ATTEMPTS=1 aws lambda invoke \
      --region "$REGION" \
      --function-name "$FUNCTION_NAME" \
      --invocation-type RequestResponse \
      --cli-binary-format raw-in-base64-out \
      --cli-read-timeout 90 \
      --payload "fileb://$payload" \
      --output json \
      "$response" >"$meta"; then
    fail "$id: Lambda invoke call failed; $retry_hint"
    break
  fi

  # 7. Check the result. The response body is not printed: on a FunctionError it holds
  # the Lambda's error message, which belongs in CloudWatch, not this output.
  if jq -e 'has("FunctionError")' "$meta" >/dev/null; then
    fail "$id: Lambda returned a function error (see CloudWatch logs); $retry_hint"
    break
  fi
  success="$(jq -r '.success // "missing"' "$response" 2>/dev/null || printf 'unparseable')"
  if [[ "$success" != "1" ]]; then
    summary="$(jq -c '{total, success, failed, duplicate, rejected}' "$response" 2>/dev/null || printf 'unparseable')"
    fail "$id: Lambda summary is not success=1: $summary; $retry_hint"
    break
  fi
  say "  INVOKED success=1"

  # 8. Verify the new row.
  items="$WORK_DIR/verify-$i.json"
  if ! query_rows "$id" "$items"; then
    fail "$id: verification query failed; check the row by hand"
    break
  fi
  count="$(jq 'length' "$items")"
  if [[ "$count" -ne 1 ]]; then
    fail "$id: verification expected exactly 1 row, found $count"
    break
  fi
  confidence="$(jq -r '.[0].confidence.N // "missing"' "$items")"
  company_unknown="$(jq -r 'if (.[0].company.S // "") == "Unknown" then "yes" else "no" end' "$items")"
  say "  VERIFY  confidence=$confidence company_unknown=$company_unknown"
  if is_fallback "$items" 0; then
    fail "$id: the new row is the \"Unknown\" fallback again (is the model fix deployed?); rerun this script for the ID once it is"
    break
  fi
  REPROCESSED=$((REPROCESSED + 1))
done

if [[ $NEXT -lt ${#ELIGIBLE_IDS[@]} ]]; then
  say "stopped: $((${#ELIGIBLE_IDS[@]} - NEXT)) ID(s) not attempted, rows left alone; after fixing the cause, rerun with:"
  say "  ${ELIGIBLE_IDS[*]:$NEXT}"
fi

print_summary
if [[ $REFUSED -eq 0 && $FAILED -eq 0 ]]; then exit 0; fi
exit 1
