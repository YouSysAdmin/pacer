# SPDX-License-Identifier: LicenseRef-DSL-1.0
# Deferred Source License (DSL)
# Pacer, Copyright (c) 2026 YouSysAdmin

# Run with: terraform init && terraform test
# AWS is mocked, so no credentials are needed and nothing is created.
mock_provider "aws" {
  mock_data "aws_iam_policy_document" { defaults = { json = "{}" } }
  mock_data "aws_caller_identity" { defaults = { account_id = "123456789012" } }
  mock_resource "aws_secretsmanager_secret" { defaults = { arn = "arn:aws:secretsmanager:us-east-1:123456789012:secret:pacer-host-abc", id = "arn:aws:secretsmanager:us-east-1:123456789012:secret:pacer-host-abc" } }
  mock_resource "aws_iam_role" { defaults = { arn = "arn:aws:iam::123456789012:role/x" } }
  mock_resource "aws_iam_policy" { defaults = { arn = "arn:aws:iam::123456789012:policy/x" } }
}
variables {
  vpc_id                 = "vpc-1"
  subnet_id              = "subnet-1"
  region                 = "us-east-1"
  pacer_version          = "v9.9.9"
  public_url             = "https://p.example.com"
  tls_mode               = "manual"
  tls_cert_pem           = "CANARY-cert"
  tls_key_pem            = "CANARY-tlskey"
  operator_email         = "o@example.com"
  github_app_id          = "1"
  github_app_private_key = "CANARY-pem"
  webhook_secret         = "CANARY-webhook"
  callback_hmac_secret   = "CANARY-hmac-xxxxxxxxxxxxxxxxxxxxxxxxxxx"
  jwt_secret             = "CANARY-jwt-xxxxxxxxxxxxxxxxxxxxxxxxxxxx"
  oidc_client_secret     = "CANARY-oidc"
  runners                = { a = {}, cw = { enable_cloudwatch_logs = true }, sh = { enable_ssm = true } }
}
run "apply" {
  command = apply
  assert {
    condition     = !strcontains(aws_instance.pacer.user_data, "CANARY") && length(aws_instance.pacer.user_data) < 16384
    error_message = "secret in user-data or too long"
  }
  assert {
    condition     = join(",", keys(aws_iam_role_policy.runner_ssm)) == "sh" && join(",", keys(aws_iam_role_policy.runner_cloudwatch)) == "cw" && length(aws_iam_role_policy.host_ssm) == 0
    error_message = "policies"
  }
  assert {
    condition     = aws_secretsmanager_secret_version.host.secret_string_wo == null && aws_secretsmanager_secret_version.host.secret_string_wo_version > 0
    error_message = "secret in state"
  }
}
