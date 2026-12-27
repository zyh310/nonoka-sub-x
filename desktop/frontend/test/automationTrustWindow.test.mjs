import assert from "node:assert/strict";
import test from "node:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { createFrontendSsrServer } from "./helpers/viteSsr.mjs";

test("the owned trust window puts its only visible title in the custom titlebar", async t => {
  const server = await createFrontendSsrServer(t);
  const { AutomationTrustWindow } = await server.ssrLoadModule("/src/app/AutomationTrustWindow.tsx");
  const markup = renderToStaticMarkup(createElement(AutomationTrustWindow, { token: "test" }));

  assert.match(markup, /<header class="topbar automation-trust-titlebar"><div class="brand"><b>授予 Automation 脚本完整权限？<\/b><\/div><\/header>/);
  assert.match(markup, /<main class="automation-trust-content" role="dialog"/);
  assert.match(markup, /aria-label="授予 Automation 脚本完整权限？"/);
  assert.doesNotMatch(markup, /<h[1-6]\b|class="(?:modal|box confirm)"/);
  assert.doesNotMatch(markup.split("<main")[1], /授予 Automation 脚本完整权限？(?=[^\"]*<)/);
  assert.match(markup, /此脚本及当前依赖将获得完整的文件、进程和 FFI 权限。/);
  assert.match(markup, /id="automation-trust-path"/);
  assert.match(markup, />取消<\/button><button[^>]+>信任此脚本<\/button>/);
});
