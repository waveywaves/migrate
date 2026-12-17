mock_provider "google" {
  mock_resource "google_service_account" {
    defaults = {
      email  = "m2sh-rehearsal@example-project.iam.gserviceaccount.com"
      member = "serviceAccount:m2sh-rehearsal@example-project.iam.gserviceaccount.com"
    }
  }
  mock_resource "google_compute_address" {
    defaults = {
      address = "192.0.2.1"
    }
  }
}

variables {
  project_id = "example-project"
  region     = "us-central1"
  zone       = "us-central1-a"
  stage      = "rehearsal"
}

run "iap_by_default" {
  command = plan
  assert {
    condition = (
      google_project_service.api["cloudresourcemanager"].service == "cloudresourcemanager.googleapis.com" &&
      alltrue([for role in ["roles/cloudsql.client", "roles/cloudsql.instanceUser"] :
        one(google_project_iam_member.sql[role].condition).expression == "resource.service == 'sqladmin.googleapis.com' && resource.name == 'projects/example-project/instances/m2sh-rehearsal'"
      ])
    )
    error_message = "Both proxy grants must be limited to the stage's SQL instance."
  }
  assert {
    condition = (
      output.cloud_url == "http://127.0.0.1:3210" &&
      output.site_url == "http://127.0.0.1:3211" &&
      one(google_compute_firewall.ingress.source_ranges) == "35.235.240.0/20" &&
      one(google_compute_firewall.ingress.allow).protocol == "tcp" &&
      toset(one(google_compute_firewall.ingress.allow).ports) == toset(["3210", "3211"])
    )
    error_message = "Only IAP may reach the two matching tunnel ports."
  }
}

run "tls_with_domain" {
  command = plan
  variables {
    domain = "dev.example.com"
  }
  assert {
    condition = (
      output.cloud_url == "https://cloud.dev.example.com" &&
      output.site_url == "https://site.dev.example.com" &&
      toset(one(google_compute_firewall.ingress.allow).ports) == toset(["80", "443"])
    )
    error_message = "Only Caddy ports should be public."
  }
}
