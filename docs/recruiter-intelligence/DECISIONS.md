# Decisions

Every decision starts as **Proposed**. It becomes **Accepted** when the week that depends on it
starts, or **Superseded** with a link to the decision that replaced it. Record the evidence
(an eval number, a cost figure, a doc link) next to the status change, not just the verdict.

Prices and service availability below were checked in October 2026 and **will drift**. Re-check
them in the AWS pricing pages and the Bedrock model-availability table before relying on them.

---

## D-01 — Bedrock replaces OpenAI for extraction, after the eval says it may

**Status:** Proposed · **Decided in:** week 3

The extractor calls OpenAI `gpt-6-luna` through `openai-go` with a key held in SSM
(`internal/extractor/extractor.go`, `internal/ssm/ssm.go`). It used `gpt-5-nano` until OpenAI
shut that model down on 2026-12-11 (#160), so the OpenAI baseline is now `gpt-6-luna`.

**Decision:** move extraction to the Bedrock **Converse API** using tool use with a JSON schema
for structured output, called from Go through `aws-sdk-go-v2/service/bedrockruntime`. The model
is chosen by the week-3 comparison, not in advance. Cutover happens only when the Bedrock
candidate **matches or beats the OpenAI baseline** on field accuracy for the golden set.

**Why:**
- The exam is about Bedrock.
- The email body (PII) stops leaving AWS. Bedrock does not use prompts or completions to train
  models.
- An IAM grant replaces a long-lived API key.
- Guardrails can attach to the same call (week 8).

**Alternatives rejected:**
- *Keep OpenAI.* It teaches nothing on the syllabus and keeps the third-party PII egress.
- *Run both permanently.* That doubles cost for no product benefit.

OpenAI stays only as the **baseline column in the eval report**. The SSM parameter and the
`openai-go` dependency are removed in the cutover PR.

**Approval gates:** a new Go dependency, IAM changes on the email-parser role, and a
Lambda-behaviour change.

---

## D-02 — Vector store: start on S3 Vectors, then let a three-way bake-off decide

**Status:** Proposed · **Decided in:** week 4 (primary) and week 5 (bake-off)

**Decision:** week 4 builds a **customer-managed Bedrock Knowledge Base on Amazon S3 Vectors**
(GA since December 2025), with **Amazon Titan Text Embeddings V2**. It is the store where you
set every knob yourself: chunking, embedding model, dimension and metadata. Those knobs are what
domain 1 tests.

Week 5 then runs a **time-boxed bake-off** on the same retrieval eval set, keeps the winner with
its numbers, and **destroys the rest the same week**:

| Candidate | Why it is in the bake-off |
|---|---|
| S3 Vectors KB (week 4) | Cheapest at rest: no always-on capacity. **No hybrid search**. AWS documents hybrid search only for RDS (which includes Aurora PostgreSQL), OpenSearch Serverless and MongoDB stores with a filterable text field |
| **Bedrock Managed Knowledge Base** | The newer KB type, which AWS now recommends by default. Bedrock runs the store and provides **hybrid and agentic retrieval** plus a **built-in reranker**. Its managed embedding and reranking carry no extra charge (check the pricing page; this plan has not verified the store's price). Trade-offs: chunking is built-in or fixed-size only, and a custom embedding model must be float32 at 1024 dimensions |
| Aurora Serverless v2 + `pgvector` | Hybrid search under your control, and **the store exam questions actually name**. S3 Vectors is not on the AIP-C01 in-scope list; Aurora and OpenSearch are. Minimum capacity 0 with auto-pause needs PostgreSQL 16.3+ (or 15.7+, 14.12+, 13.15+). Resuming takes about 15 s, or 30 s or more after a day paused, so **warm it before measuring latency** |

**Why hybrid matters here:** recruiter emails are dense with exact tokens such as company names,
"Go", "L6" and "Staff", which pure semantic search tends to blur.

**S3 Vectors limits to design around** (through a KB):
- at most 1 KB of custom metadata and 35 keys per vector, so keep `tech_stack` short
- no `startsWith` or `stringContains` filters
- hierarchical chunking is not recommended on S3 Vectors

**Alternatives rejected:**
- *OpenSearch Serverless.* It has the best retrieval feature set, but bills for minimum
  capacity around the clock, which is the wrong cost shape for this workload. Study it for the
  exam (sharding, the Neural plugin, skill 1.4.3) rather than run it.
- *DynamoDB + client-side similarity.* It teaches nothing the exam asks about.

---

## D-03 — Go for pipeline Lambdas, Python for the agent and the evals

**Status:** Proposed · **Decided in:** week 2 (evals), week 6 (agent), week 7 (MCP server)

| Component | Language | Why |
|---|---|---|
| email-parser, doc-builder, fit-analyzer | **Go** | Matches the existing Lambdas, tests and `make build-lambdas`. Converse is plain AWS SDK |
| inbox agent | **Python** (Strands Agents) | Strands' Python SDK is the most mature, and AgentCore's tooling and samples are Python-first. The exam names Strands explicitly (skills 2.1.1, 2.1.6, 2.5.5) |
| eval harness | **Python** | The evaluation ecosystem (dataframes, statistics, any RAG-metric library you adopt) is Python |
| MCP server | **decide in week 7** | Go has an official MCP SDK, which keeps it beside the other Lambdas. Python is the default if it shares code with the agent's tools |

**Alternative rejected:** *Strands TypeScript* (1.0 is out). It would avoid Python, but
`AGENTS.md:164` forbids creating `.ts`/`.tsx` files anywhere in the repository, not only under
`src/`. Choosing it would mean changing that rule first.

**Approval gates:** a new language toolchain in CI (week 11), and `pyproject.toml` / lockfiles.

**Toolchain (week 1, #134):** the eval harness arrived a week early with the data-quality
report. It uses **uv** (`pyproject.toml` + `uv.lock`, Python 3.13) in
`infra/recruiter-dashboard/evals/`. CI doesn't run it until week 11.

---

## D-04 — Public surfaces never read recruiter email text

**Status:** Proposed · **Applies from:** week 1

Public endpoints (`/fit`, dashboard insights, the eval scorecard) may read only:
- **aggregated statistics** computed from DynamoDB (counts, shares, trends; never a row), and
- **my own experience documents**, which I write to be public.

They never read the KB, the archive, or any per-email field beyond what `/recruiters` already
returns (`api-handler/anonymizer.go:14-42`).

**Why:** a public prompt-injection or jailbreak then has nothing to exfiltrate. Defence in depth
matters, but the strongest control is that the data is not reachable. Guardrails (week 8) are
the second layer, not the first.

**Consequence:** the weekly AI market summary is generated **privately** from aggregates and
**human-approved** before publication (D-10). A model with recruiter text in its context never
writes directly to a public page.

---

## D-05 — The fit analyzer puts my experience in context, not in a vector index

**Status:** Proposed · **Decided in:** week 9

My experience documents total a few thousand tokens. Retrieval over them adds chunking, recall
and ranking failure modes and buys nothing when the whole corpus fits comfortably in context.

**Decision:** send the experience documents as a stable system-prompt prefix with **prompt
caching** enabled where the chosen model supports it. Market context comes from the precomputed
aggregates (D-04).

**Check the cache minimum.** A cache checkpoint needs between 512 and 4,096 tokens depending on
the model; some Claude models need 4,096. If the experience documents fall short, put the stable
rubric and the aggregates inside the cached prefix too, or accept no caching for that model and
record the cost difference.

**Revisit if** the experience corpus grows past about 50k tokens, or if the eval shows the model
ignoring relevant sections ("lost in the middle").

**This is itself exam material:** choosing in-context learning over RAG on cost and complexity
grounds (skills 1.1.1, 4.1.1, 4.1.4).

---

## D-06 — Real-email datasets stay out of git, and the vector index stays redacted

**Status:** Proposed · **Applies from:** week 1

- **Golden datasets built from real emails** (labels, retrieval questions, agent tasks) live in
  the private bucket under the `evals/` **S3 prefix**, encrypted with the week-1 KMS key. The
  bucket's default encryption is AES256 (`modules/s3/main.tf:10`), so week 1 applies KMS to
  `evals/` explicitly. Git holds only their **schemas**, the eval
  code and **synthetic** fixtures. CI runs on synthetic data plus aggregate metrics read back
  from S3, never on the raw rows.
- **The vector index holds redacted text.** The doc-builder masks names, email addresses, phone
  numbers and street addresses with Amazon Comprehend `DetectPiiEntities` before writing to
  `kb-source/`. Recruiter identity stays in DynamoDB. The assistant reaches it only through the
  `get_email` tool, behind Cognito.

- **KMS is applied per prefix, not as the bucket default.** S3 default encryption covers the
  whole bucket and can't be set per prefix. Switching it to the customer-managed key would put
  the key in the path of SES delivery to `incoming/`. SES would then need a key-policy grant
  that AWS documents only loosely, and a mistake there risks losing inbound mail, the one step
  that can't be retried. So the default stays AES256. Writes to `archive/` and `evals/` send
  `x-amz-server-side-encryption: aws:kms` plus the key ARN on every `PutObject`/`CopyObject`.
  A bucket policy denies `s3:PutObject` on those prefixes unless the request names that key,
  so a forgotten header fails loudly instead of landing unencrypted. `incoming/` is a 30-day
  landing zone; the durable data is what the key protects.

**Why:** an embedding index is hard to audit and easy to over-share from. Keeping identifiers
out of it means a retrieval bug leaks a job description, not a person.

**Cost of the decision:** "who was the recruiter at X?" needs a tool call, not just retrieval.
That is a feature, because it is exactly the deterministic-tool-versus-retrieval split the exam
tests (skill 3.1.2).

---

## D-07 — The agent runs on Bedrock AgentCore Runtime, with Lambda as the fallback

**Status:** Proposed · **Decided in:** week 7

**Why AgentCore:** it is on the exam's in-scope list and provides session isolation, built-in
observability and long-running sessions without managing compute. Its Runtime accepts **inbound
JWT auth from a Cognito user pool**: the client sends the **access token** (not the ID token) as
a bearer token, and responses stream over SSE. That makes it the simplest route to the
browser (week 7). **Fallback:** a Python Lambda
running the same Strands agent, if AgentCore's pricing or a regional limitation makes it the
wrong choice when you get there. Two facts limit that fallback:
- Lambda's native response streaming exists only on the Node.js runtime. Python needs the Lambda
  Web Adapter or a custom runtime.
- Function URLs accept only IAM or no auth, with no Cognito authorizer. So put the fallback
  behind API Gateway REST with response streaming (`responseTransferMode=STREAM`) and a Cognito
  authorizer. Write the agent so the host is an adapter, which keeps the
choice cheap to reverse.

---

## D-08 — The private assistant uses a Cognito user pool with exactly one user

**Status:** Proposed · **Decided in:** week 7

A Cognito user pool with **self-sign-up disabled**, one admin-created user, MFA on, and an API
Gateway **Cognito authorizer** on the private routes. The existing public dashboard API stays
unauthenticated (D-12).

**Alternatives rejected:**
- *API keys.* They are an identifier, not authentication.
- *IAM SigV4 from the browser.* Possible through Cognito identity pools, but more moving parts
  for one user.
- *Obscurity (an unlinked route).* Ruled out.

---

## D-09 — Spend is capped in code, throttled at the edge and alarmed in billing

**Status:** Proposed · **Applies from:** week 1 (alarms) and week 9 (caps)

Five layers. Each one catches what the previous one misses:

1. **AWS Budgets** monthly alert at 50/80/100% of **$10/month** (set in week 1), plus **Cost
   Anomaly Detection** on Bedrock (a custom monitor filtered to the Amazon Bedrock service).
   Built in `modules/budget` (#135): the first apply (pending the owner's runbook) imports
   the console-created "Monthly Budget" and raises it to $10, rather than duplicating it.
   Custom monitors can't filter on SERVICE, so a cost category (SERVICE_CODE
   `AmazonBedrock`) scopes the monitor. Anomalies alert immediately at a total
   impact of **$2 or more**, a fifth of the budget. Both alert types publish to the alerts SNS
   topic. Claude bills under its own per-model service, so add its SERVICE_CODE to the module's
   `bedrock_service_codes` once it has spend.
2. **API Gateway throttling** on the public route, as the existing API already does
   (5 rps, burst 10: `modules/api-gateway/variables.tf:46-66`, applied at `modules/api-gateway/main.tf:296-297`), plus a usage plan.
3. **A per-day token budget** in DynamoDB. The fit analyzer increments it atomically and refuses
   with a friendly "come back tomorrow" once it is spent.
4. **A kill switch in AWS AppConfig** that disables the public model call without a deploy.
   This also exercises skill 1.2.2.
5. **An input size limit** (JD length) and a `maxTokens` limit on every call.

Optional: an AWS WAF rate-based rule. It has a monthly fixed cost, so add it only if abuse shows
up in the logs.

---

## D-10 — The weekly market summary is a Step Functions workflow with human approval

**Status:** Proposed · **Decided in:** week 11

Step Functions **Standard** workflow, triggered weekly by EventBridge Scheduler:
1. Compute aggregates.
2. Draft the summary with an **Amazon Bedrock Flow** (formerly Prompt Flows): a sequential
   chain with a condition node for weeks with too little data. `InvokeFlow` returns an event
   stream, and this plan found no direct Step Functions integration for it, so expect a small
   Lambda wrapper (verify when you build).
3. Apply the guardrail and a grounding check.
4. **Wait for my approval** (`waitForTaskToken`, an email link through SNS and API Gateway).
5. Publish to the insights store.

**Why:** it exercises human-in-the-loop (2.1.5), prompt chaining (1.6.6) and safeguarded
workflows (2.1.3) on something real, and enforces D-04: nothing model-written reaches the
public site without a person reading it first.

---

## D-11 — Stay in us-east-1, and call across regions only where forced

**Status:** Proposed

SES email receiving pins the stack to us-east-1. Where a Bedrock feature is missing there, use a
**cross-Region inference profile** or a targeted cross-region call, and record which data crosses
regions.

**The PII rule:** PII may move between **US Regions** through a **US-geography** inference
profile (week 3's extraction and week 8's guardrail rely on this). It never leaves the US. If a
feature would need that, skip the feature.

Checked in October 2026: **Cohere Rerank 3.5 is available in us-east-1** (Amazon Rerank 1.0 is
not), so week 5 needs no cross-region call for reranking. A Guardrails **Standard**-tier
grounding check needs cross-Region inference for the guardrail, which the rule above permits.

---

## D-12 — The public dashboard has no auth, because the API strips PII server-side

**Status:** Accepted · **Decided in:** recruiter dashboard Phase 4 (25 May 2026), before this plan

`/dashboard` and the dashboard API it calls are public, with no auth. That is safe only because
the API anonymizes server-side: `anonymizer.go` returns an allowlist of fields. Recruiter names,
email addresses and phone numbers never leave the backend; the recruiter appears as
`recruiterLabel` ("Recruiter at {company}") and the date is coarsened to `month` (`YYYY-MM`).
Issue #18's acceptance criterion holds: "API responses NEVER contain recruiter email, phone, or
full name". The frontend renders the response verbatim, with no client-side anonymization.

**Why:** the data is anonymized before it reaches the browser. The site had no auth
infrastructure, and adding it was scope creep for Phase 4. Sending names to the client and
masking them there would reintroduce exactly the PII the backend strips.

**Consequence for this plan:** any new field on a public endpoint is an API payload change
(ask-first in `AGENTS.md`) and must stay PII-free. D-04 extends this rule to every public
surface, and D-08 adds auth only for the private assistant.

---

## D-13 — Work is tracked in GitHub Issues, with an epic branch per unit of work

**Status:** Accepted · **Decided in:** recruiter dashboard Phases 4 and 5 (May 2026), before this
plan; RI conventions in `TRACKING.md` § 6

- **Tracker:** GitHub Issues on `sh3r4rd/sh3r4rd.com`, not Linear (the repository has no
  `.linear/` directory). Task issue bodies start `**Parent**: #N`.
- **Branches:** one epic branch per unit of work, off `main`. Before this plan that was
  `epic/phase-N-…`; for Recruiter Intelligence it is `epic/ri-week-NN-<slug>`. Each task gets a
  `feat/{n}-{slug}` (or `fix/`, `docs/`, `chore/`) branch off the epic, and its PR targets the
  epic, not `main`. A task that needs a sibling's code stacks on that sibling's branch, and
  GitHub retargets it to the epic when the sibling merges.
- **Auto-close caveat:** GitHub applies `Closes #N` only when a PR merges into the **default**
  branch. A task PR that merges into the epic does not close its issue, so the epic PR into
  `main` carries `Closes #N` for the epic **and** every task it contains.

**Why:** small, reviewable PRs, with one integration point per unit of work where
`/code-review` runs and, for this plan, the week's `JOURNAL.md` entry is written.

---

## D-14 — Well-Architected Generative AI Lens: high-risk findings and responses

**Status:** Proposed · **Reviewed in:** week 1 · **Decided in:** weeks 3, 10 and 11, as each
response's week starts

The target architecture (end of week 12) was reviewed against the Well-Architected Tool's
**Generative AI Lens** (version `2025-04-17`) as workload `Recruiter Intelligence` on
21 November 2026. The result was 2 high, 1 medium and 26 no-risk questions out of 29. It is
snapshotted as milestone `RI-W01 baseline`. The method, the risk counts per pillar and every
answer are in [`WA-GENAI-LENS.md`](WA-GENAI-LENS.md). The review grades the plan, not what is
deployed, so each "no risk" answer holds only if its week ships.

**HRI-1. Output quality is evaluated on every change, never on a schedule** (genops1, missing
GENOPS01-BP01). The plan has the machinery: stratified golden sets with custom scorers (week 2),
a CI eval gate on PRs that touch prompts, models, retrieval or the agent, canary rollouts and
Bedrock evaluation jobs (week 11). But every run is triggered by a change. Nothing re-measures
quality while the inputs drift, and recruiter email changes with the market while the code
stands still. Real-data evals run by hand from a laptop.
- **Response: open.** Proposed for week 11:
  1. Add a weekly `schedule:` trigger to `evals.yml` that runs the synthetic suites against the
     production model and prompt configuration from AppConfig, and fails loudly on regression.
     This is a workflow change, so it needs approval.
  2. Add a monthly real-data run to the weekly journal checklist. It publishes dated aggregates
     to the scorecard, which shows a trend rather than only the latest number.
  3. Refresh the real golden set each quarter with newly arrived, stratified emails, so it keeps
     up with real input.

  Between runs, the cheap drift signals are the `needs_review` rate (week 3's threshold) and the
  confidence distribution. Week 10's metrics don't include either yet, so add both to its
  extraction metrics and dashboard.

**HRI-2. Nothing deploys the backend; it ships by a local `terraform apply`** (genops4, missing
GENOPS04-BP02). The plan has GenAIOps pieces: Terraform for everything, versioned prompts in
Prompt Management, model and prompt choice in AppConfig, a CI eval gate and canaries. But
Lambdas and infrastructure reach production from build artifacts on a laptop.
`modules/lambda` hashes whatever `bootstrap` sits in the local build directory, and the Makefile
builds without `-trimpath`. Week 0's untargeted plan showed both Lambdas' `source_code_hash`
drifting from production, so a bare `apply` would have redeployed them. An eval gate that
passes in CI therefore doesn't prove what was deployed.
- **Response: open, needs an owner decision.** Two options:
  - **(a) A deploy pipeline in week 11**, beside the OIDC role it already adds:
    - a workflow that builds the Lambdas in CI, runs `terraform plan` on PRs with a read-only
      OIDC role, and posts the plan
    - on merge, `apply` through a separate deploy role behind a GitHub environment approval,
      with the eval gate as a required check
    - cost: a workflow change, a high-privilege IAM role trusted by GitHub, and some week-11
      time
  - **(b) Accept manual applies as a recorded risk**, with guardrails:
    - apply only from a clean checkout of `main`, from a saved plan
    - build reproducibly, so local and CI artifacts hash the same: pin the Go toolchain (a
      `toolchain go1.25.N` line in each `go.mod`, with CI's `setup-go` reading
      `go-version-file` instead of the floating `'1.25'`), and build with `-trimpath` and
      `-buildvcs=false`. The flags alone aren't enough, because two patch releases build
      different binaries
    - record each apply in the journal
  - **Recommendation:** (a) if week 11 has room, otherwise (b) until week 12.

**Also recorded:**
- **MRI-1. Throughput is never compared with quotas** (genrel1, medium, missing
  GENREL01-BP01). Demand is small and spread across Regions by a US cross-Region inference
  profile. D-09's caps bound only the public fit analyzer: extraction follows inbound mail
  volume, and week 10's archive backfill is a burst. Nothing checks the account's Bedrock
  on-demand quotas for the chosen models, and nothing alarms on throttling. A throttled
  extraction that runs out of retries isn't even recorded as a failure. The extractor returns
  an all-`Unknown`, zero-confidence result (`models.UnknownResult`), which is written like any
  other row and counted as a success. The insert-only writer then skips that key if the email
  is replayed. Week 10's re-extraction repairs such rows once, as part of the backfill, but
  nothing repairs the ones that arrive after it.
  - **Response: open.** Proposed:
    - week 3: record the chosen model's requests-per-minute and tokens-per-minute quotas next
      to the comparison in D-01, and record retry exhaustion as its own extraction status
      instead of a success
    - week 10: alarm on `AWS/Bedrock` `InvocationThrottles`, and plot tokens per minute against
      the quota on the dashboard. Count the exhausted status in the extraction-status metric,
      and keep a re-runnable re-extraction for rows with that status, which updates the
      existing row rather than inserting
- **Accepted risks marked not applicable in the tool:**
  - no VPC endpoints for Bedrock (gensec1_2)
  - no cross-Region copy of the KB (genrel5_2)
  - no multi-Region agent hosting (genrel5_3)

  The VPC-endpoint one follows from having no VPC: endpoints would add one, plus a per-endpoint,
  per-AZ hourly charge. The two KB and agent ones follow from the single-Region shape pinned by
  SES (D-11). None of them raises the risk count, and each is listed with its reason in
  `WA-GENAI-LENS.md`.

**Revisit** at the end of week 12. Re-answer the lens for what was actually built, record a
second milestone and compare it with `RI-W01 baseline`.
