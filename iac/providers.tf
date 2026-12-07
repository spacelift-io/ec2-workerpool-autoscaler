terraform {
  required_providers {
    # HashiCorp's release signing keys were reported stolen on 2026-12-05. Take only releases from before the keys could have been exposed.
    archive = {
      source  = "hashicorp/archive"
      version = "2.8.1"
    }

    aws = {
      source  = "hashicorp/aws"
      version = "6.74.0"
    }

    null = {
      source  = "hashicorp/null"
      version = "3.3.2"
    }
  }
}
