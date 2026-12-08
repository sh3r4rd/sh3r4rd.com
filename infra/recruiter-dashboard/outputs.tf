output "s3_bucket_name" {
  description = "Name of the S3 bucket for raw email storage."
  value       = module.s3.bucket_name
}

output "s3_bucket_arn" {
  description = "ARN of the S3 bucket for raw email storage."
  value       = module.s3.bucket_arn
}

output "archive_kms_key_arn" {
  description = "ARN of the KMS key for archive/ and evals/. Pass it to --sse-kms-key-id and to the backfill command. Multipart uploads (aws s3 cp above 8 MB by default) are denied, because UploadPart carries no key header: raise --multipart-threshold or use s3api put-object."
  value       = module.s3.archive_kms_key_arn
}

output "dynamodb_table_name" {
  description = "Name of the DynamoDB table for parsed recruiter data."
  value       = module.dynamodb.table_name
}

output "dynamodb_table_arn" {
  description = "ARN of the DynamoDB table."
  value       = module.dynamodb.table_arn
}

output "email_parser_function_name" {
  description = "Name of the email parser Lambda function."
  value       = module.lambda_email_parser.function_name
}

output "email_parser_function_arn" {
  description = "ARN of the email parser Lambda function."
  value       = module.lambda_email_parser.function_arn
}

output "api_handler_function_name" {
  description = "Name of the API handler Lambda function."
  value       = module.lambda_api_handler.function_name
}

output "api_handler_invoke_arn" {
  description = "Invoke ARN of the API handler Lambda (for API Gateway)."
  value       = module.lambda_api_handler.invoke_arn
}

output "api_endpoint" {
  description = "Full invoke URL of the API Gateway prod stage."
  value       = module.api_gateway.api_endpoint
}

output "dashboard_api_url" {
  description = "HTTPS URL of the custom subdomain fronting the dashboard API."
  value       = module.api_gateway.custom_domain_url
}

output "ses_domain_verification_id" {
  description = "The verified SES domain name (resource exists only after verification succeeds)."
  value       = module.ses.domain_verification_id
}
