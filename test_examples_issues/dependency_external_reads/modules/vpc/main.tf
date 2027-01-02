variable "cidr" {}

output "id" {
  value = "vpc-${var.cidr}"
}

module "waf" {
  source = "../waf"
}
