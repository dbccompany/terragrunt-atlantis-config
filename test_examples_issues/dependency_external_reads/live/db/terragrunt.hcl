terraform {
  source = "../../modules/db"
}

dependency "app" {
  config_path = "../app"
  mock_outputs = {
    endpoint = "app-mock"
  }
}

inputs = {
  endpoint = dependency.app.outputs.endpoint
}
