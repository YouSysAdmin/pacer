# SPDX-License-Identifier: LicenseRef-DSL-1.0
# Deferred Source License (DSL)
# Pacer, Copyright (c) 2026 YouSysAdmin

# Long-lived secrets of the host. They stay out of user-data, which
# anyone with ec2:DescribeInstanceAttribute can read, and out of the
# terraform state (write-only argument). Secrets Manager and not SSM
# Parameter Store, because the AWS ReadOnlyAccess policy can read SSM
# parameters.
locals {
  host_secrets = jsonencode({ for k, v in {
    PACER_AUTH_JWT_SECRET             = var.jwt_secret
    PACER_GITHUB_WEBHOOK_SECRET       = var.webhook_secret
    PACER_GITHUB_CALLBACK_HMAC_SECRET = var.callback_hmac_secret
    PACER_AUTH_OIDC_CLIENT_SECRET     = var.oidc_client_secret
    github_app_private_key            = var.github_app_private_key
    tls_cert_pem                      = var.tls_cert_pem
    tls_key_pem                       = var.tls_key_pem
  } : k => v if v != "" })
}

resource "aws_secretsmanager_secret" "host" {
  name_prefix = "${var.name_prefix}-host-"
  description = "Pacer host secrets, read by the pacer systemd unit on every start."
  tags        = var.tags
}

resource "aws_secretsmanager_secret_version" "host" {
  secret_id        = aws_secretsmanager_secret.host.id
  secret_string_wo = local.host_secrets

  # Terraform cannot compare a write-only value. This number changes with
  # it, and 28 bits of a hash tell nothing useful about the secrets.
  secret_string_wo_version = nonsensitive(parseint(substr(sha256(local.host_secrets), 0, 7), 16))
}

data "aws_iam_policy_document" "host_secrets" {
  statement {
    actions   = ["secretsmanager:GetSecretValue"]
    resources = [aws_secretsmanager_secret.host.arn]
  }
}

resource "aws_iam_role_policy" "host_secrets" {
  name   = "read-host-secrets"
  role   = aws_iam_role.orchestrator.id
  policy = data.aws_iam_policy_document.host_secrets.json
}
