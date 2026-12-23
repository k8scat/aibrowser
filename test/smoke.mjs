// 冒烟测试：鉴权、CDP 连接、noVNC/websockify、文件上传下载、桌面录屏、浏览器状态导入导出与重建持久化。
// 用法：AIBROWSER_URL=http://127.0.0.1:8080 AIBROWSER_TOKEN=xxx node smoke.mjs
import assert from "node:assert/strict";
import { chromium } from "playwright-core";
import WebSocket from "ws";

const base = process.env.AIBROWSER_URL || "http://127.0.0.1:8080";
const token = process.env.AIBROWSER_TOKEN;
assert.ok(token, "需要 AIBROWSER_TOKEN");
const auth = { Authorization: `Bearer ${token}` };
const jsonAuth = { ...auth, "Content-Type": "application/json" };

async function status(path, headers = {}) {
  const res = await fetch(base + path, { headers, redirect: "manual" });
  return res.status;
}

async function apiJson(path, options = {}) {
  const res = await fetch(base + path, {
    ...options,
    headers: { ...auth, ...(options.headers || {}) },
  });
  const body = await res.json();
  return { status: res.status, body };
}

const results = [];
async function check(name, fn) {
  try {
    await fn();
    results.push(["PASS", name]);
  } catch (error) {
    results.push(["FAIL", name, error.message]);
  }
}

await check("healthz 不需要鉴权", async () => assert.equal(await status("/healthz"), 200));
await check("无令牌访问 CDP 返回 401", async () => assert.equal(await status("/json/version"), 401));
await check("错误令牌返回 401", async () => assert.equal(await status("/json/version", { Authorization: "Bearer wrong" }), 401));
await check("无令牌访问 /v1/* 接口返回 401", async () => {
  assert.equal(await status("/v1/file/list"), 401);
  assert.equal(await status("/v1/browser/state"), 401);
  const recRes = await fetch(base + "/v1/display/record", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ action: "status" }),
  });
  assert.equal(recRes.status, 401);
});
await check("Bearer 令牌访问 CDP 返回 200，ws 地址已改写", async () => {
  const res = await fetch(base + "/json/version", { headers: auth });
  assert.equal(res.status, 200);
  const body = await res.json();
  const host = new URL(base).host;
  assert.ok(body.webSocketDebuggerUrl.startsWith(`ws://${host}/devtools/browser/`), body.webSocketDebuggerUrl);
});
await check("?token= 入口写 Cookie 并跳转 noVNC", async () => {
  const res = await fetch(`${base}/?token=${token}`, { redirect: "manual" });
  assert.equal(res.status, 302);
  assert.match(res.headers.get("set-cookie") || "", /aibrowser_token=/);
  assert.match(res.headers.get("location") || "", /\/vnc\/vnc\.html/);
});
await check("Cookie 访问 noVNC 页面", async () => {
  assert.equal(await status("/vnc/vnc.html", { Cookie: `aibrowser_token=${token}` }), 200);
  assert.equal(await status("/vnc/vnc.html"), 401);
});
await check("websockify 握手并收到 RFB 版本", async () => {
  const wsUrl = base.replace(/^http/, "ws") + "/websockify";
  const banner = await new Promise((resolve, reject) => {
    const ws = new WebSocket(wsUrl, ["binary"], { headers: auth });
    const timer = setTimeout(() => reject(new Error("超时")), 5000);
    ws.on("message", (data) => { clearTimeout(timer); ws.close(); resolve(Buffer.from(data).toString()); });
    ws.on("error", reject);
  });
  assert.match(banner, /^RFB 003\.00\d/);
});

