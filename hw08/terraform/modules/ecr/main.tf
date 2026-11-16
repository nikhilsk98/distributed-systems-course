# ECR repo with a lifecycle policy that keeps only the newest image.
# force_delete lets `terraform destroy` remove it even with images inside.
resource "aws_ecr_repository" "this" {
  name                 = var.repository_name
  force_delete         = true
  image_tag_mutability = "MUTABLE"
}

resource "aws_ecr_lifecycle_policy" "keep_latest" {
  repository = aws_ecr_repository.this.name
  policy = jsonencode({
    rules = [{
      rulePriority = 1
      description  = "Keep only the most recent image"
      selection = {
        tagStatus   = "any"
        countType   = "imageCountMoreThan"
        countNumber = 1
      }
      action = { type = "expire" }
    }]
  })
}
