# Self-hosting

Use the [README quickstart](../README.md#quickstart) to run Mammoth Mail with one Docker Compose file. This guide covers the operational settings that are not part of the initial setup.

## Administrator account

Set `ADMIN_EMAIL` and `ADMIN_PASSWORD` together in your Compose environment. They create the system administrator at startup and remain authoritative while configured. Changing them and restarting updates the login and signs out existing sessions.

Alternatively, leave both unset on a new installation and complete the one-time browser setup at `/setup`. Once an account exists, that page is no longer available. Do not expose an unclaimed installation publicly.

The system administrator manages installation settings and other accounts but does not automatically have access to their mail. Account administrators manage users and inbox access within their own account.

For Docker secrets, use `ADMIN_EMAIL_FILE` and `ADMIN_PASSWORD_FILE` instead. Never configure only one of the pair.

To reset an ordinary account user's password:

```bash
docker compose exec mammothmail mammothmail admin reset-password admin@example.com
```

The system administrator's password is managed through the Compose settings, not this command.

## HTTPS and receiving ports

Mammoth Mail serves the web UI and API on port `8081`. Put an HTTPS reverse proxy in front of it when accessed over a network, and set `BASE_URL` to the address users will open.

The copy buttons in the interface (secrets, DNS records, webhook URLs) need a secure context: a browser only exposes the clipboard API over HTTPS or on `localhost`. On a plain-HTTP origin the interface hides those buttons rather than offering a copy that cannot work — select the value and copy it by hand, or serve the interface over HTTPS.

Passkeys (sign in with Touch ID, Windows Hello, or a security key) need the same secure context: a browser only runs a WebAuthn ceremony over HTTPS or on `localhost`. On a plain-HTTP origin the interface hides the passkey controls rather than offering a sign-in the browser would refuse.

| Port | Purpose |
| --- | --- |
| `8081` | Web interface, REST API and agent connections |
| `8082` | Separate listener for incoming provider webhooks and health checks |
| `25:2525` | Optional direct SMTP receiving with the included MX receiver |
| `587` | Authenticated application SMTP submission (separate from receiving) |

### Public versus restricted installations

Decide who may reach the web interface before publishing it.

- **Public installation:** users and agents connect from the internet. Terminate TLS at a reverse proxy, forward only the ports you intend to expose, set `BASE_URL` to the public HTTPS origin, and set `FORCE_HTTPS=true` with `TRUSTED_PROXIES` covering the proxy.
- **Restricted installation:** only a LAN, VPN or the host itself may connect. Keep the port off public interfaces and restrict it in the host firewall.

Mammoth Mail's own protections are authentication, scoped API keys and connector roles, CSRF-protected state changes, login rate limiting, HMAC-signed webhook deliveries (when signature mode is chosen), and the separate `8082` receiver listener. **It has no built-in client-IP allowlist.** Deciding which addresses may connect to the port is an operator control supplied by your firewall, reverse proxy or tunnel.

#### The default port is published on every interface

The repository's Compose files publish the web port as `0.0.0.0:8081:8081`, which binds `8081` on every host interface. A reverse proxy in front of Mammoth Mail does not change that: anyone who can reach the host can bypass the proxy and talk to `8081` directly. A private-only installation must restrict the binding independently:

- Bind loopback when the proxy runs on the same host: `127.0.0.1:8081:8081`.
- Bind one LAN or VPN address: `192.0.2.10:8081:8081` (use your host's address).
- Or remove the `ports:` entry and attach the proxy container to Mammoth Mail's Docker network, so no host port is published.
- Also deny the port from untrusted networks in the host firewall. Publishing `8081` and relying only on the proxy's access rules is not enough.

### Reverse proxies and tunnels

Put the IP allowlist in the proxy: deny by default and allow only the addresses or networks that should reach the interface. Keep that policy there; Mammoth Mail has no equivalent setting to copy.

Tunnels and local proxies (for example Cloudflare Tunnel, Tailscale, or a sidecar proxy) connect to Mammoth Mail from the tunnel client's address — usually loopback or a Docker network address, not the remote user's address. That is the peer Mammoth Mail sees, so allow the tunnel client's address in the host firewall (bind the port to loopback when the tunnel runs on the host) and restrict who may use the tunnel in the tunnel's own configuration. Mammoth Mail neither sees nor allowlists the remote client's address.

A [separate SMTP receiver](REMOTE-MX.md) is a different path with its own requirements: the session endpoint it serves speaks HTTP/2 only and streams one long-lived request, so a proxy in front of it has to speak HTTP/2 and never buffer the request body. See [Reverse proxies in front of the receiver](REMOTE-MX.md#reverse-proxies-in-front-of-the-receiver).

### Forwarded headers and `TRUSTED_PROXIES`

Set `TRUSTED_PROXIES` to the exact addresses or CIDRs your proxy connects from — never a wider range than the proxy itself. A catch-all entry such as `0.0.0.0/0` is refused at startup.

When the direct peer is trusted, Mammoth Mail trusts its `X-Forwarded-For` and `X-Forwarded-Proto` headers. It strips trusted proxies from the right of the chain and uses the first untrusted address as the client identity for rate limiting, so a client-supplied leftmost entry cannot choose its own limit key. The proxy must add the peer it accepted to `X-Forwarded-For` and the original scheme to `X-Forwarded-Proto`; a proxy that forwards client-supplied values unchanged hands callers control of both.

`TRUSTED_PROXIES` is not an access control: it does not allow or deny a request, it only makes forwarding information usable. Leave it empty when nothing proxies Mammoth Mail. Behind a tunnel that is not listed there, every client shares the tunnel's address for rate limiting.

### Keep the web interface private

**Port `8082` is useful when you want Mammoth Mail's UI and API to stay on your LAN or VPN, but still need internet-based email providers to deliver messages.** It accepts the inbound provider webhook requests (including Microsoft mail-change notifications) without making the web interface, REST API or agent connections available on that port.

For example:

- Keep `https://mail.example.com` (port `8081`) accessible only through your LAN or VPN.
- Expose `https://inbound.example.com` through your reverse proxy to container port `8082`, allowing providers such as Mailgun, Cloudflare, Resend and Postmark to reach their authenticated webhook endpoints.

Set `DEDICATED_RECEIVER_URL=https://inbound.example.com`. The listener defaults to port `8082`; `DEDICATED_RECEIVER_PORT` changes it and `DEDICATED_RECEIVER_ENABLE=false` disables it.

**This does not automatically secure port `8081`.** Restrict that port with your firewall and reverse proxy, and do not publish it directly to the internet if you want private-only access. The main listener also has inbound webhook routes for compatible setups.

You do **not** need a publicly accessible webhook listener for Tusk MX. Mammoth Mail connects outbound to Tusk instead. For Direct MX receiving, publish host port `25:2525` and select Direct MX in the relevant domain; publishing a port alone does not enable receiving, and the domain receives no mail until the installation's receiver is configured in its Direct MX panel.

Set `FORCE_HTTPS=true` when using a public HTTPS origin, and include the proxy in `TRUSTED_PROXIES` so its `X-Forwarded-Proto` is believed (see [Forwarded headers and `TRUSTED_PROXIES`](#forwarded-headers-and-trusted_proxies)).

See [Email providers](EMAIL-PROVIDERS.md) or [Remote SMTP receiving](REMOTE-MX.md).

## Data and backups

Everything persists in `./data`. Back up that directory with a consistent filesystem snapshot or while the container is stopped.

If `APP_ENCRYPTION_KEY` is **not** supplied, Mammoth Mail generates `./data/encryption_key`. It is included in your data backup. If you provide the key through Compose or a secret, **back it up separately**. Keep the original key: replacing it makes encrypted credentials unreadable.

For a more restricted container configuration, the repository provides `docker-compose.advanced.yml` with a read-only root filesystem and other hardening settings. The regular single-container setup is the simplest starting point.

QuollCall telemetry and feedback state lives under `./data` too:
`telemetry-consent.json` (the administrator's choice) and
`quollcall/mammoth-mail/` (the pseudonymous installation identity, created only
on first permitted transmission). Keep both across upgrades and moves. Telemetry
is off unless the system administrator enables it, and `DO_NOT_TRACK=1` forces it off. See
[Telemetry and privacy](TELEMETRY.md).

## Updates and recovery

Before upgrading, back up `./data` and your external encryption key if used. Update the image and recreate the container:

```bash
MAIL_BUILD=$(git rev-parse --short HEAD) docker compose up -d --build
docker compose logs --tail 100 mammothmail
```

A source build takes `MAIL_BUILD` (the commit being deployed); an image
pull keeps whatever the image was stamped with. Either way
`curl -s http://localhost:8081/healthz` reports the running `build`, so confirm
the new revision is live before re-testing a fix.

Database schema is created from the public baseline on a new installation at
startup. If startup reports a failed or partial schema step, restore from a
consistent backup rather than deleting the database. If you use Direct MX, keep
the host port 25 mapping across upgrades. **The repository's default Compose
file now leaves `25:2525` commented out. Existing Included MX operators must
retain or uncomment that mapping when updating their Compose file; removing it
stops incoming SMTP mail even though the receiver remains enabled in the UI.**

## Uncertain deliveries

When an outbound provider may have accepted an email but Mammoth Mail cannot confirm the result, the message is shown as **Delivery uncertain**. It is not automatically sent again, avoiding duplicate email.

Check the provider or recipient before choosing **Retry**. Retrying an uncertain send requires acknowledging that a copy may already have arrived. The API uses `POST /v1/outbox/{id}/retry?confirm_duplicate_risk=true` for that explicit action.

For diagnostics, use `docker compose logs -f mammothmail`. Inbox lifecycle events are logged there, along with delivery and connection errors.

## SMTP submission

The submission listener is on by default at `:587`, with TLS optional. This is
intentional: applications on a trusted LAN or private Docker network can use
Mammoth Mail without managing certificates or running a separate SMTP relay.
Applications on the same Docker network can connect using the service name and
port 587 without publishing the port on the host.

**Authentication is always required, even without TLS.** Each SMTP client has
its own generated password (stored as a hash), one inbox and an Owner or
Assistant role. Passwords can be rotated or revoked, and existing recipient
restrictions and approval workflows still apply. Until you create an SMTP
client, no application can authenticate.

Without TLS, AUTH PLAIN/LOGIN is accepted only from loopback, private (RFC 1918 /
ULA) peer addresses or explicitly configured extra CIDRs. Credentials and
message content are unencrypted on that connection, so use plaintext only on
networks you trust. This policy is based on the peer address Mammoth Mail sees;
Docker NAT or a TCP proxy can make an external connection appear private. It is
not a substitute for restricting network access.

The repository Compose example leaves host port 587 unpublished. To connect
from the Docker host, uncomment the loopback mapping. For trusted LAN clients,
bind the mapping to a trusted host LAN address and restrict it with your
firewall. If host port 587 is already in use, leave the mapping commented out
or choose another host port before recreating the container. Remove any custom
host mapping when disabling the listener. For public or untrusted networks,
enable STARTTLS and require TLS as described below.
Clients that require encryption also need TLS configured, even on a private
network. If the default listener port is busy, the application skips it with a
warning; an explicit address is fatal instead. Set `SMTP_SUBMISSION_ADDR=off`
to disable the listener.

To enable STARTTLS, add a certificate. Set `SMTP_SUBMISSION_REQUIRE_TLS=true`
to require encrypted authentication on every connection (recommended for any
public or untrusted network):

```dotenv
SMTP_SUBMISSION_HOST=submit.example.com
SMTP_SUBMISSION_CERT_FILE=/tls/fullchain.pem
SMTP_SUBMISSION_KEY_FILE=/tls/privkey.pem
SMTP_SUBMISSION_REQUIRE_TLS=true   # optional: refuse plaintext everywhere
```

Mount the certificate and key read-only and make them readable by the app
runtime user. The hostname must match the certificate that SMTP clients
verify. Restart Mammoth Mail to load a renewed certificate. Use
`SMTP_SUBMISSION_PLAINTEXT_CIDRS` to allow plaintext from extra ranges.

In Mammoth Mail, use [Clients → Add client → SMTP](CONNECTORS.md#smtp-clients)
to create the login. Password authentication requires STARTTLS unless the peer
is on a private network (see above); AUTH PLAIN and LOGIN are supported.
