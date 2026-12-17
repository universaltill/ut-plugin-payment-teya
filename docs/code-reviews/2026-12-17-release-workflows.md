# Review: release workflows (2026-12-17)

Scope: `.github/workflows/release.yml` and `auto-tag-release.yml`, copied unchanged from the other payment plugins (they name no plugin). They use only the repo secret `MARKETPLACE_UPLOAD_TOKEN` and variables `MARKETPLACE_BASE_URL`, `AUTO_APPROVE`; no value is in the files. Until the secret is set, a release run stops at the upload step.

Findings: none. Pre-flight: n/a (CI config only). Verdict: merge.
