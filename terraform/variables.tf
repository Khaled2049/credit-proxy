variable "project_id" {
  description = "GCP Project ID"
  type        = string
  default     = "story-6f89f"
}

variable "region" {
  description = "GCP region"
  type        = string
  default     = "us-central1"
}

variable "artifact_registry_repo" {
  description = "Artifact Registry repository name"
  type        = string
  default     = "credit-proxy"
}

variable "gateway_image" {
  description = "Docker image URI for the gateway service"
  type        = string
  validation {
    condition     = length(var.gateway_image) > 0
    error_message = "gateway_image cannot be empty"
  }
}

variable "usage_image" {
  description = "Docker image URI for the usage service"
  type        = string
  validation {
    condition     = length(var.usage_image) > 0
    error_message = "usage_image cannot be empty"
  }
}

variable "llmproxy_image" {
  description = "Docker image URI for the llmproxy service"
  type        = string
  validation {
    condition     = length(var.llmproxy_image) > 0
    error_message = "llmproxy_image cannot be empty"
  }
}

variable "ledger_image" {
  description = "Docker image URI for the ledger service"
  type        = string
  validation {
    condition     = length(var.ledger_image) > 0
    error_message = "ledger_image cannot be empty"
  }
}

variable "gateway_min_instances" {
  description = "Minimum Cloud Run instances for gateway (1 = always warm, avoids GFE routing loss on scale-to-zero)"
  type        = number
  default     = 1
}

variable "min_instances" {
  description = "Minimum Cloud Run instances for internal services (0 = scale to zero)"
  type        = number
  default     = 0
}

variable "max_instances" {
  description = "Maximum Cloud Run instances per service"
  type        = number
  default     = 5
}

variable "gateway_memory" {
  type    = string
  default = "256Mi"
}

variable "usage_memory" {
  type    = string
  default = "256Mi"
}

variable "llmproxy_memory" {
  type    = string
  default = "512Mi"
}

variable "ledger_memory" {
  type    = string
  default = "256Mi"
}

variable "llm_provider" {
  description = "Default LLM provider (gemini | openai | anthropic | ollama | mock)"
  type        = string
  default     = "gemini"
}

variable "gemini_model" {
  description = "Gemini model name used by llmproxy (e.g. gemini-3.5-flash-lite)"
  type        = string
  default     = "gemini-3.5-flash-lite"
}

variable "route_prose_draft_model" {
  description = "Optional provider/model override for the prose_draft_v1 task route"
  type        = string
  default     = ""
}

variable "route_prose_rewrite_model" {
  description = "Optional provider/model override for the prose_rewrite_v1 task route"
  type        = string
  default     = ""
}

variable "route_next_line_model" {
  description = "Optional provider/model override for the next_line_v1 task route"
  type        = string
  default     = ""
}

variable "route_voice_analysis_model" {
  description = "Optional provider/model override for the voice_analysis_v1 task route"
  type        = string
  default     = ""
}

variable "initial_credits" {
  description = "Free credits granted to new users on first AI call"
  type        = string
  default     = "10000"
}

variable "credit_micro_usd" {
  description = "One credit's value in micro-dollars; usage is billed at each model's published price divided by this (ceil, min 1)"
  type        = string
  default     = "100"
}

variable "max_purchases_per_day_per_user" {
  description = "Max successful credit purchases per user per UTC day (usage service)"
  type        = string
  default     = "3"
}

# Top-up currently MINTS credits with no payment step (MVP). That is bounded by
# three independent caps, not by the balance itself: max_purchases_per_day_per_user
# above, MAX_AI_USAGE per user per day in the Firebase layer, and
# platform_daily_request_limit — which the usage service checks BEFORE reserving
# any per-user credits, so a minted balance cannot buy requests past the platform
# ceiling. Set this to "false" to disable top-up entirely (the usage endpoint then
# 404s and the gateway surfaces that); it is a variable rather than a hardcoded
# string so that flip needs no code change. Revisit when real payment lands.
variable "enable_purchase_api" {
  description = "Expose the credit top-up endpoint (usage service). Top-up mints credits with no payment while this is an MVP."
  type        = string
  default     = "true"
}

# Platform-wide daily credit ceiling for non-BYOK inference, enforced atomically
# in the usage service alongside platform_daily_request_limit. The request cap
# bounds how many calls are made; this bounds how large they are.
#
# Keep it above the worst case the request cap already permits (1400 requests x
# ~100 credits is ~140k) so it stays a backstop instead of quietly becoming the
# real limit on /v1/generate.
variable "platform_daily_credit_limit" {
  description = "Hard cap on platform-funded credits reserved per UTC day (usage service)."
  type        = string
  default     = "150000"
}

# Kill switch for platform-funded inference. "false" refuses platform billing at
# the gateway while leaving BYOK and force_mock working, so it degrades the
# platform rather than taking every path down. A variable, not a constant, so
# flipping it needs no code change.
variable "platform_inference_enabled" {
  description = "Allow platform-funded (non-BYOK) inference through the gateway."
  type        = string
  default     = "true"
}

# Gen 2 Firebase Functions runtime identity. The admin AI usage Function calls
# the gateway's /v1/admin routes directly; the gateway still requires an admin
# claim on the forwarded Firebase token, so this grants nothing by itself.
variable "firebase_functions_service_account" {
  description = "Firebase Functions runtime identity allowed to call the gateway."
  type        = string
  default     = "novelsync-functions@story-6f89f.iam.gserviceaccount.com"
}

variable "db_password_version" {
  description = "Bump to rotate the ledger database login's password; the role and creditproxy-postgres-dsn change in the same apply."
  type        = number
  default     = 1
}