if (process.env.AIBROWSER_EXPECT_COOKIE !== "1") {
  await check("文件上传、列表、Range 下载、路径隔离与删除", async () => {
    const content = "hello-aibrowser-文件测试-123456";
    const form = new FormData();
    form.append("path", "uploads/测试样本.txt");
    form.append("file", new Blob([content], { type: "text/plain" }), "测试样本.txt");
    const upRes = await fetch(base + "/v1/file/upload", { method: "POST", headers: auth, body: form });
    assert.equal(upRes.status, 200);
    const upBody = await upRes.json();
    assert.equal(upBody.success, true);
    const savedPath = upBody.data.path;
    assert.ok(savedPath.endsWith("/uploads/测试样本.txt"), savedPath);

    // 列表可见上传文件，且根目录列表隐藏 profile
    const listUploads = await apiJson("/v1/file/list?path=uploads");
    assert.equal(listUploads.status, 200);
    assert.ok(listUploads.body.data.entries.some((e) => e.name === "测试样本.txt"));

    const listRoot = await apiJson("/v1/file/list?path=.");
    assert.equal(listRoot.status, 200);
    assert.ok(!listRoot.body.data.entries.some((e) => e.name === "profile"), "不应暴露 profile 目录");

    // 完整下载与 Range 分片下载
    const dlRes = await fetch(`${base}/v1/file/download?path=${encodeURIComponent(savedPath)}`, { headers: auth });
    assert.equal(dlRes.status, 200);
    assert.equal(await dlRes.text(), content);

    const rangeRes = await fetch(`${base}/v1/file/download?path=${encodeURIComponent(savedPath)}`, {
      headers: { ...auth, Range: "bytes=0-4" },
    });
    assert.equal(rangeRes.status, 206);
    assert.equal(await rangeRes.text(), "hello");

    // 禁止路径穿越和访问 profile
    const traversal = await apiJson("/v1/file/list?path=../../etc");
    assert.equal(traversal.status, 403);
    const profileDeny = await apiJson("/v1/file/list?path=profile");
    assert.equal(profileDeny.status, 403);

    // 删除测试文件
    const del = await apiJson("/v1/file/delete", {
      method: "POST",
      headers: jsonAuth,
      body: JSON.stringify({ path: savedPath }),
    });
    assert.equal(del.status, 200);
  });

  await check("桌面录屏启动、并发互斥、停止生成可播放 MP4 并下载", async () => {
    const startRes = await apiJson("/v1/display/record", {
      method: "POST",
      headers: jsonAuth,
      body: JSON.stringify({ action: "start", fps: 10, max_duration: 30 }),
    });
    assert.equal(startRes.status, 200, JSON.stringify(startRes.body));
    assert.equal(startRes.body.data.status, "recording");
    const recPath = startRes.body.data.save_path;

    // 并发再次启动应返回 409
    const dupRes = await apiJson("/v1/display/record", {
      method: "POST",
      headers: jsonAuth,
      body: JSON.stringify({ action: "start" }),
    });
    assert.equal(dupRes.status, 409);

    await new Promise((r) => setTimeout(r, 1200));

    const stopRes = await apiJson("/v1/display/record", {
      method: "POST",
      headers: jsonAuth,
      body: JSON.stringify({ action: "stop" }),
    });
    assert.equal(stopRes.status, 200, JSON.stringify(stopRes.body));
    assert.equal(stopRes.body.data.status, "stopped");
    assert.ok(stopRes.body.data.file_size_bytes > 256, `录屏文件过小: ${stopRes.body.data.file_size_bytes}`);

    const listRecs = await apiJson("/v1/display/recordings");
    assert.equal(listRecs.status, 200);
    assert.ok(listRecs.body.data.recordings.some((r) => r.path === recPath));

    const mp4Res = await fetch(`${base}/v1/file/download?path=${encodeURIComponent(recPath)}`, { headers: auth });
    assert.equal(mp4Res.status, 200);
    const buf = Buffer.from(await mp4Res.arrayBuffer());
    assert.equal(buf.subarray(4, 8).toString("ascii"), "ftyp", "不是有效的 MP4 ftyp 文件头");

    await apiJson("/v1/file/delete", {
      method: "POST",
      headers: jsonAuth,
      body: JSON.stringify({ path: recPath }),
    });
  });

  await check("Playwright connectOverCDP 与浏览器状态导入导出（Cookies + localStorage）", async () => {
    const futureExp = Math.floor(Date.now() / 1000) + 86400;
    const sampleState = {
      cookies: [
        {
          name: "aibrowser_persist",
          value: "1",
          domain: "example.com",
          path: "/",
          expires: futureExp,
          httpOnly: false,
          secure: true,
          sameSite: "Lax",
        },
        {
          name: "temp_cookie",
          value: "drop_me",
          domain: "state.example.com",
          path: "/",
          expires: futureExp,
          httpOnly: true,
          secure: true,
          sameSite: "Lax",
        },
      ],
      origins: [
        {
          origin: "https://state.example.com",
          localStorage: [
            { name: "auth_token", value: "tok_smoke_123" },
            { name: "tenant", value: "中文租户" },
          ],
        },
      ],
    };

    const loadRes = await apiJson("/v1/browser/state/load", {
      method: "POST",
      headers: jsonAuth,
      body: JSON.stringify({ state: sampleState, clear_existing: true }),
    });
    assert.equal(loadRes.status, 200, JSON.stringify(loadRes.body));
    assert.equal(loadRes.body.data.cookie_count, 2);
    assert.equal(loadRes.body.data.origin_count, 1);

    // 精确删除单个 Cookie，不应误删 aibrowser_persist
    const delCookie = await apiJson("/v1/browser/cookies?name=temp_cookie&domain=state.example.com", {
      method: "DELETE",
    });
    assert.equal(delCookie.status, 200);

    const cookiesRes = await apiJson("/v1/browser/cookies");
    assert.equal(cookiesRes.status, 200);
    assert.ok(cookiesRes.body.data.cookies.some((c) => c.name === "aibrowser_persist"));
    assert.ok(!cookiesRes.body.data.cookies.some((c) => c.name === "temp_cookie"));

    // 保存状态到文件并校验导出结构
    const saveRes = await apiJson("/v1/browser/state/save", {
      method: "POST",
      headers: jsonAuth,
      body: JSON.stringify({ path: "states/smoke.json", include_state: true }),
    });
    assert.equal(saveRes.status, 200, JSON.stringify(saveRes.body));
    const exportedOrigin = saveRes.body.data.state.origins.find((o) => o.origin === "https://state.example.com");
    assert.ok(exportedOrigin, JSON.stringify(saveRes.body.data.state));
    assert.deepEqual(
      Object.fromEntries(exportedOrigin.localStorage.map((x) => [x.name, x.value])),
      { auth_token: "tok_smoke_123", tenant: "中文租户" },
    );

    // Playwright 复用默认持久化 context 打开页面
    const browser = await chromium.connectOverCDP(base, { headers: auth, timeout: 15000 });
    try {
      const context = browser.contexts()[0];
      assert.ok(context, "没有默认 context，说明不是持久化 profile 的浏览器");
      const page = await context.newPage();
      await page.goto("data:text/html,<title>aibrowser-smoke</title><h1>ok</h1>");
      assert.equal(await page.title(), "aibrowser-smoke");
      const webdriver = await page.evaluate(() => navigator.webdriver);
      assert.equal(webdriver, false, `navigator.webdriver=${webdriver}`);
      await page.close();
    } finally {
      await browser.close();
    }
  });
}

if (process.env.AIBROWSER_EXPECT_COOKIE === "1") {
  await check("重启后 Cookie 与 localStorage 状态仍在（profile 持久化）", async () => {
    const browser = await chromium.connectOverCDP(base, { headers: auth, timeout: 15000 });
    try {
      const cookies = await browser.contexts()[0].cookies("https://example.com");
      assert.ok(cookies.some((c) => c.name === "aibrowser_persist"), JSON.stringify(cookies));
    } finally {
      await browser.close();
    }

    const stateRes = await apiJson("/v1/browser/state");
    assert.equal(stateRes.status, 200, JSON.stringify(stateRes.body));
    const originEntry = stateRes.body.data.origins.find((o) => o.origin === "https://state.example.com");
    assert.ok(originEntry, `重启后未导出 localStorage: ${JSON.stringify(stateRes.body.data)}`);
    assert.deepEqual(
      Object.fromEntries(originEntry.localStorage.map((x) => [x.name, x.value])),
      { auth_token: "tok_smoke_123", tenant: "中文租户" },
    );
  });
}

for (const r of results) console.log(r.join("  "));
process.exit(results.some((r) => r[0] === "FAIL") ? 1 : 0);
