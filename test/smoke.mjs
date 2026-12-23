// 冒烟测试：鉴权、CDP 连接、profile 持久化所需的页面操作、noVNC 页面和 websockify 握手。
// 用法：AIBROWSER_URL=http://127.0.0.1:8080 AIBROWSER_TOKEN=xxx node smoke.mjs
import assert from "node:assert/strict";
import { chromium } from "playwright-core";
import WebSocket from "ws";

const base = process.env.AIBROWSER_URL || "http://127.0.0.1:8080";
const token = process.env.AIBROWSER_TOKEN;
assert.ok(token, "需要 AIBROWSER_TOKEN");
const auth = { Authorization: `Bearer ${token}` };

async function status(path, headers = {}) {
  const res = await fetch(base + path, { headers, redirect: "manual" });
  return res.status;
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
await check("Playwright connectOverCDP 复用默认 context 打开页面", async () => {
  const browser = await chromium.connectOverCDP(base, { headers: auth, timeout: 15000 });
  try {
    const context = browser.contexts()[0];
    assert.ok(context, "没有默认 context，说明不是持久化 profile 的浏览器");
    const page = await context.newPage();
    await page.goto("data:text/html,<title>aibrowser-smoke</title><h1>ok</h1>");
    assert.equal(await page.title(), "aibrowser-smoke");
    const webdriver = await page.evaluate(() => navigator.webdriver);
    assert.equal(webdriver, false, `navigator.webdriver=${webdriver}`);
    await context.addCookies([{ name: "aibrowser_persist", value: "1", url: "https://example.com", expires: Math.floor(Date.now() / 1000) + 86400 }]);
    await page.close();
  } finally {
    await browser.close();
  }
});
if (process.env.AIBROWSER_EXPECT_COOKIE === "1") {
  await check("重启后 Cookie 仍在（profile 持久化）", async () => {
    const browser = await chromium.connectOverCDP(base, { headers: auth, timeout: 15000 });
    try {
      const cookies = await browser.contexts()[0].cookies("https://example.com");
      assert.ok(cookies.some((c) => c.name === "aibrowser_persist"), JSON.stringify(cookies));
    } finally {
      await browser.close();
    }
  });
}

for (const r of results) console.log(r.join("  "));
process.exit(results.some((r) => r[0] === "FAIL") ? 1 : 0);
