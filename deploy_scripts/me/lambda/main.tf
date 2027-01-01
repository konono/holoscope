terraform {
  backend "s3" {
    bucket         = "holoscope-terraform-state"
    key            = "me/terraform.tfstate"
    region         = "ap-northeast-1"
    dynamodb_table = "holoscope-terraform-lock"
  }
}

# 認証情報は AWS_PROFILE で指定する
provider "aws" {
  region = "ap-northeast-1"
}

data "aws_caller_identity" "current" {}

# Variables
variable "system_name" {
  default = "terraform-lambda-me"
}

# Archive
data "archive_file" "layer_zip" {
  type        = "zip"
  source_dir  = "build/layer"
  output_path = "lambda/layer.zip"
}
data "archive_file" "function_zip" {
  type        = "zip"
  source_dir  = "build/function"
  output_path = "lambda/function.zip"
}

# Layer
resource "aws_lambda_layer_version" "lambda_layer" {
  layer_name       = "${var.system_name}_lambda_layer"
  filename         = data.archive_file.layer_zip.output_path
  source_code_hash = data.archive_file.layer_zip.output_base64sha256

  # 切り替えが終わるまで、使用中の古い layer を消さない
  lifecycle {
    create_before_destroy = true
  }
}

# Function
resource "aws_lambda_function" "hololine_me" {
  function_name    = var.system_name
  handler          = "run.lambda_handler"
  filename         = data.archive_file.function_zip.output_path
  runtime          = "python3.13"
  role             = aws_iam_role.lambda_iam_role.arn
  source_code_hash = data.archive_file.function_zip.output_base64sha256
  layers           = [aws_lambda_layer_version.lambda_layer.arn]
  # メモリに比例して CPU が割り当てられる。128MB では1回25秒以上かかっていた
  memory_size = 512
  timeout     = 120
}

# cloudwatch event rule
resource "aws_cloudwatch_event_rule" "hololine_me_event_rule" {
  name                = "${var.system_name}_holoscope_scheduler"
  description         = "Run holoscope every 15 minutes"
  schedule_expression = "cron(4/15 0-17,21-23 * * ? *)"
}

# cloudwatch event target
resource "aws_cloudwatch_event_target" "hololine_me_event_target" {
  rule      = aws_cloudwatch_event_rule.hololine_me_event_rule.name
  target_id = "hololine_me"
  arn       = aws_lambda_function.hololine_me.arn
}

# Permission
resource "aws_lambda_permission" "allow_cloudwatch_to_call_holoscope" {
  statement_id  = "AllowExecutionFromCloudWatch"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.hololine_me.function_name
  principal     = "events.amazonaws.com"
  source_arn    = aws_cloudwatch_event_rule.hololine_me_event_rule.arn
}

# Role
resource "aws_iam_role" "lambda_iam_role" {
  name = "${var.system_name}_iam_role"

  assume_role_policy = <<POLICY
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Action": "sts:AssumeRole",
      "Principal": {
        "Service": "lambda.amazonaws.com"
      },
      "Effect": "Allow",
      "Sid": ""
    }
  ]
}
POLICY
}

# Policy
resource "aws_iam_role_policy" "lambda_access_policy" {
  name = "${var.system_name}_lambda_access_policy"
  role = aws_iam_role.lambda_iam_role.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["dynamodb:GetItem", "dynamodb:Query", "dynamodb:UpdateItem"]
        Resource = "arn:aws:dynamodb:ap-northeast-1:${data.aws_caller_identity.current.account_id}:table/holoscope"
      },
      {
        Effect   = "Allow"
        Action   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "arn:aws:logs:ap-northeast-1:${data.aws_caller_identity.current.account_id}:log-group:/aws/lambda/${var.system_name}:*"
      },
    ]
  })
}
