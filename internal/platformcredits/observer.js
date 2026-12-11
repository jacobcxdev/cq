function watchPlatformCredits(pageOrigin, creditURL, loginURL, expectedOrg, mode) {
  if (window.top !== window || location.origin !== pageOrigin) return;

  const enrollRenewal = mode === "renew";
  const matchesOrg = org => (expectedOrg ? org === expectedOrg : /^org[-_][A-Za-z0-9][A-Za-z0-9_-]{0,149}$/.test(org || ""));
  let result, login, sequence = 0;
  Object.defineProperty(window, "__cqPlatformCredits", { value: () => {
    if (result) return result;
    if (document.querySelector('iframe[src^="https://challenges.cloudflare.com/cdn-cgi/challenge-platform/"]') ||
        (document.title === "Just a moment..." && performance.getEntriesByType("resource").some(entry =>
          entry.name.startsWith(pageOrigin + "/cdn-cgi/challenge-platform/")))) {
      return { error: "browser_verification" };
    }
  } });

  async function grantBody(response) {
    const reader = response.body.getReader();
    const decoder = new TextDecoder("utf-8", { fatal: true });
    let bytes = 0, body = "";
    try {
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        bytes += value.length;
        if (bytes > 256 * 1024) throw new Error("billing response too large");
        body += decoder.decode(value, { stream: true });
      }
      return body + decoder.decode();
    } catch (error) {
      void reader.cancel().catch(() => {});
      throw error;
    }
  }

  function readPlatformCache(key) {
    try {
      const entry = localStorage.getItem(key);
      if (entry && entry.length <= 64 * 1024) return JSON.parse(entry);
    } catch { /* An unusable cache is never an enrolment credential. */ }
  }

  function refreshGrant(accessToken) {
    const device = document.cookie.split(";").map(cookie => cookie.trim()).find(cookie => cookie.startsWith("oai-did="))?.slice(8);
    const device_id = /^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/i.test(device || "") ? device : "";
    const current = readPlatformCache("oai-auth:onboard");
    if (current?.accessToken === accessToken && typeof current.refreshToken === "string") {
      return { mode: "sdk", token: current.refreshToken, device_id };
    }
    const legacyPrefix = "@@auth0spajs@@::app_2SKx67EdpoN0G6j64rFvigXD::https://api.openai.com/v1::";
    for (const scope of ["openid profile email offline_access", "openid email profile offline_access"]) {
      const legacy = readPlatformCache(legacyPrefix + scope)?.body;
      if (legacy?.access_token === accessToken && typeof legacy.refresh_token === "string") {
        return { mode: "auth0", token: legacy.refresh_token, device_id };
      }
    }
  }

  async function acceptedLogin(reply, url, accessToken) {
    if (reply.status !== 200 || reply.redirected || reply.url !== url) return;
    try {
      const body = JSON.parse(await grantBody(reply.clone()));
      const session = body?.user?.session?.sensitive_id;
      if (typeof session === "string" && /^sess-[A-Za-z0-9_-]{20,200}$/.test(session)) {
        return { accessToken, session };
      }
    } catch { /* A malformed login response cannot authorise enrolment. */ }
  }

  const fetch = window.fetch;
  window.fetch = function(input, init) {
    let eligible = false, organisation, session;
    try {
      const url = new URL(typeof input === "object" && "url" in input ? input.url : input, location.href);
      const method = (init?.method || input?.method || "GET").toUpperCase();
      const loginOrganisation = url.searchParams.get("target_org_id");
      if (enrollRenewal && method === "POST" && url.origin + url.pathname === loginURL &&
          !url.username && !url.password && !url.hash && (!loginOrganisation || matchesOrg(loginOrganisation))) {
        const authorization = new Headers(init?.headers || input?.headers).get("Authorization") || "";
        if (/^Bearer [A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$/.test(authorization)) {
          const reply = fetch.apply(this, arguments);
          login = reply.then(response => acceptedLogin(response, url.href, authorization.slice(7)), () => undefined);
          return reply;
        }
      }
      eligible = url.href === creditURL && method === "GET";
      if (eligible) {
        const headers = new Headers(init?.headers || input?.headers);
        organisation = headers.get("OpenAI-Organization");
        if (enrollRenewal && matchesOrg(organisation)) {
          const authorization = headers.get("Authorization") || "";
          if (/^Bearer sess-[A-Za-z0-9_-]{20,200}$/.test(authorization)) session = authorization.slice(7);
        }
      }
    } catch { /* Leave unrelated browser requests alone. */ }

    if (!eligible) return fetch.apply(this, arguments);
    const request = ++sequence;
    const signIn = login;
    result = undefined;
    const publish = value => { if (request === sequence) result = value; };
    const response = enrollRenewal ? fetch.apply(this, arguments) : fetch.call(this, input, { ...init, cache: "no-store" });
    return response.then(reply => {
      if (request !== sequence) return reply;
      if (reply.redirected || reply.url !== creditURL) publish({ error: "unavailable" });
      else if (reply.status === 401) publish({ error: "login" });
      else if (!reply.ok || !organisation) publish({ error: "unavailable" });
      else if (!matchesOrg(organisation)) publish({ error: "organisation" });
      else if (enrollRenewal) {
        if (!session) {
          publish({ error: "login" });
          return reply;
        }
        void Promise.resolve(signIn).then(accepted => {
          const refresh = accepted?.session === session ? refreshGrant(accepted.accessToken) : undefined;
          publish(refresh ? { organisation, session, refresh, access_token: accepted.accessToken } : { error: "no_refresh_grant" });
        }).catch(() => publish({ error: "no_refresh_grant" }));
      } else {
        const observed_at = new Date().toISOString();
        void grantBody(reply.clone()).then(body => publish({ body, organisation, observed_at }),
          () => publish({ error: "unavailable" }));
      }
      return reply;
    }, error => {
      publish({ error: "unavailable" });
      throw error;
    });
  };
}
