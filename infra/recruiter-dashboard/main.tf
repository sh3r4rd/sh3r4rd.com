terraform {
  required_version = ">= 1.10.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 6.22.0" # rule.blocked_encryption_types on aws_s3_bucket_server_side_encryption_configuration
    }
    archive = {
      source  = "hashicorp/archive"
      version = ">= 2.4.0"
    }
  }

  backend "s3" {
    bucket       = "sh3r4rd-terraform-state"
    key          = "recruiter-dashboard/terraform.tfstate"
    region       = "us-east-1"
    encrypt      = true
    use_lockfile = true # S3-native state locking (replaces deprecated dynamodb_table)
  }
}

provider "aws" {
  region = var.aws_region

  default_tags {
    tags = var.default_tags
  }
}

data "aws_caller_identity" "current" {}

locals {
  s3_key_prefix = "incoming"

  # Shared by module.budget and the import block below, so the imported budget
  # and the configured one can't drift apart by name.
  budget_name = "Monthly Budget"
}

# ---------------------------------------------------------------------------
# Module: S3 — Raw email storage
# ---------------------------------------------------------------------------
module "s3" {
  source = "./modules/s3"

  bucket_name               = var.email_bucket_name
  lifecycle_expiration_days = var.s3_lifecycle_expiration_days
  aws_account_id            = data.aws_caller_identity.current.account_id
  aws_region                = var.aws_region
  archive_kms_alias         = "alias/${var.project_name}-archive"
}

# ---------------------------------------------------------------------------
# Module: DynamoDB — Parsed recruiter data
# ---------------------------------------------------------------------------
module "dynamodb" {
  source = "./modules/dynamodb"

  table_name = var.dynamodb_table_name
}

# ---------------------------------------------------------------------------
# Module: Lambda — Email Parser
# ---------------------------------------------------------------------------
module "lambda_email_parser" {
  source = "./modules/lambda"

  function_name                  = "${var.project_name}-email-parser"
  description                    = "Parses forwarded recruiter emails from S3 and stores data in DynamoDB"
  source_dir                     = "${path.module}/lambda-src/email-parser"
  package_dir                    = "${path.module}/.build/email-parser"
  handler                        = "bootstrap"
  role_arn                       = module.iam.email_parser_role_arn
  memory_size                    = 128
  timeout                        = 30
  reserved_concurrent_executions = 2
  log_retention_days             = var.log_retention_days

  environment_variables = {
    RECRUITER_TABLE     = module.dynamodb.table_name
    EMAIL_BUCKET        = module.s3.bucket_name
    S3_KEY_PREFIX       = local.s3_key_prefix
    SSM_OPENAI_KEY_NAME = var.ssm_openai_key_name
    ARCHIVE_KMS_KEY_ARN = module.s3.archive_kms_key_arn
  }
}

# ---------------------------------------------------------------------------
# Module: Lambda — API Handler
# ---------------------------------------------------------------------------
module "lambda_api_handler" {
  source = "./modules/lambda"

  function_name                  = "${var.project_name}-api-handler"
  description                    = "Serves the recruiter dashboard REST API with anonymized responses"
  source_dir                     = "${path.module}/lambda-src/api-handler"
  package_dir                    = "${path.module}/.build/api-handler"
  handler                        = "bootstrap"
  role_arn                       = module.iam.api_handler_role_arn
  memory_size                    = 128
  timeout                        = 10
  reserved_concurrent_executions = 5
  log_retention_days             = var.log_retention_days

  environment_variables = {
    RECRUITER_TABLE    = module.dynamodb.table_name
    CORS_ALLOW_ORIGIN  = var.cors_allowed_origin
    COMPANY_INDEX_NAME = "recruiter-index"
    DATE_INDEX_NAME    = "date-index"
  }
}

# ---------------------------------------------------------------------------
# Module: API Gateway — REST API with Lambda proxy integration
# ---------------------------------------------------------------------------
module "api_gateway" {
  source = "./modules/api-gateway"

  api_name                  = "${var.project_name}-api"
  api_handler_invoke_arn    = module.lambda_api_handler.invoke_arn
  api_handler_function_name = module.lambda_api_handler.function_name
  cors_allowed_origin       = var.cors_allowed_origin
  custom_domain_name        = var.dashboard_api_domain
  hosted_zone_id            = var.hosted_zone_id
}

# ---------------------------------------------------------------------------
# Module: SES — Email receiving
# ---------------------------------------------------------------------------
module "ses" {
  source = "./modules/ses"

  ses_domain                 = var.ses_domain
  ses_recipient              = var.ses_recipient
  aws_region                 = var.aws_region
  hosted_zone_id             = var.hosted_zone_id
  s3_bucket_name             = module.s3.bucket_name
  s3_key_prefix              = "${local.s3_key_prefix}/"
  email_parser_function_arn  = module.lambda_email_parser.function_arn
  email_parser_function_name = module.lambda_email_parser.function_name
}

# ---------------------------------------------------------------------------
# Module: IAM — Least-privilege roles for both Lambdas
# ---------------------------------------------------------------------------
module "iam" {
  source = "./modules/iam"

  project_name        = var.project_name
  s3_bucket_arn       = module.s3.bucket_arn
  archive_kms_key_arn = module.s3.archive_kms_key_arn
  dynamodb_table_arn  = module.dynamodb.table_arn
  dynamodb_gsi_arns = [
    module.dynamodb.recruiter_index_arn,
    module.dynamodb.date_index_arn,
  ]
  email_parser_function_name = "${var.project_name}-email-parser"
  api_handler_function_name  = "${var.project_name}-api-handler"
  ssm_openai_key_name        = var.ssm_openai_key_name
}

# ---------------------------------------------------------------------------
# Module: Monitoring — CloudWatch alarms, SNS alerts topic
# ---------------------------------------------------------------------------
module "monitoring" {
  source = "./modules/monitoring"

  project_name               = var.project_name
  alert_email                = var.alert_email
  email_parser_function_name = module.lambda_email_parser.function_name
  api_handler_function_name  = module.lambda_api_handler.function_name
}

# ---------------------------------------------------------------------------
# Module: Budget — AWS Budgets + Bedrock Cost Anomaly Detection (D-09)
# ---------------------------------------------------------------------------
module "budget" {
  source = "./modules/budget"

  budget_name        = local.budget_name
  monthly_budget_usd = var.monthly_budget_usd
  sns_topic_arn      = module.monitoring.sns_topic_arn
  aws_account_id     = data.aws_caller_identity.current.account_id
}

# The "Monthly Budget" budget was created in the console. Adopt it instead of
# creating a second budget. Safe to delete this block once it has been applied.
import {
  to = module.budget.aws_budgets_budget.monthly
  id = "${data.aws_caller_identity.current.account_id}:${local.budget_name}"
}
