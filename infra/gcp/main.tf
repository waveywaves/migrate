terraform {
  required_version = ">= 1.9"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 7.0"
    }
  }
}

variable "project_id" {
  type = string
  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]$", var.project_id))
    error_message = "Use the Google project ID, not the project number."
  }
}

variable "region" {
  type = string
  validation {
    condition     = can(regex("^[a-z]+-[a-z]+[0-9]+$", var.region))
    error_message = "Use a region such as us-central1."
  }
}

variable "stage" {
  type = string
  validation {
    condition     = can(regex("^[a-z0-9]([a-z0-9-]{0,21}[a-z0-9])?$", var.stage))
    error_message = "Use 1-23 lowercase letters, digits or internal hyphens."
  }
}

variable "zone" {
  type    = string
  default = ""
  validation {
    condition     = var.zone == "" || can(regex("^[a-z]+-[a-z]+[0-9]+-[a-z]$", var.zone))
    error_message = "Use a zone such as us-central1-a."
  }
}

variable "domain" {
  type    = string
  default = ""
  validation {
    condition     = var.domain == "" || (length(var.domain) <= 247 && can(regex("^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\\.)+[a-z]{2,63}$", var.domain)))
    error_message = "Use a lowercase DNS suffix without scheme, path or trailing dot."
  }
}

provider "google" {
  project = var.project_id
  region  = var.region
}

locals {
  name      = "m2sh-${var.stage}"
  zone      = var.zone == "" ? sort(data.google_compute_zones.regional[0].names)[0] : var.zone
  private   = var.domain == ""
  cloud_url = local.private ? "http://127.0.0.1:3210" : "https://cloud.${var.domain}"
  site_url  = local.private ? "http://127.0.0.1:3211" : "https://site.${var.domain}"
}

resource "google_project_service" "api" {
  for_each           = toset(["cloudresourcemanager", "compute", "iam", "iap", "sqladmin", "secretmanager"])
  service            = "${each.key}.googleapis.com"
  disable_on_destroy = false
}

data "google_compute_zones" "regional" {
  count      = var.zone == "" ? 1 : 0
  region     = var.region
  depends_on = [google_project_service.api]
}

resource "google_compute_network" "convex" {
  name                    = local.name
  auto_create_subnetworks = false
  depends_on              = [google_project_service.api]
}

resource "google_compute_subnetwork" "convex" {
  name          = local.name
  network       = google_compute_network.convex.id
  ip_cidr_range = "10.42.0.0/24"
}

resource "google_compute_address" "convex" {
  name       = local.name
  depends_on = [google_project_service.api]
}

resource "google_compute_firewall" "ingress" {
  name                    = local.name
  network                 = google_compute_network.convex.id
  target_service_accounts = [google_service_account.vm.email]
  source_ranges           = local.private ? ["35.235.240.0/20"] : ["0.0.0.0/0"]
  allow {
    protocol = "tcp"
    ports    = local.private ? ["3210", "3211"] : ["80", "443"]
  }
}

resource "google_service_account" "vm" {
  account_id = local.name
  depends_on = [google_project_service.api]
}

resource "google_project_iam_member" "sql" {
  for_each = toset(["roles/cloudsql.client", "roles/cloudsql.instanceUser"])
  project  = var.project_id
  role     = each.key
  member   = google_service_account.vm.member
  # Cloud SQL IAM conditions address instances, not PostgreSQL databases.
  condition {
    title      = "${local.name}-only"
    expression = "resource.service == 'sqladmin.googleapis.com' && resource.name == 'projects/${var.project_id}/instances/${google_sql_database_instance.pg.name}'"
  }
  depends_on = [google_project_service.api["cloudresourcemanager"]]
}

resource "google_sql_database_instance" "pg" {
  name                = local.name
  database_version    = "POSTGRES_16"
  deletion_protection = true
  depends_on          = [google_project_service.api]
  settings {
    edition                     = "ENTERPRISE"
    tier                        = "db-custom-1-3840"
    connector_enforcement       = "REQUIRED"
    deletion_protection_enabled = true
    ip_configuration {
      ipv4_enabled = true
      ssl_mode     = "ENCRYPTED_ONLY"
    }
    backup_configuration {
      enabled                        = true
      point_in_time_recovery_enabled = true
    }
    database_flags {
      name  = "cloudsql.iam_authentication"
      value = "on"
    }
  }
}

resource "google_sql_database" "convex" {
  name     = "convex_self_hosted"
  instance = google_sql_database_instance.pg.name
  lifecycle {
    prevent_destroy = true
  }
}

resource "google_sql_user" "convex" {
  name           = trimsuffix(google_service_account.vm.email, ".gserviceaccount.com")
  instance       = google_sql_database_instance.pg.name
  type           = "CLOUD_IAM_SERVICE_ACCOUNT"
  database_roles = ["cloudsqlsuperuser"]
  depends_on     = [google_project_iam_member.sql]
}

resource "google_secret_manager_secret" "admin" {
  secret_id  = "${local.name}-admin"
  depends_on = [google_project_service.api]
  replication {
    auto {}
  }
  lifecycle {
    prevent_destroy = true
  }
}

resource "google_secret_manager_secret_iam_member" "publish" {
  secret_id = google_secret_manager_secret.admin.id
  role      = "roles/secretmanager.secretVersionAdder"
  member    = google_service_account.vm.member
}

resource "google_compute_disk" "data" {
  name       = "${local.name}-data"
  zone       = local.zone
  type       = "pd-balanced"
  size       = 50
  depends_on = [google_project_service.api]
  lifecycle {
    prevent_destroy = true
    precondition {
      condition     = startswith(local.zone, "${var.region}-")
      error_message = "The disk zone must be in the selected region."
    }
  }
}

resource "google_compute_instance" "convex" {
  name         = local.name
  zone         = local.zone
  machine_type = "e2-standard-2"
  boot_disk {
    initialize_params {
      image = "debian-cloud/debian-12"
      size  = 20
    }
  }
  attached_disk {
    source      = google_compute_disk.data.id
    device_name = "convex-data"
    mode        = "READ_WRITE"
  }
  network_interface {
    subnetwork = google_compute_subnetwork.convex.id
    access_config {
      nat_ip = google_compute_address.convex.address
    }
  }
  service_account {
    email  = google_service_account.vm.email
    scopes = ["cloud-platform"]
  }
  metadata = {
    block-project-ssh-keys = "TRUE"
  }
  metadata_startup_script = templatefile("${path.module}/startup.sh.tftpl", {
    cloud_url  = local.cloud_url
    site_url   = local.site_url
    private    = local.private
    connection = google_sql_database_instance.pg.connection_name
    username   = urlencode(google_sql_user.convex.name)
    secret     = google_secret_manager_secret.admin.id
  })
  depends_on = [google_sql_database.convex, google_secret_manager_secret_iam_member.publish, google_compute_firewall.ingress]
}

output "cloud_url" {
  value = local.cloud_url
}
output "site_url" {
  value = local.site_url
}
output "admin_secret" {
  value = google_secret_manager_secret.admin.secret_id
}
output "instance_name" {
  value = google_compute_instance.convex.name
}
output "zone" {
  value = local.zone
}
output "public_ip" {
  value = google_compute_address.convex.address
}
