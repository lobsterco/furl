# Cloudflare DNS records for furl.sh.
# Requires CLOUDFLARE_API_TOKEN scoped strictly to Zone:DNS:Edit (and Zone:Read)
# for furl.sh.

data "cloudflare_zone" "furl" {
  count = var.manage_cloudflare_dns && var.cloudflare_zone_id == "" ? 1 : 0
  filter = {
    name = var.domain
  }
}

locals {
  cf_zone_id = var.manage_cloudflare_dns ? (
    var.cloudflare_zone_id != "" ? var.cloudflare_zone_id : data.cloudflare_zone.furl[0].zone_id
  ) : ""

  domain_mapping_records = var.manage_cloudflare_dns && var.enable_domain_mapping && var.enable_apex_dns_records ? {
    for idx, rec in google_cloud_run_domain_mapping.apex[0].status[0].resource_records :
    "${rec.type}-${idx}" => rec
  } : {}
}

# Google Search Console ownership verification TXT record.
resource "cloudflare_dns_record" "google_site_verification" {
  count   = var.manage_cloudflare_dns && var.google_site_verification_txt != "" ? 1 : 0
  zone_id = local.cf_zone_id
  name    = var.domain
  type    = "TXT"
  content = "\"${var.google_site_verification_txt}\""
  ttl     = 300
  comment = "Google Search Console verification for Cloud Run domain mapping"
}

# Apex DNS records emitted by Cloud Run Domain Mapping (A / AAAA).
resource "cloudflare_dns_record" "cloud_run_apex" {
  for_each = local.domain_mapping_records
  zone_id  = local.cf_zone_id
  name     = var.domain
  type     = each.value.type
  content  = each.value.rrdata
  ttl      = var.cloudflare_proxied ? 1 : 300
  proxied  = var.cloudflare_proxied
  comment  = "Managed by furl/infra Terraform -> Cloud Run furl-web"
}

# Enforce Full (Strict) end-to-end HTTPS between Cloudflare edge and Cloud Run's
# Google-managed TLS certificate when the orange-cloud proxy is enabled.
resource "cloudflare_zone_setting" "ssl_strict" {
  count      = var.manage_cloudflare_dns && var.cloudflare_proxied ? 1 : 0
  zone_id    = local.cf_zone_id
  setting_id = "ssl"
  value      = "strict"
}
