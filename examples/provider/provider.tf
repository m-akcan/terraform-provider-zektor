terraform {
  required_providers {
    zektor = {
      source  = "m-akcan/zektor"
      version = "~> 0.1"
    }
  }
}

# Reads the access token from ZEKTOR_TOKEN. Create one under
# Settings → Access tokens in the Zektor dashboard.
provider "zektor" {}
