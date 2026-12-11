<div align="center">

<img src="assets/mammothmail-logo-horizontal-1200x400.png" alt="Mammoth Mail logo" width="500">

# Mammoth Mail

**Self-hosted email for AI agents and automations. Your inboxes, your infrastructure, your control.**

Create inboxes on your own domains or connect existing Gmail, Outlook and IMAP mailboxes. Manage everything through a single web interface, REST API and SMTP endpoint.

Control who can read, draft and send email, with scoped credentials, recipient restrictions and optional human approval.

[Quickstart](#quickstart) · [Receiving providers](#receive-email-your-way) · [Agent connectors](#connect-your-agent) · [Documentation](#documentation)

**Public beta** · Open source · Self-hosted

[![CI](https://github.com/dellarb/mammothmail/actions/workflows/ci.yml/badge.svg)](https://github.com/dellarb/mammothmail/actions/workflows/ci.yml) [![AGPL-3.0](https://img.shields.io/badge/License-AGPL--3.0-blue.svg)](LICENSE)

<img src="assets/mammothmail-dashboard.png" alt="The Mammoth Mail dashboard, listing inboxes, clients and domains, with provider connectors shown per inbox and domain" width="1000">

</div>

## Why Mammoth Mail?

### 1. Your email, your infrastructure, your way

Run a complete email platform in a **single self-hosted container**, with a built-in web interface and no complicated mail server stack.

Create inboxes on **your own domain** or connect **existing mailboxes**. Choose from a wide range of receiving and sending providers, or run your own.

One platform for email, whether it's for AI agents, automations, applications, or everyday use.

### 2. Give agents email access, with sending permissions you control

Create an **assistant API key** that lets agents read messages, search email, and prepare drafts without permission to send directly.

Keep sending subject to your approval, or give trusted agents direct sending permissions.

### 3. Review agent-written drafts wherever you work

Choose how you review and send agent-generated emails:

- **Drafts folder:** Agents place drafts in your mailbox, ready for you to review, edit, and send.
- **Email approval:** Receive an approval request by email. Approve or reject, and Mammoth Mail automatically sends approved messages.

### 4. Receive email on your own domain, without opening ports

**Tusk MX** receives email for your domain and forwards it to Mammoth Mail without opening inbound SMTP ports.

Simply configure your DNS records and start receiving. Or use your own MX receiver or third-party provider.

## Receive email your way

Mammoth Mail supports multiple receiving methods, giving you the flexibility to use existing infrastructure or start from scratch.

| Receiving option | Best for |
| --- | --- |
| **Tusk MX** | Receive email for your own domain without opening inbound SMTP ports |
| **Mailgun, Cloudflare Email Routing, Resend, Postmark** | Connect existing inbound email providers |
| **Direct MX** | Receive email directly into Mammoth Mail over SMTP |
| **Remote MX / Dial MX** | Run your own separate or shared receiving server |
| **Gmail, Outlook, IMAP** | Connect existing mailboxes without moving your email |

For outbound email, bring your own Mailgun, Brevo, Resend, SMTP relay, or direct sending configuration.

See the [email providers guide](docs/EMAIL-PROVIDERS.md).

## Quickstart

Run Mammoth Mail with **one Docker Compose file**. No repository checkout or separate `.env` file required.

**1. Create `docker-compose.yml`:**

```yaml
services:
  mammothmail:
    image: ghcr.io/dellarb/mammothmail:latest
    restart: unless-stopped
    environment:
      ADMIN_EMAIL: "admin@example.com"
      ADMIN_PASSWORD: "replace-with-a-strong-password"

      # Optional but strongly recommended: run `openssl rand -hex 32`
      # and uncomment the next line, pasting the generated key.
      # APP_ENCRYPTION_KEY: "paste-generated-key-here"

      #Optional but strongly recommended to configure a proper URL behind reverse proxy.
      #Many sender settings depend on this value - it must be real URL you use to access mammothmail.
      #BASE_URL: "https://mail.example.com"
    volumes:
      - ./data:/data
    ports:
      - "8081:8081"
```

Set your administrator credentials and change `BASE_URL` to the address you'll use. For local-only testing without a reverse proxy, use `http://localhost:8081`.

`APP_ENCRYPTION_KEY` is optional: when omitted, Mammoth Mail creates one automatically at `./data/encryption_key`. If you supply a key, **back it up separately from `./data`** and keep it unchanged after connecting providers. Whichever key is in use must be retained to decrypt saved provider credentials.

**2. Start Mammoth Mail:**

```bash
 docker compose up -d
```
Open your configured URL and sign in. Add your domain or connect an existing mailbox, configure receiving and sending, create inboxes, and connect your agent.

For external access, place Mammoth Mail behind an **HTTPS reverse proxy**. Direct SMTP receiving requires an additional port mapping (`25:2525`) and setup in UI. See the [self-hosting guide](docs/SELFHOSTING.md).

## Connect your agent

Mammoth Mail works with AI agents, automations, and applications through multiple integration methods.

- **Hermes Relay:** Connect Hermes agents through an authenticated, outbound WebSocket connection. Receive events in real time without exposing the agent to the internet.
- **OpenClaw:** Connect OpenClaw using the included relay-based channel plugin.
- **Webhooks:** Deliver incoming messages and mailbox events to your own service.
- **REST API:** Read messages, search history, manage drafts, request approvals, and send email with appropriate permissions.
- **SMTP submission:** Give applications their own inbox-scoped credentials. Connect over a trusted private network without certificate management, or enable STARTTLS for encrypted connections. See the [SMTP setup guide](docs/SELFHOSTING.md#smtp-submission).

### Agent-friendly by design

Give your agent a Mammoth Mail URL and API key. Mammoth Mail provides built-in discovery, setup instructions, permission information, and a machine-readable API.

```text
/.well-known/mail-api   Agent discovery
/agent                   Agent setup guide
/v1/bootstrap            API key permissions
/openapi.json            OpenAPI specification
```

See the [agent connector guide](docs/CONNECTORS.md).

Domain and connected inboxes share the same native message schema and mailbox
API. Follow `next_cursor` with `before` for lists, threads and search; inspect
the inbox's folder and label capabilities and its authoring settings rather
than branching on inbox type. A message's location is its `folder_id` and its
labels are the additive `label_ids`; a folder is never a label. See the
[API capability matrix](docs/API.md#shared-contract-and-provider-capabilities)
for deliberate provider limits, including remote body availability and deletion.

## Documentation

| Guide | What's covered |
| --- | --- |
| [Email providers](docs/EMAIL-PROVIDERS.md) | Connect, receive and send email |
| [Agent connectors](docs/CONNECTORS.md) | Hermes, OpenClaw, API keys, SMTP and webhooks |
| [Self-hosting](docs/SELFHOSTING.md) | Deployment, backups and upgrades |
| [Remote MX](docs/REMOTE-MX.md) | Running separate SMTP receivers |
| [API](docs/API.md) | Endpoints, permissions and integration |
| [Telemetry & privacy](docs/TELEMETRY.md) | What you can choose to share |

## Telemetry and feedback

Automatic telemetry is **off by default**. Choose to share basic installation information, aggregate usage statistics, or nothing at all. All features remain available regardless of your choice. Automatic reports contain no email content, addresses, credentials or account details. Set `DO_NOT_TRACK=1` to keep automatic telemetry off. You can also send feedback from inside the app, whether or not telemetry is enabled. See [Telemetry & privacy](docs/TELEMETRY.md) for details.

## Contributing

Mammoth Mail is open source. Contributions, bug reports and documentation improvements are welcome.

See [CONTRIBUTING.md](CONTRIBUTING.md) for contribution guidelines and [SECURITY.md](SECURITY.md) for reporting vulnerabilities.

For developers: [Architecture](docs/maintainers/ARCHITECTURE.md), [Mailbox behaviour](docs/maintainers/MAILBOX-BEHAVIOR.md), [UI design](docs/maintainers/DESIGN.md) and [Development decisions](docs/maintainers/DECISIONS.md).

### Testing

Run the default checks with `bash ./tests/run.sh`. On failure, open
`tests/logs/latest/failures.txt` first and inspect that run's saved logs.
Use `--last` to reprint its summary and `--full TEST` to read one test's
detail. See [Testing](docs/TESTING.md) for tiers and filters.

## License

Mammoth Mail is licensed under the **GNU Affero General Public License v3.0 (AGPL-3.0)**.
