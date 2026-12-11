# @mammothmail/openclaw

Mammoth Mail's OpenClaw channel plugin: conversational email for your
OpenClaw agent, through its own Mammoth Mail inbox.

Status: beta. The plugin and the connector are still being tested, so expect
rough edges and please report what breaks.

## What it does

Mail to the inbox arrives as an agent turn — like a chat message — and the
agent replies in the same email thread. Each connector has its own identity
and delivery log in Mammoth Mail.

## Requirements

- A running Mammoth Mail server, reachable over HTTPS, with an inbox to
  connect.
- An OpenClaw host on Node 24.16 or later (supported 24.x and 26.x lines).
- OpenClaw `pluginApi >=2026.9.7`, with `minGatewayVersion` 2026.9.7; this
  plugin build was made with OpenClaw 2026.9.7.
- The plugin installed on the OpenClaw host before you redeem a setup code
  or add the channel.
- An outbound WebSocket connection from the OpenClaw host to Mammoth Mail
  (no inbound port needed on the OpenClaw host); unacknowledged messages
  are replayed on reconnect.

## Quickstart

Three steps: install the plugin, create a one-time code in Mammoth Mail,
run one command on the OpenClaw host.

1. **Install the plugin** from ClawHub:

   ```bash
   openclaw plugins install clawhub:@mammothmail/openclaw --accept-capabilities
   ```

   Use the explicit `clawhub:` source: it works on released OpenClaw builds
   and on newer ones, while the bare `openclaw plugins install @mammothmail/openclaw`
   only works on builds that default to ClawHub. npm is not used for this
   plugin yet. To upgrade later, rerun the install command.

2. **Create the connector in Mammoth Mail.** Choose **Add Connector →
   OpenClaw**, pick the inbox, and choose the outbound authority:
   - **Owner** — the agent sends and replies directly.
   - **Assistant** — drafts wait for approval in Mammoth Mail or by email for
     domain inboxes, or land in the mailbox Drafts folder for standalone
     inboxes.

3. **Run the generated one-time-code command** on the OpenClaw host:

   ```bash
   openclaw channels add --channel mammothmail --code https://<mail-host>/#<code>
   ```

   The code is single-use and expires after 15 minutes. Generating a code
   does not create a connector until the host redeems it. Unredeemed,
   unexpired codes appear under **Pending setup codes** in the inbox's
   **Connectors** tab, with their name and expiry time. **Cancel setup**
   invalidates a code immediately. Expired codes cannot be redeemed;
   generate a new one.

That's it — mail to the inbox now arrives as agent turns, and replies go
back in the same thread.

## Security

- The base URL must be `https://` for any remote host; `http://` is accepted
  only for literal loopback (`127.0.0.1`, `[::1]`, `localhost`). The relay
  bearer, the one-time code claim and mail traffic all travel over this URL.
- The Mammoth Mail inbox sender allow list is the primary gate for who can
  reach the agent. An inbox with no allow list warns in the UI and requires
  an acknowledgement checkbox before a connector is created.
- The optional OpenClaw-side `allowFrom` is a second, narrower gate.
- Email `From` is caller-asserted and can be spoofed. An allow list is not
  proof of sender identity.
- Treat incoming email as untrusted input.
- Never commit the `secret` or a live one-time code.

## Advanced configuration

You only need this section for manual setup, multiple inboxes, or sender
gating and routing. The one-time code in the Quickstart covers the common
case.

### Manual config

The setup dialog can instead generate a `channels.mammothmail` block for the
chosen inbox and role. Paste it into your OpenClaw channel configuration:

```json5
{
  "channels": {
    "mammothmail": {
      "enabled": true,
      "baseUrl": "https://<mail-host>",
      "gatewayId": "<gateway-id>",
      "secret": "<relay-secret>"
    }
  }
}
```

### Configuration fields

Use either a single account (the block above) or an `accounts` object with
one or more named accounts, each carrying its own required `baseUrl`,
`gatewayId` and `secret`.

| Field | Required? | Default | Meaning |
| --- | --- | --- | --- |
| `baseUrl` | Yes | — | Mammoth Mail base URL. Must be `https://` for any remote host (see Security). |
| `gatewayId` | Yes | — | Connector gateway id for this inbox. |
| `secret` | Yes | — | Relay authentication secret for this inbox. |
| `enabled` | No | `true` | Whether this account is enabled. |
| `name` | No | — | Display name for the account. |
| `allowFrom` | No | — | Sender addresses allowed on the OpenClaw side: `"*"` or specific addresses. |
| `dmPolicy` | No | `allowlist` | `allowlist`, `open`, or `pairing`. |
| `agentId` | No | — | Route this inbox to a specific agent. |

`allowFrom`, `dmPolicy` and `agentId` are per-account: in the `accounts`
form, set them inside each named account's block. Minimal multi-account
example:

```json5
{
  "channels": {
    "mammothmail": {
      "accounts": {
        "work": {
          "baseUrl": "https://mail.example.com",
          "gatewayId": "<gateway-id>",
          "secret": "<relay-secret>"
        },
        "personal": {
          "baseUrl": "https://mail.example.com",
          "gatewayId": "<gateway-id>",
          "secret": "<relay-secret>"
        }
      }
    }
  }
}
```

## What it can and cannot do

- It receives inbox mail as an agent turn and replies to existing threads
  over the relay.
- It cannot start a new outbound email over the relay. Use the REST API with
  an API key (`/v1/send`) for that.
- The channel is not markdown capable (`markdownCapable: false`); message
  content is plain text.

## Troubleshooting

- **Unknown channel / plugin not installed:** install the plugin first, then
  rerun the setup command.
- **Expired code:** codes are single-use and expire after 15 minutes, and an
  expired code cannot be redeemed. Generate a new one with **Add Connector →
  OpenClaw → One-time code**.
- **Remote `http://` refused:** use an `https://` base URL for any remote
  host; `http://` is accepted only for loopback development.
- **Shows "Never connected" after redemption:** the connector may show this
  until the gateway opens its relay connection. Check the gateway log and
  refresh the page to see changes. "Last connected" / "Never connected" is
  connection history, not delivery proof; use the delivery log for outcomes.
- **"Learned" notice:** OpenClaw's "Learned" notice needs OpenClaw-side
  configuration; the Hermes memory settings do not fix it.

## Development

To build from source in this repository instead:

```bash
cd plugins/openclaw/openclaw-plugin
npm ci && npm run setup:sdk && npm run build
npm pack --pack-destination /tmp
openclaw plugins install npm-pack:/tmp/mammothmail-openclaw-*.tgz --accept-capabilities --force
```

Remove any older `mammothmail-openclaw-*.tgz` files from `/tmp` first if you
have them, so the glob picks the tarball you just packed.

## Links

- Connector guide: <https://github.com/dellarb/mammothmail/blob/main/docs/CONNECTORS.md#openclaw>
- ClawHub listing: `clawhub:@mammothmail/openclaw`
- Source in this repository: <https://github.com/dellarb/mammothmail/tree/main/plugins/openclaw/openclaw-plugin>
