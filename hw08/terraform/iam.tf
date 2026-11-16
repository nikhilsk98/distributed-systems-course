# Least-privilege task policy for the cart API.
#
# AWS Academy Learner Lab blocks iam:CreateRole / iam:PutRolePolicy, so I
# can't attach this; the tasks run as the shared LabRole instead. The
# document is still rendered (data sources cost nothing and create nothing)
# and printed as an output, so it's reviewable and ready to attach in a
# normal account.
data "aws_iam_policy_document" "cart_api_task" {
  statement {
    sid = "CartTableItemAccess"
    actions = [
      "dynamodb:GetItem",
      "dynamodb:PutItem",
      "dynamodb:UpdateItem",
    ]
    resources = [module.dynamodb.table_arn]
  }

  statement {
    sid       = "CustomerHistoryQuery"
    actions   = ["dynamodb:Query"]
    resources = ["${module.dynamodb.table_arn}/index/customer_created_idx"]
  }

  statement {
    sid       = "CartTableHealthCheck"
    actions   = ["dynamodb:DescribeTable"]
    resources = [module.dynamodb.table_arn]
  }
}

# What the execution role needs to inject DB_PASSWORD at task start.
data "aws_iam_policy_document" "cart_api_execution_ssm" {
  statement {
    actions   = ["ssm:GetParameters"]
    resources = [module.rds.password_parameter_arn]
  }
  statement {
    actions   = ["kms:Decrypt"]
    resources = ["arn:aws:kms:${var.aws_region}:*:alias/aws/ssm"]
  }
}
