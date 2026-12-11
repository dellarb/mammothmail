import test from "node:test";
import assert from "node:assert/strict";
import {
  INSECURE_BASE_URL_REFUSAL,
  checkBaseUrl,
  isLoopbackHost,
  normalizeBaseUrl,
  resolveMammothMailAccount,
} from "../src/accounts.js";

test("normalizes valid base URLs", () => {
  assert.equal(normalizeBaseUrl("https://mail.example.com/"), "https://mail.example.com");
  assert.equal(normalizeBaseUrl("http://127.0.0.1:8081/base/"), "http://127.0.0.1:8081/base");
  assert.equal(normalizeBaseUrl("ftp://host"), "");
  assert.equal(normalizeBaseUrl("not a url"), "");
});

// ClawHub flagged plaintext transport: the relay bearer, inbound mail events and
// outbound replies would all travel in clear text over ws:// to a remote host.
test("rejects plaintext http for any non-loopback host", () => {
  for (const value of [
    "http://mail.example.com",
    "http://mail.example.com:8081/base/",
    "http://192.168.1.10:8080",
    "http://10.0.0.5",
    "http://localhost.evil.test",
    "http://127.0.0.1.evil.test",
    "http://mammothmail.internal",
  ]) {
    assert.equal(normalizeBaseUrl(value), "", `${value} was accepted`);
  }
  // The rejection is visible to callers that report why.
  assert.equal(
    checkBaseUrl("http://mail.example.com").refusal,
    INSECURE_BASE_URL_REFUSAL,
  );
  assert.match(INSECURE_BASE_URL_REFUSAL, /https/iu);
  // A malformed or absent value is not an insecure-transport refusal.
  assert.equal(checkBaseUrl("not a url").refusal, "");
  assert.equal(checkBaseUrl("").refusal, "");
});

test("accepts http only for a literal loopback host", () => {
  for (const value of [
    "http://127.0.0.1",
    "http://127.0.0.1:8081",
    "http://[::1]:8081",
    "http://localhost:8080/base",
  ]) {
    assert.notEqual(normalizeBaseUrl(value), "", `${value} was rejected`);
  }
  assert.equal(normalizeBaseUrl("http://localhost:8080/base"), "http://localhost:8080/base");
  assert.equal(isLoopbackHost("::1"), true);
  assert.equal(isLoopbackHost("127.0.0.1"), true);
  assert.equal(isLoopbackHost("localhost"), true);
  assert.equal(isLoopbackHost("mail.example.com"), false);
});

test("accepts https for any host", () => {
  for (const value of [
    "https://mail.example.com",
    "https://192.168.1.10:8443/base",
    "https://localhost:8443",
    "https://[2001:db8::1]",
  ]) {
    assert.notEqual(normalizeBaseUrl(value), "", `${value} was rejected`);
  }
});

test("a plaintext remote base URL leaves the account unconfigured", () => {
  const account = resolveMammothMailAccount({
    cfg: {
      channels: {
        mammothmail: {
          baseUrl: "http://mail.example.com",
          gatewayId: "gw-1",
          secret: "s",
        },
      },
    },
  });
  assert.equal(account.baseUrl, "");
  assert.equal(account.configured, false);
});

test("resolves the implicit default account from root channel config", () => {
  const account = resolveMammothMailAccount({
    cfg: {
      channels: {
        mammothmail: {
          baseUrl: "https://mail.example.com",
          gatewayId: "gw-1",
          secret: "s",
        },
      },
    },
  });
  assert.equal(account.accountId, "default");
  assert.equal(account.configured, true);
  assert.equal(account.tokenStatus, "available");
  assert.deepEqual(account.allowFrom, []);
});

test("an incomplete config is not configured", () => {
  const account = resolveMammothMailAccount({
    cfg: { channels: { mammothmail: { baseUrl: "https://mail.example.com" } } },
  });
  assert.equal(account.configured, false);
  assert.equal(account.tokenStatus, "missing");
});

test("allowFrom entries are normalized and trimmed", () => {
  const account = resolveMammothMailAccount({
    cfg: {
      channels: {
        mammothmail: {
          baseUrl: "https://mail.example.com",
          gatewayId: "gw-1",
          secret: "s",
          allowFrom: [" alice@example.com ", "", "bob@example.com"],
        },
      },
    },
  });
  assert.deepEqual(account.allowFrom, ["alice@example.com", "bob@example.com"]);
});
