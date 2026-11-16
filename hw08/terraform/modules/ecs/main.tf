# ECS cluster, the cart API service, and a one-off test runner task.
# No Container Insights (extra CloudWatch cost); the free AWS/ECS
# CPUUtilization / MemoryUtilization service metrics are enough.

resource "aws_ecs_cluster" "this" {
  name = "${var.service_name}-cluster"

  setting {
    name  = "containerInsights"
    value = "disabled"
  }
}

resource "aws_ecs_task_definition" "api" {
  family                   = "${var.service_name}-task"
  network_mode             = "awsvpc"
  requires_compatibilities = ["FARGATE"]
  cpu                      = var.cpu
  memory                   = var.memory
  execution_role_arn       = var.execution_role_arn
  task_role_arn            = var.task_role_arn

  container_definitions = jsonencode([{
    name         = "${var.service_name}-container"
    image        = var.image
    essential    = true
    portMappings = [{ containerPort = var.container_port }]

    # One image, three backends. Switching = change DB_BACKEND and re-apply.
    environment = [for k, v in var.environment : { name = k, value = v }]

    # DB password comes from SSM Parameter Store, never from plain env.
    secrets = [for k, v in var.secrets : { name = k, valueFrom = v }]

    logConfiguration = {
      logDriver = "awslogs"
      options = {
        "awslogs-group"         = var.log_group_name
        "awslogs-region"        = var.region
        "awslogs-stream-prefix" = "api"
      }
    }
  }])
}

resource "aws_ecs_service" "api" {
  name            = var.service_name
  cluster         = aws_ecs_cluster.this.id
  task_definition = aws_ecs_task_definition.api.arn
  desired_count   = var.ecs_count
  launch_type     = "FARGATE"

  # Replace the task in place on a backend switch: stop old, start new.
  # Avoids briefly paying for two tasks and keeps the RDS pool count low.
  deployment_minimum_healthy_percent = 0
  deployment_maximum_percent         = 100

  network_configuration {
    subnets          = var.subnet_ids
    security_groups  = var.security_group_ids
    assign_public_ip = true # pull from ECR without a NAT gateway
  }
}

# Runs tests/load_test.py and tests/consistency_test.py from inside the VPC,
# so measured latency is service + database, not my home internet.
resource "aws_ecs_task_definition" "runner" {
  family                   = "${var.service_name}-runner"
  network_mode             = "awsvpc"
  requires_compatibilities = ["FARGATE"]
  cpu                      = var.runner_cpu
  memory                   = var.runner_memory
  execution_role_arn       = var.execution_role_arn
  task_role_arn            = var.task_role_arn

  container_definitions = jsonencode([{
    name      = "runner"
    image     = var.runner_image
    essential = true
    logConfiguration = {
      logDriver = "awslogs"
      options = {
        "awslogs-group"         = var.log_group_name
        "awslogs-region"        = var.region
        "awslogs-stream-prefix" = "runner"
      }
    }
  }])
}
