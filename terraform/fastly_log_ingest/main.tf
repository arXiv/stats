terraform {
  required_version = "~> 1.13"
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 7.2"
    }
  }
  backend "gcs" {
    prefix = "stats-fastly-log-ingest"
  }
}

provider "google" {
  project = var.gcp_project_id # default inherited by all resources
  region  = var.gcp_region     # default inherited by all resources
}

### service account ###

resource "google_service_account" "account" {
  account_id   = "fastly-log-ingest-run"
  display_name = "Service account that the fastly-log-ingest worker pool runs as"
}

resource "google_pubsub_subscription_iam_member" "subscriber" {
  subscription = var.subscription_id
  role         = "roles/pubsub.subscriber"
  member       = "serviceAccount:${google_service_account.account.email}"
}

resource "google_project_iam_member" "logs_writer" {
  project = var.gcp_project_id
  role    = "roles/logging.logWriter"
  member  = "serviceAccount:${google_service_account.account.email}"
}

### cloud run worker pool ###

# A worker pool has no URL and gets no requests. Its instances run all the time and pull from
# Pub/Sub. It does not scale with the backlog: change instance_count instead.
resource "google_cloud_run_v2_worker_pool" "pool" {
  name     = "fastly-log-ingest"
  location = var.gcp_region

  labels = {
    arxiv-system    = "infrastructure"
    arxiv-subsystem = "inf-fastly"
  }

  scaling {
    manual_instance_count = var.instance_count
  }

  template {
    service_account = google_service_account.account.email
    containers {
      image = var.image_path
      resources {
        limits = {
          cpu    = "1"
          memory = "512Mi"
        }
      }
      env {
        name  = "PROJECT_ID"
        value = var.gcp_project_id
      }
      env {
        name  = "SUBSCRIPTION_ID"
        value = var.subscription_id
      }
      env {
        name  = "LOGGER_NAME"
        value = var.logger_name
      }
    }
  }

  # An instance that starts without these roles exits.
  depends_on = [
    google_pubsub_subscription_iam_member.subscriber,
    google_project_iam_member.logs_writer,
  ]
}

### alerting ###

resource "google_monitoring_alert_policy" "error_alert" {
  display_name = "${google_cloud_run_v2_worker_pool.pool.name} logging errors"
  combiner     = "OR"
  severity     = "ERROR"

  conditions {
    display_name = "Cloud Run error log"
    condition_matched_log {
      filter = "resource.type=\"cloud_run_worker_pool\" AND severity>=ERROR AND resource.labels.worker_pool_name=\"${google_cloud_run_v2_worker_pool.pool.name}\""
    }
  }

  alert_strategy {
    notification_rate_limit {
      period = "300s" # limit notifications to every 5 minutes
    }
  }

  notification_channels = [
    "projects/${var.gcp_project_id}/notificationChannels/${var.slack_channel_id}"
  ]

  documentation {
    content   = "Cloud Run worker pool ${google_cloud_run_v2_worker_pool.pool.name} has reported an error - see logs."
    mime_type = "text/markdown"
  }
}

resource "google_monitoring_alert_policy" "backlog_alert" {
  display_name = "${google_cloud_run_v2_worker_pool.pool.name} is falling behind"
  combiner     = "OR"
  severity     = "ERROR"

  conditions {
    display_name = "Oldest message waiting more than 10 minutes"
    condition_threshold {
      filter          = "metric.type=\"pubsub.googleapis.com/subscription/oldest_unacked_message_age\" AND resource.type=\"pubsub_subscription\" AND resource.labels.subscription_id=\"${var.subscription_id}\""
      comparison      = "COMPARISON_GT"
      threshold_value = 600
      duration        = "300s"
      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_MAX"
      }
    }
  }

  notification_channels = [
    "projects/${var.gcp_project_id}/notificationChannels/${var.slack_channel_id}"
  ]

  documentation {
    content   = "Fastly logs are arriving faster than they are written, or not being written at all. Check the errors in the ${google_cloud_run_v2_worker_pool.pool.name} worker pool's logs. If there are none, raise instance_count in terraform/fastly_log_ingest."
    mime_type = "text/markdown"
  }
}
