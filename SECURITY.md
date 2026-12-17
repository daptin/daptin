# Security Policy

## Supported Versions

Only the [latest Daptin release](https://github.com/daptin/daptin/releases/latest) receives security fixes.

## Reporting a Vulnerability

**Do not open a public GitHub issue for security vulnerabilities.**

Report security vulnerabilities through [GitHub Private Security Advisories](https://github.com/daptin/daptin/security/advisories/new).

Include:
- Description of the vulnerability and its impact
- Steps to reproduce (PoC or proof of concept preferred)
- Affected versions
- Suggested fix if you have one

You will receive a response within **72 hours**. If the vulnerability is accepted, a fix will be prioritized and a CVE requested. You will be credited in the advisory and release notes unless you prefer otherwise.

### Bootstrap permissions

Fresh Daptin instances have broad bootstrap permissions. Keep the instance private
until first-admin setup and access verification are complete. See the
[First Admin Setup guide](https://github.com/daptin/daptin/wiki/First-Admin-Setup#why-this-matters).

Reports about bootstrap permissions should show that the issue still occurs after
first-admin setup is complete or after a supported upgrade on an instance that
has already completed setup. Include the Daptin version and, for an upgrade, both
the source and target versions.

## Security Advisories

See the [published Daptin security advisories on GitHub](https://github.com/daptin/daptin/security/advisories).

## Scope

The following are in scope for security reports:

- SQL injection / NoSQL injection
- Authentication or authorization bypass
- Remote code execution
- Sensitive data exposure
- Server-side request forgery (SSRF)
- Path traversal
- Denial of service via panic or resource exhaustion

The following are out of scope:

- Vulnerabilities in dependencies (report those upstream)
- Issues requiring physical access to the server
- Social engineering
