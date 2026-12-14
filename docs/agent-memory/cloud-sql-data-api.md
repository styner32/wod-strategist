# Cloud SQL Data API & IAM Authentication

## Current `dev` configuration (`wod-strategist-db-dev`)
- **Instance:** `wod-strategist-db-dev` (`project: gen-lang-client-0826771503`, `region: asia-northeast3`, `POSTGRES_15`, database `wod-strategist_dev`).
- **`data_api_access`:** `ALLOW_DATA_API` (enabled out-of-band on `2026-12-01` for read-only diagnostics such as `token_usages` and `gemini_thought_logs`).
- **`database_flags`:** `cloudsql.iam_authentication = "on"` (managed in [infra/db.tf](../../infra/db.tf)).
- **IAM DB user:** `styner32@gmail.com` (`CLOUD_IAM_USER`, roles: `cloudsqlsuperuser`, `pg_read_all_data`).
  - `pg_read_all_data` is required in PostgreSQL 15 because application tables are owned by `appuser`; `cloudsqlsuperuser` alone fails with `permission denied for table ...`.

## Environment & security policy (`DISALLOW_DATA_API` for `prod`)
- `ALLOW_DATA_API` lets authorized IAM principals (`cloudsql.instances.executeSql` + `cloudsql.instances.login`, or a built-in user with a regional Secret Manager password) run SQL via the Cloud SQL Admin API (`ExecuteSql`) from the public internet, bypassing `authorized_networks` IP allowlists.
- All Data API calls remain authenticated via GCP IAM and logged in Cloud Audit Logs, and Data API access incurs no separate Cloud SQL surcharge.
- **`dev`:** Keeping `ALLOW_DATA_API` enabled is acceptable for diagnostics. To prevent accidental writes, revoke `cloudsqlsuperuser` from `styner32@gmail.com` and retain only `pg_read_all_data` when write access is not needed.
- **`prod`:** MUST default to `DISALLOW_DATA_API`. If temporarily enabled for incident investigation, restrict access to a read-only IAM DB user (`pg_read_all_data`) and revert to `DISALLOW_DATA_API` immediately afterward.

## Toggle commands (`gcloud`)
- **Disable (`DISALLOW_DATA_API`):**
  ```bash
  gcloud sql instances patch wod-strategist-db-dev \
    --project=gen-lang-client-0826771503 \
    --data-api-access=DISALLOW_DATA_API
  ```
- **Enable (`ALLOW_DATA_API`):**
  ```bash
  gcloud sql instances patch wod-strategist-db-dev \
    --project=gen-lang-client-0826771503 \
    --data-api-access=ALLOW_DATA_API
  ```

## Terraform constraint (`infra/db.tf` & `infra/provider.tf`)
- [infra/provider.tf](../../infra/provider.tf) pins `hashicorp/google` to `~> 6.0` (locked at `6.50.0`), which predates the `data_api_access` attribute on `google_sql_database_instance` (added in `hashicorp/google` `v7.21.0`).
- Keep `cloudsql.iam_authentication = "on"` in [infra/db.tf](../../infra/db.tf) and manage `data_api_access` out-of-band until the Google provider is upgraded to `>= 7.21.0`.
- Target HCL once `hashicorp/google >= 7.21.0`:
  ```hcl
  data_api_access = var.environment == "prod" ? "DISALLOW_DATA_API" : "ALLOW_DATA_API"
  ```
