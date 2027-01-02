variable "vpc_id" {}

output "endpoint" {
  value = "app-${var.vpc_id}"
}
