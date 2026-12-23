// aibrowser-manager 端到端冒烟测试：
// 1. 新建浏览器容器实例（自动新建持久化 Profile + 真实拉起 Docker 容器）
// 2. 通过 manager 网关使用 Playwright connectOverCDP 连接并写入持久化 Cookie
// 3. 验证 noVNC 页面与 websockify VNC RFB 握手
// 4. 删除浏览器容器实例（验证 Docker 容器已销毁、Profile 持久化保留并回到空闲状态）
// 5. 新建第二个浏览器容器实例并重新挂载同一个 Profile，验证 Cookie 仍然保留
// 6. 销毁实例并删除空闲 Profile
import assert from "node:assert/strict";
import { chromium } from "playwright-core";
import WebSocket from "ws";

const base = process.env.AIBROWSER_MANAGER_URL || "http://127.0.0.1:28090";
const apiToken = process.env.AIBROWSER_MANAGER_API_TOKEN || "";
const authHeaders = apiToken ? { Authorization: `Bearer ${apiToken}` } : {};

async function api(method, path, body) {
  const headers = { ...authHeaders };
  let payload;
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
    payload = JSON.stringify(body);
  }
  const res = await fetch(base + path, { method, headers, body: payload });
  const text = await res.text();
  let json = null;
  try {
    json = JSON.parse(text);
  } catch {}
  return { status: res.status, headers: res.headers, text, json };
}

let profileId = "";
let firstInstanceId = "";
let secondInstanceId = "";

console.log("== 1. 检查 manager /healthz");
{
  const res = await api("GET", "/healthz");
  assert.equal(res.status, 200);
  assert.equal(res.json?.status, "ok");
  console.log("PASS  healthz ok, driver=" + res.json?.driver);
}

console.log("== 2. 新建浏览器容器实例（同时创建持久化 Profile）");
{
  const res = await api("POST", "/v1/instances", {
    name: "smoke-browser-1",
    profile_name: "Smoke Persistent Profile",
    profile_description: "E2E persistence test",
  });
  assert.equal(res.status, 201, res.text);
  firstInstanceId = res.json.instance_id;
  profileId = res.json.profile_id;
  assert.ok(firstInstanceId.startsWith("brw_"));
  assert.ok(profileId.startsWith("prof_"));
  assert.equal(res.json.status, "running");
  console.log(`PASS  已启动容器实例 ${firstInstanceId}，挂载 Profile ${profileId}`);

  // 检验 handoff 页面与 Cookie 授权 noVNC / websockify
  const handoffRes = await fetch(base + res.json.handoff_url);
  assert.equal(handoffRes.status, 200);
  const handoffHtml = await handoffRes.text();
  const srcMatch = handoffHtml.match(/<iframe[^>]*\bsrc="([^"]+)"/i);
  assert.ok(srcMatch, handoffHtml);
  const iframeUrl = new URL(srcMatch[1], base);
  assert.equal(iframeUrl.searchParams.get("path"), "websockify", srcMatch[1]);
  const resolvedWsHttpUrl = new URL(iframeUrl.searchParams.get("path"), iframeUrl);
  assert.equal(resolvedWsHttpUrl.pathname, `/v1/instances/${firstInstanceId}/novnc/websockify`);
  const setCookie = handoffRes.headers.get("set-cookie") || "";
  const cookiePair = setCookie.split(";")[0];
  assert.ok(cookiePair.includes(`aibrowser_handoff_${firstInstanceId}=`), setCookie);

  const vncRes = await fetch(iframeUrl.toString(), {
    headers: { Cookie: cookiePair },
  });
  assert.equal(vncRes.status, 200);

  const wsUrl = resolvedWsHttpUrl.toString().replace(/^http/, "ws");
  const banner = await new Promise((resolve, reject) => {
    const ws = new WebSocket(wsUrl, ["binary"], { headers: { Cookie: cookiePair } });
    const timer = setTimeout(() => reject(new Error("websockify 超时")), 6000);
    ws.on("message", (data) => {
      clearTimeout(timer);
      ws.close();
      resolve(Buffer.from(data).toString());
    });
    ws.on("error", reject);
  });
  assert.match(banner, /^RFB 003\.00\d/);
  console.log("PASS  通过 manager 网关验证 noVNC 页面与 VNC RFB WebSocket 握手成功");
}

console.log("== 3. 通过 manager CDP 网关连接并写入持久化 Cookie");
{
  const cdpEndpoint = `${base}/v1/instances/${firstInstanceId}/cdp`;
  const browser = await chromium.connectOverCDP(cdpEndpoint, { headers: authHeaders, timeout: 20000 });
  try {
    const context = browser.contexts()[0];
    assert.ok(context, "应复用默认持久化 context");
    const page = await context.newPage();
    await page.goto("data:text/html,<title>manager-smoke</title><h1>ok</h1>");
    await context.addCookies([
      {
        name: "manager_profile_persist",
        value: "remount-ok",
        url: "https://example.com",
        expires: Math.floor(Date.now() / 1000) + 86400,
      },
    ]);
    await page.close();
  } finally {
    await browser.close();
  }
  console.log("PASS  通过 manager CDP 网关写入持久化 Cookie 成功");
}

console.log("== 4. 删除第一个浏览器容器实例（保留 Profile 数据）");
{
  const delRes = await api("DELETE", `/v1/instances/${firstInstanceId}`);
  assert.equal(delRes.status, 200, delRes.text);
  assert.equal(delRes.json?.profile_preserved, true);

  const profRes = await api("GET", `/v1/profiles/${profileId}`);
  assert.equal(profRes.status, 200);
  assert.equal(profRes.json?.active_instance_id || "", "");
  console.log("PASS  容器实例已销毁，Profile 保留且回到空闲未挂载状态");
}

console.log("== 5. 新建第二个浏览器容器实例并重新挂载同一 Profile");
{
  const res = await api("POST", "/v1/instances", {
    name: "smoke-browser-2",
    profile_id: profileId,
  });
  assert.equal(res.status, 201, res.text);
  secondInstanceId = res.json.instance_id;
  assert.notEqual(secondInstanceId, firstInstanceId);
  assert.equal(res.json.profile_id, profileId);

  const cdpEndpoint = `${base}/v1/instances/${secondInstanceId}/cdp`;
  const browser = await chromium.connectOverCDP(cdpEndpoint, { headers: authHeaders, timeout: 20000 });
  try {
    const cookies = await browser.contexts()[0].cookies("https://example.com");
    const hit = cookies.find((c) => c.name === "manager_profile_persist");
    assert.equal(hit?.value, "remount-ok", JSON.stringify(cookies));
  } finally {
    await browser.close();
  }
  console.log(`PASS  新容器实例 ${secondInstanceId} 重新挂载 Profile ${profileId} 后持久化 Cookie 完整恢复`);
}

console.log("== 6. 清理容器实例与 Profile");
{
  assert.equal((await api("DELETE", `/v1/instances/${secondInstanceId}`)).status, 200);
  assert.equal((await api("DELETE", `/v1/profiles/${profileId}`)).status, 200);
  console.log("PASS  容器实例与空闲 Profile 清理完成");
}
