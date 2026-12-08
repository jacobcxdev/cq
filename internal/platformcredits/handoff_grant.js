function readPlatformGrant(expectedPage) {
  if (window.top !== window || location.href !== expectedPage) return null;

  function readPlatformCache(key) {
    try {
      const entry = localStorage.getItem(key);
      if (entry && entry.length <= 64 * 1024) return JSON.parse(entry);
    } catch { /* An unusable cache is never an enrolment credential. */ }
  }

  const device = document.cookie.split(";").map(cookie => cookie.trim())
    .find(cookie => cookie.startsWith("oai-did="))?.slice(8);
  const device_id = /^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/i.test(device || "") ? device : "";
  const sdk = readPlatformCache("oai-auth:onboard");
  if (typeof sdk?.accessToken === "string" && typeof sdk?.refreshToken === "string") {
    return { access_token: sdk.accessToken, refresh: { mode: "sdk", token: sdk.refreshToken, device_id } };
  }
  const legacyPrefix = "@@auth0spajs@@::app_2SKx67EdpoN0G6j64rFvigXD::https://api.openai.com/v1::";
  for (const scope of ["openid profile email offline_access", "openid email profile offline_access"]) {
    const tokens = readPlatformCache(legacyPrefix + scope)?.body;
    if (typeof tokens?.access_token === "string" && typeof tokens?.refresh_token === "string") {
      return { access_token: tokens.access_token, refresh: { mode: "auth0", token: tokens.refresh_token, device_id } };
    }
  }
  return null;
}
