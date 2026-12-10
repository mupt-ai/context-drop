terraform {
  required_version = "~> 1.11"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 6.0"
    }
  }

  # The state bucket is made by hand once and named at init:
  #   terraform init -backend-config="bucket=NAME"
  backend "gcs" {
    prefix = "context-drop"
  }
}

provider "google" {
  project = var.project
  region  = var.region
}
