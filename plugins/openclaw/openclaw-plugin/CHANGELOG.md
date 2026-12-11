# Changelog

## Unreleased

- A refused one-time setup code now surfaces its reason ("invalid, expired
  or already used", an unreachable server, or an HTTP enrollment failure)
  instead of OpenClaw's generic CLI failure. The setup adapter records the
  redemption failure while preparing the account config and reports it
  from validation, which is the path the CLI prints.
- The documented ClawHub install command now includes
  `--accept-capabilities`, required by current OpenClaw builds for
  non-interactive plugin installs.

## 0.1.2 — 2026-12-10

- Documentation rewrite. The packaged README now separates a short
  Quickstart (install, one-time code, done) from Advanced configuration
  (manual config, the full field table, and multi-account `accounts`),
  describes the plugin as beta, and states the HTTPS base-URL rule and the
  inbox allow-list / `allowFrom` sender gates up front. The connector guide
  carries the same split and wording; the Mammoth Mail finish screen carries
  the beta wording and the HTTPS rule. Plugin version numbers are no longer
  stated in the UI or the guides (the development tarball is matched by
  glob), so they cannot drift from the published package.
- No behaviour change in this release.

Note: HTTPS enforcement for the base URL (remote hosts must use `https://`;
`http://` is accepted only for loopback) shipped in 0.1.1.
