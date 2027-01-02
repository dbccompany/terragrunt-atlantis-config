include "envcommon" {
  path = "../../_envcommon/vpc.hcl"
}

terraform {
  source = "../../modules/vpc"
}
