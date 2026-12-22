# A root module for the Terraform integration test: terraform_data is built
# into Terraform, so this needs no provider download and no cloud account.
# The state is local (terraform.tfstate next to this file).
variable "names" {
  type    = set(string)
  default = ["a", "b"]
}

resource "terraform_data" "item" {
  for_each = var.names
  input    = each.key
}

output "items" {
  value = sort(keys(terraform_data.item))
}
