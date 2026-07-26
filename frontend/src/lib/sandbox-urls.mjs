/**
 * @param {unknown} rawGatewayUrl
 * @param {string} fallbackProtocol
 */
function parseGateway(rawGatewayUrl, fallbackProtocol) {
  if (typeof rawGatewayUrl !== "string") return null;

  const value = rawGatewayUrl.trim();
  if (!value) return null;

  try {
    return new URL(value.includes("://") ? value : `${fallbackProtocol}//${value}`);
  } catch {
    return null;
  }
}

/**
 * @param {string} hostname
 */
function isIPAddress(hostname) {
  return hostname.includes(":") || /^\d{1,3}(?:\.\d{1,3}){3}$/.test(hostname);
}

/**
 * @param {string} sandboxId
 * @param {unknown} gatewayUrl
 * @param {string} routerDomain
 * @param {string} pageProtocol
 */
export function sandboxUrls(
  sandboxId,
  gatewayUrl,
  routerDomain,
  pageProtocol = typeof window === "undefined" ? "http:" : window.location.protocol,
) {
  if (routerDomain === "localhost") {
    return {
      api: "http://localhost:5000",
      preview: "http://localhost:3000",
      websocket: "ws://localhost:5000/api/v1/ws",
    };
  }

  const gateway = parseGateway(gatewayUrl, pageProtocol);
  const routerAuthority = gateway && !isIPAddress(gateway.hostname) ? gateway.host : routerDomain;
  const secure = pageProtocol === "https:" || gateway?.protocol === "https:";
  const httpProtocol = secure ? "https" : "http";
  const websocketProtocol = secure ? "wss" : "ws";

  return {
    api: `${httpProtocol}://${sandboxId}.5000.${routerAuthority}`,
    preview: `${httpProtocol}://${sandboxId}.3000.${routerAuthority}`,
    websocket: `${websocketProtocol}://${sandboxId}.5000.${routerAuthority}/api/v1/ws`,
  };
}
