# Code Signing

**Status:** Draft for decision  
**Issue:** [#198](https://github.com/Max-Zit/backupzit/issues/198)

## Problem

Unsigned Windows executables and installers trigger SmartScreen and App Control for Business (ACfB) warnings at fleet scale. Every new release requires operators to:

- Regenerate supplemental ACfB policies per version, or
- Whitelist by file hash (breaks on update), or
- Sign artifacts against their own certificate

This adds operational overhead for MSPs managing hundreds of Windows Server VMs.

## Requirements (from issue #198)

1. **Low recurring cost** — the project has no income yet
2. **Publisher name right the first time** — operators embed this in ACfB policies; changing it later breaks their deployment
3. **Company-usable** — Certum's open-source certificate was rejected because it is issued only to individuals
4. **Works from CI** — signing must happen automatically on every release
5. **Publisher-based trust** — enables publisher rules in ACfB so policies don't need per-version updates

## Options Evaluated

### 1. Certum Open Source Code Signing (rejected by vendor)

- **Cost:** ~€89/year
- **Pros:** Cheap, established CA, cloud signing available
- **Cons:** Individual-only; not suitable once paid support launches. Vendor already evaluated and rejected.

### 2. Self-Managed EV Certificate (DigiCert/Sectigo/Uptime)

- **Cost:** ~$500–$900/year + hardware security module ($200–$500 one-time)
- **Pros:** Instant trust on Windows (green address bar legacy)
- **Cons:** High cost for a no-income project; hardware token adds operational complexity; requires in-person or video KYC; key rotation requires re-issuance

### 3. Azure Trusted Signing — Basic Tier (recommended)

- **Cost:** ~$9.99/month Basic tier (Microsoft-managed HSM included)
- **Pros:**
  - Microsoft-managed HSM — no hardware token, no key ceremony
  - Works from GitHub Actions via official `azure/trusted-signing-action`
  - Publisher name is validated against a legal entity via Microsoft account — "right the first time"
  - Publisher-based ACfB rules work immediately
  - Low recurring cost, no long-term contract
- **Cons:** Requires Azure subscription and Entra ID setup

## Recommendation

**Azure Trusted Signing Basic tier.**

The Basic tier costs approximately $9.99/month at the time of writing (December 2026). Pricing may change — see the [Azure Trusted Signing pricing page](https://azure.microsoft.com/en-us/pricing/details/trusted-signing/) for current rates.

This meets all five requirements:

| Requirement | How Azure Trusted Signing satisfies it |
|---|---|
| Low recurring cost | The Basic tier is ~$9.99/month (at the time of writing, December 2026 — verify on the current pricing page). See [Azure Trusted Signing pricing](https://azure.microsoft.com/en-us/pricing/details/trusted-signing/). |
| Publisher name right first time | Azure validates the legal entity (MaxZit) and pins the certificate subject to that identity. Once set up, the publisher name does not change across renewals. |
| Company-usable | Issued to a legal entity, not an individual |
| Works from CI | Official GitHub Action (`azure/trusted-signing-action@v2`) signs from GitHub-hosted runners |
| Publisher-based trust | Windows sees the validated publisher name; ACfB rules by publisher work |

## Setup Steps

1. Create an Azure subscription (if not already)
2. In Azure Portal, create a **Trusted Signing** account
3. Register a signing certificate with the publisher name (e.g., "MaxZit")
4. Configure the certificate's identity document (business registration)
5. Create a GitHub secret containing the signing account details (endpoint URL, certificate profile ID)
6. Wire the `azure/trusted-signing-action` into the Windows release workflow (see `.github/workflows/sign-windows.yml`)

## Integration with Existing Build

The existing build script (`packaging/windows/build-msi.ps1`) already supports code signing via the `-SignThumbprint` parameter and can sign both the executables and the MSI installer. The new GitHub workflow signs the executables directly in CI. The MSI installer is built separately by `build-msi.ps1` (which bundles the signed executables) and can be signed by that script as well, using the same Azure Trusted Signing endpoint via a separate signing pass.

## Verification

After signing, verify with:

```powershell
signtool verify /pa /v backupzit-agent-0.86.0-x64.msi
```

Expected: "The signature is valid" and shows the publisher name.
