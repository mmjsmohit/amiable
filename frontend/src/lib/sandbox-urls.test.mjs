import assert from "node:assert/strict";
import test from "node:test";

import { sandboxUrls } from "./sandbox-urls.mjs";

test("uses HTTPS and WSS when the Amiable page is secure", () => {
  assert.deepEqual(
    sandboxUrls(
      "sandbox-1",
      "http://amiable.mohittiwari.dev",
      "amiable.mohittiwari.dev",
      "https:",
    ),
    {
      api: "https://sandbox-1.5000.amiable.mohittiwari.dev",
      preview: "https://sandbox-1.3000.amiable.mohittiwari.dev",
      websocket: "wss://sandbox-1.5000.amiable.mohittiwari.dev/api/v1/ws",
    },
  );
});

test("uses the backend-provided gateway authority", () => {
  assert.deepEqual(
    sandboxUrls("sandbox-2", "https://router.example.com", "stale.example.com", "http:"),
    {
      api: "https://sandbox-2.5000.router.example.com",
      preview: "https://sandbox-2.3000.router.example.com",
      websocket: "wss://sandbox-2.5000.router.example.com/api/v1/ws",
    },
  );
});

test("preserves HTTP and WS for non-TLS router development", () => {
  assert.deepEqual(sandboxUrls("sandbox-3", "", "127.0.0.1.nip.io:8080", "http:"), {
    api: "http://sandbox-3.5000.127.0.0.1.nip.io:8080",
    preview: "http://sandbox-3.3000.127.0.0.1.nip.io:8080",
    websocket: "ws://sandbox-3.5000.127.0.0.1.nip.io:8080/api/v1/ws",
  });
});

test("retains the nip.io router domain when the gateway uses a raw IP", () => {
  assert.deepEqual(
    sandboxUrls("sandbox-6", "http://172.105.45.146:8080", "172.105.45.146.nip.io:8080", "http:"),
    {
      api: "http://sandbox-6.5000.172.105.45.146.nip.io:8080",
      preview: "http://sandbox-6.3000.172.105.45.146.nip.io:8080",
      websocket: "ws://sandbox-6.5000.172.105.45.146.nip.io:8080/api/v1/ws",
    },
  );
});

test("falls back to the configured router for a malformed gateway URL", () => {
  assert.deepEqual(sandboxUrls("sandbox-4", "://invalid", "router.example.com", "https:"), {
    api: "https://sandbox-4.5000.router.example.com",
    preview: "https://sandbox-4.3000.router.example.com",
    websocket: "wss://sandbox-4.5000.router.example.com/api/v1/ws",
  });
});

test("trims whitespace around a bare gateway authority", () => {
  assert.deepEqual(
    sandboxUrls("sandbox-5", "  router.example.com  ", "stale.example.com", "https:"),
    {
      api: "https://sandbox-5.5000.router.example.com",
      preview: "https://sandbox-5.3000.router.example.com",
      websocket: "wss://sandbox-5.5000.router.example.com/api/v1/ws",
    },
  );
});

test("handles cached sessions without a gateway URL", () => {
  for (const gatewayUrl of [undefined, null]) {
    assert.deepEqual(sandboxUrls("sandbox-7", gatewayUrl, "router.example.com", "https:"), {
      api: "https://sandbox-7.5000.router.example.com",
      preview: "https://sandbox-7.3000.router.example.com",
      websocket: "wss://sandbox-7.5000.router.example.com/api/v1/ws",
    });
  }
});

test("keeps the direct localhost development endpoints", () => {
  assert.deepEqual(sandboxUrls("ignored", "https://router.example.com", "localhost", "https:"), {
    api: "http://localhost:5000",
    preview: "http://localhost:3000",
    websocket: "ws://localhost:5000/api/v1/ws",
  });
});
