# Security Policy

## Reporting

Please report vulnerabilities discreetly. Open a GitHub issue with "Security:"
in the title, or contact the maintainers directly. We treat reports seriously
and will respond promptly.

## Supported versions

- `1.27.x` (current stable line, tracked on `master`) — receives security and
  bug fixes.
- `1.26.x` (maintenance line, tracked on the `1.26` branch) — critical fixes
  only.

Earlier releases are unsupported; upgrade to the latest patch of a supported
line.

## Config command-execution guard (CLI engine)

Terragrunt configuration is executable code: `run_cmd` and `sops_decrypt_file`
run external programs with the credentials of the process invoking
terragrunt-atlantis-config. With the CLI engine evaluation happens inside the
terragrunt binary, so generation refuses to invoke terragrunt discovery when
any config in the enclosing git checkout references command-executing config
functions (`run_cmd`, `sops_decrypt_file`), or when a symlink escapes the
checkout. The scan inspects the partial HCL AST and every JSON token, so
malformed HCL or duplicate keys cannot hide a call from the guard.

The `--allow-config-command-execution` flag restores the previous behaviour for
repositories that intentionally use these functions. Use it only on
repositories you trust: repository config code runs with this process's
credentials and can read its environment. Scrubbing credential variables from
the terragrunt subprocess is defense-in-depth, not a boundary.

Known residual limit: files referenced by the checkout that live *outside* the
checkout (for example, another checkout in the Atlantis data directory) are not
scanned. Keep includes, dependencies and local modules inside the checkout, and
restrict access to the Atlantis data directory.

## Embedded terragrunt library (1.26 line only)

The `1.27` line removed the embedded terragrunt v0.99.5 library engine and with
it the transitive `go-git`/`go-billy` dependencies. The `1.26` maintenance
branch still contains them for backward compatibility. Dependabot alerts for
`go-git/v6`/`go-billy/v6` (and the occasional `terragrunt` advisory) on that
branch are transitive to the embedded library and **not reachable** in this
tool: the library engine uses terragrunt only for partial HCL parsing and URL
type detection, never triggering git clone, CAS module fetch, `run_cmd` or file
mutation. `go-git/v6` has no stable patched release, and terragrunt v1.x closed
its Go API behind `internal/`, so those alerts are dismissed rather than
upgraded.

## Fixed advisories

- **GHSA-gwjr-g2cg-6f48** (critical) — command execution during config
  generation in pre-approval Atlantis pre-workflow hooks. Fixed in v1.26.4 and
  v1.27.0-alpha.4; all earlier versions are affected.
- **GHSA-8qp8-wp3h-6c3h** (critical) — parser-differential bypass of the
  command-execution guard: duplicate keys or syntax errors could hide
  `run_cmd` while Terragrunt still evaluated it. Fixed in v1.26.8 and
  v1.27.0-beta.3; v1.26.3 – v1.26.7 and v1.27.0-alpha.3 – v1.27.0-beta.2 are
  affected.
