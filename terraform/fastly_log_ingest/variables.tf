variable "gcp_project_id" {
  description = "GCP Project ID corresponding to environment"
  type        = string
}

variable "gcp_region" {
  description = "GCP Region for resource deployments"
  type        = string
}

variable "image_path" {
  description = "Path to the container image in Artifact Registry"
  type        = string
}

variable "subscription_id" {
  description = "Existing Pub/Sub subscription to read Fastly log lines from"
  type        = string
}

variable "logger_name" {
  description = "Cloud Logging log to write to"
  type        = string
}

variable "instance_count" {
  description = "Instances to run, all the time. 0 stops the service"
  type        = number
}

variable "slack_channel_id" {
  description = "Channel ID for slack notification channel resource"
  type        = string
}
