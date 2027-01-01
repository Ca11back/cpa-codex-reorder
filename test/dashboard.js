async (page) => {
  // Run with playwright-cli run-code --filename=test/dashboard.js after
  // opening the local dashboard. No real management API or keys are used.
  const url = page.url().split("?")[0];
  if (!/^http:\/\/127\.0\.0\.1:\d+\/v0\/resource\/plugins\/codex-reorder\/dashboard$/.test(url))
    throw Error("Open a local Reorder dashboard first");
  const results = [];
  const html = await (await page.request.get(url)).text();
  const state = {
    config: { order: [], warmup: { mode: "off" } },
    accounts: [],
    sessions: [],
    now: new Date().toISOString(),
  };
  const check = (ok, label) => {
    if (!ok) throw Error(label);
    results.push(label);
  };
  const p = await page.context().newPage();
  p.setDefaultTimeout(4500);
  let calls = [],
    posts = [],
    states = 0,
    queue = [],
    blocked = false,
    code = 200,
    save = 200;
  await p.addInitScript(() => {
    window.confirm = () => true;
    if (location.search.includes("storage"))
      Object.defineProperty(window, "sessionStorage", {
        get() {
          throw new DOMException("blocked", "SecurityError");
        },
      });
  });
  await p.route("**/*", async (r) => {
    const path = r.request().url().split("?")[0];
    if (path.endsWith("/dashboard"))
      return r.fulfill({
        body: html,
        contentType: "text/html",
        headers: blocked ? { "Content-Security-Policy": "sandbox allow-scripts allow-forms" } : {},
      });
    if (path.endsWith("/state")) {
      states++;
      return r.fulfill({ status: code, json: state });
    }
    if (path.endsWith("/probe-targets"))
      return r.fulfill({
        json: {
          targets: [1, 2, 3, 4, 5].map((i) => ({ auth_id: "a" + i, auth_index: "x" + i, name: "n" + i })),
          interval_ms: 5,
          url: "http://example.invalid",
          user_agent: "test",
        },
      });
    if (path.endsWith("/api-call")) {
      calls.push(r.request().postDataJSON().auth_index);
      const outer = queue.shift() ?? 200;
      if (outer === 0) return r.abort();
      if (typeof outer === "object") return r.fulfill(outer);
      return r.fulfill({ status: outer, json: { status_code: 200, body: "{}" } });
    }
    if (path.endsWith("/probe")) {
      const body = r.request().postDataJSON();
      posts.push(body);
      return r.fulfill({ status: save, json: { ok: body.status_code === 200, error: "upstream" } });
    }
    return r.abort();
  });
  try {
    await p.goto(url + "?storage");
    await p.locator("#key").fill("test");
    await p.locator("#save").click();
    await p.waitForFunction(() => document.querySelector("#status").textContent.includes("更新于"));
    check(await p.isVisible("#connectionNotice"), "unavailable storage uses memory");
    const refresh = async () => {
      await p.locator("#toggle").click();
      await p.locator("#toggle").click();
    };
    const email = "same@example.invalid";
    state.accounts = ["first", "second"].map((id, i) => ({
      id, auth_index: id, email, order: i + 1, in_host: true, short_state: "idle",
      weekly_state: i ? "idle" : "provisional", warmup_pending: !i,
      warmup_last_result: i ? "confirmed" : "sent",
    }));
    state.warmup_batch = { items: state.accounts.map(a => ({ auth_id: a.id, status: "sent" })) };
    await refresh();
    await p.locator("#batchStatus").filter({hasText:"待确认 1 · 未确认 1"}).waitFor();
    const first = p.locator('tr[data-id="first"]');
    check((await first.innerText()).includes("已发送，待确认") && !(await first.innerText()).includes("未开始") &&
      await first.locator("[data-warmup]").count() === 0, "pending row blocks repeat opening");
    const labels = await p.locator("#batchResultList li").allTextContents();
    check(labels[0].includes("first") && labels[1].includes("second"), "duplicate emails have distinct labels");
    for (const a of state.accounts) {
      const window = minutes => ({used_percent: 0, reset_at: new Date(Date.now()+60000*minutes).toISOString()});
      Object.assign(a, {weekly_state:"open", weekly:window(10080), short_state:"open", short:window(300),
        warmup_pending:false, warmup_last_result:"confirmed"});
    }
    await refresh();
    await p.locator("#batchStatus").filter({hasText:"已开窗 2"}).waitFor();
    check(await p.locator("#accounts [data-warmup]").count() === 0 &&
      (await first.innerText()).includes("已用 0%") && !(await first.innerText()).includes("未开窗"),
      "live window replaces pending in table and summary");
    state.accounts = [];
    delete state.warmup_batch;
    const batch = async (label, inputs, n, m) => {
      queue = inputs;
      calls = [];
      posts = [];
      await p.locator("#probeAll").click();
      await p.waitForFunction(() => !document.querySelector("#probeAll").disabled);
      const status = await p.locator("#probeStatus").textContent();
      check(
        calls.length === n && posts.length === m && status.includes(n === 5 ? "完成" : "已停止"),
        label + " " + calls.length + "/" + posts.length + " " + status,
      );
    };
    for (const err of [404, 405, 429]) await batch("outer " + err, [err], 1, 0);
    await batch("invalid envelope", [{ json: {} }], 1, 0);
    await batch("proxy HTML", [{ body: "<html>" }], 1, 0);
    await batch("unknown 400", [{ status: 400, json: { error: "invalid url" } }], 1, 0);
    await batch("credential 400", [{ status: 400, json: { error: "auth token not found" } }], 5, 5);
    await batch("outer 502", [502, 502, 502], 3, 0);
    await batch("connection lost", [0, 0, 0], 3, 0);
    await batch("gateway streak reset", [502, 502, 200, 502, 502], 5, 1);
    await batch(
      "inner 401/429/503",
      [401, 429, 503].map((status_code) => ({ json: { status_code, body: "error" } })),
      5,
      5,
    );
    save = 404;
    await batch("probe route failure", [], 1, 1);
    save = 200;
    await batch("outer 401", [401], 1, 0);
    await p.waitForFunction(() => document.querySelector("#status").textContent.includes("401"));
    const after = states;
    await p.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
    await p.waitForTimeout(5350);
    check(states === after, "401 stops timer and foreground refresh");
    blocked = true;
    await p.goto(url + "?sandbox");
    check(
      (await p.isHidden("#key")) && (await p.locator("#connectionNotice").textContent()).includes("隔离"),
      "opaque origin refuses key",
    );
    blocked = false;
    await p.goto(url + "?normal");
    await p.clock.install();
    await p.locator("#key").fill("test");
    code = 503;
    await p.locator("#save").click();
    for (const delay of [10, 20, 40, 60]) {
      await p.waitForFunction(
        (d) => document.querySelector("#status").textContent.includes(d + " 秒后重试"),
        delay,
      );
      if (delay === 60) code = 200;
      await p.clock.fastForward(delay * 1000 + 50);
    }
    await p.waitForFunction(() => document.querySelector("#status").textContent.includes("更新于"));
    code = 403;
    await p.clock.fastForward(5100);
    await p.waitForFunction(() => document.querySelector("#status").textContent.includes("403"));
    const count = states;
    await p.clock.fastForward(65000);
    check(count === states && (await p.isVisible("#key")), "10/20/40/60 backoff, recovery at 5s, then 403 stops");
    await p.clock.resume();
    await p.route("**/bridge-host", r => r.fulfill({contentType:"text/html", body:"<body></body>"}));
    await p.goto(new URL("/bridge-host", url).href);
    await p.evaluate(({url, state}) => {
      sessionStorage.setItem("codex-reorder-management-key", "native-only");
      window.calls = [];
      const ctx = { mode: "full-web", pluginId: "codex-reorder", pluginRouteBase: "/scoped", runtimeGeneration: 1 };
      window.__CPAMP_PLUGIN_HOST__ = {
        version: 1,
        getBridgeContext: () => ctx,
        async request(caller, req) {
          window.calls.push(req);
          const reply = (data, status = 200) => ({ status, body: JSON.stringify(data), etag: '"rev1"' });
          if (window.revoked) return reply({}, 403);
          if (req.target === "config") return req.method === "GET" ? reply({}) : reply({}, 412);
          if (req.path.includes("/state?")) {
            if (ctx.runtimeGeneration === 1) return {status:409, errorCode:"plugin_generation_mismatch"};
            return reply(state);
          }
          if (req.path.endsWith("/probe-targets")) return reply({targets:[{auth_id:"mock",name:"demo"}]});
          if (req.path.endsWith("/probe-refresh")) return reply({ok:true});
          if (req.path.endsWith("/preview")) return reply({config:{},current:{entries:[]}, proposed:{entries:[]}});
          return reply({}, 404);
        },
        async refreshBridge() {
          ctx.runtimeGeneration++;
          return {status:"updated"};
        },
      };
      const frame = document.createElement("iframe");
      frame.src = url;
      document.body.append(frame);
    }, {url, state});
    const frame = p.frameLocator("iframe");
    await frame.locator("#status").filter({hasText:"更新于"}).waitFor();
    check(await frame.locator("#key").isHidden(), "Full Web connects through the host after generation refresh");
    await frame.locator("#probeAll").click();
    await frame.locator("#probeStatus").filter({hasText:"成功 1"}).waitFor();
    await frame.locator('[data-tab="settings"]').click();
    await frame.locator("#editToggle").click();
    await frame.locator("#preset").selectOption("quota");
    await frame.locator("#previewBox .cmp").waitFor();
    await frame.locator("#saveOrder").click();
    await frame.locator("#saveStatus").filter({hasText:"未覆盖"}).waitFor();
    const sent = await p.evaluate(() => window.calls);
    const writes = sent.filter(req => req.target === "config" && req.method === "PATCH");
    check(writes.length === 1 && writes[0].headers["If-Match"] === '"rev1"', "stale config write sends ETag once");
    check(sent.every(req => !req.headers.Authorization && (req.target === "config" ||
      req.path.startsWith("/v0/management/codex-reorder/"))), "only scoped requests without credentials");
    const quota = sent.find(req => req.path?.endsWith("/probe-refresh"));
    check(quota.method === "POST" && quota.body === '{"auth_id":"mock"}', "refresh sends only the account ID");
    await p.evaluate(() => { window.revoked = true; });
    await frame.locator("#toggle").click();
    await frame.locator("#toggle").click();
    await frame.locator("#connectionNotice").filter({hasText:"CPAMP"}).waitFor();
    check(await frame.locator("#key").isHidden() && await frame.locator("main").isHidden() &&
      await p.evaluate(() => sessionStorage.getItem("codex-reorder-management-key") === "native-only"),
      "host rejection hides data without switching to a native key");
    return results;
  } finally {
    await p.close();
  }
}
