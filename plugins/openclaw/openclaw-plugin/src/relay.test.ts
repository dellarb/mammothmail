import test from "node:test";
import assert from "node:assert/strict";
import crypto from "node:crypto";
import { EventEmitter, once } from "node:events";
import { createServer, type IncomingMessage } from "node:http";
import type { Duplex } from "node:stream";
import { MammothMailRelay, relayBearer, websocketUrl } from "../src/relay.js";

test("websocketUrl maps http(s) to ws(s) and keeps only the relay path", () => {
  assert.equal(websocketUrl("https://mail.example.com"), "wss://mail.example.com/relay");
  assert.equal(websocketUrl("http://127.0.0.1:8081/base/"), "ws://127.0.0.1:8081/relay");
});

// Defence in depth: even a caller that skipped normalizeBaseUrl must never get
// a plaintext socket to a remote host carrying the relay bearer.
test("websocketUrl refuses a plaintext remote base URL", () => {
  for (const value of [
    "http://mail.example.com",
    "http://mail.example.com:8081",
    "http://192.168.1.10:8080/base",
    "ws://mail.example.com",
    "wss://mail.example.com",
  ]) {
    assert.throws(() => websocketUrl(value), /https|loopback/iu, `${value} was accepted`);
  }
  assert.equal(websocketUrl("https://mail.example.com:8443/base"), "wss://mail.example.com:8443/relay");
  assert.equal(websocketUrl("http://localhost:8081"), "ws://localhost:8081/relay");
});

// The relay bearer must stay byte-compatible with internal/hermesrelay:
// base64url("<gatewayId>:<exp>:<hex hmac-sha256 of "gatewayId:exp">").
test("relayBearer matches the Mammoth Mail upgrade token format", () => {
  const gatewayId = "gw-oc-test";
  const secret = "s3cret";
  const now = 1_800_000_000_000; // fixed clock
  const token = relayBearer(gatewayId, secret, now);
  const raw = Buffer.from(token, "base64url").toString("utf8");
  const [id, exp, sig] = raw.split(":");
  assert.equal(id, gatewayId);
  assert.equal(Number(exp), Math.floor(now / 1000) + 300);
  const expected = crypto.createHmac("sha256", secret).update(`${id}:${exp}`).digest("hex");
  assert.equal(sig, expected);
});

test("relayBearer produces different signatures for different secrets", () => {
  assert.notEqual(relayBearer("gw", "a", 0), relayBearer("gw", "b", 0));
});

test("native WebSocket authenticates upgrades and reconnects after a malformed frame", { timeout: 5000 }, async (t) => {
  const server = createServer();
  const requests: IncomingMessage[] = [];
  const sockets: Duplex[] = [];
  server.on("upgrade", (request, socket) => {
    requests.push(request);
    sockets.push(socket);
    const accept = crypto.createHash("sha1")
      .update(request.headers["sec-websocket-key"] + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")
      .digest("base64");
    socket.write(
      "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
      `Sec-WebSocket-Accept: ${accept}\r\n\r\n`,
    );
    socket.resume();
    if (requests.length === 1) {
      socket.write(Buffer.from([0x81, 1, 0x21])); // Text frame containing invalid JSON.
    }
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening", { signal: t.signal });
  const address = server.address();
  assert.ok(address && typeof address !== "string");

  const status = new EventEmitter();
  const relay = new MammothMailRelay({
    baseUrl: `http://127.0.0.1:${address.port}`,
    gatewayId: "gw-native",
    secret: "loopback-test-secret",
    onInbound: async () => {},
    onStatus: (value) => {
      if (value === "connected" && requests.length === 2) {
        status.emit("reconnected");
      }
    },
    reconnectDelayMs: 5,
  });
  const controller = new AbortController();
  const reconnected = once(status, "reconnected", { signal: t.signal });
  const running = relay.start(controller.signal);
  try {
    await reconnected;
    for (const request of requests) {
      assert.equal(request.url, "/relay");
      const authorization = request.headers.authorization;
      assert.ok(authorization);
      assert.match(authorization, /^Bearer [\w-]+$/);
      const payload = Buffer.from(authorization.slice(7), "base64url").toString();
      const [, expiry] = payload.split(":");
      const mintedAt = (Number(expiry) - 300) * 1000;
      assert.equal(authorization, `Bearer ${relayBearer("gw-native", "loopback-test-secret", mintedAt)}`);
    }
  } finally {
    controller.abort();
    for (const socket of sockets) {
      socket.destroy();
    }
    server.close();
    await running;
  }
});
