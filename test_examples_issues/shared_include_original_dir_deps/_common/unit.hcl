terraform {
  source = "git::https://example.com/modules.git//m?ref=v1"
}

locals {
  helper                      = read_terragrunt_config("${dirname(find_in_parent_folders("root.hcl"))}/_common/helper.hcl").locals
  extra_atlantis_dependencies = local.helper.extra_atlantis_dependencies
}
