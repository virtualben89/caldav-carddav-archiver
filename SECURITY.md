# Security Policy

## Supported versions

| Version | Supported |
|---|---|
| 0.8.x (latest minor) | yes: security fixes are released as patch versions |
| older 0.x | no: please upgrade to the latest release |

The project is pre-1.0; fixes go into the latest minor release only. Release images are signed with cosign (keyless) and carry SBOM and provenance attestations; the SPDX SBOMs are also attached to each GitHub release.

## Reporting a vulnerability

Please report vulnerabilities **privately** via GitHub security advisories:
<https://github.com/virtualben89/caldav-carddav-archiver/security/advisories/new>

Do not open public issues for security problems and do not include real credentials or archive data in reports. You will get an initial response within a few days; fixes are coordinated in the advisory and published together with the release.

## Scope and design

The threat model, the hardening of the web UI, DAV client, restore writer and container, and the results of the last security review are in [docs/security-review.md](docs/security-review.md).
