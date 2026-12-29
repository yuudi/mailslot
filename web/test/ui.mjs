// After make build, run npm run test:ui from web/. Set CHROMIUM_PATH if needed.
import { test } from "node:test";
import { strict as assert } from "node:assert";
import { spawn } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import { once } from "node:events";
import { mkdtemp, rm } from "node:fs/promises";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { DatabaseSync } from "node:sqlite";
import { setTimeout as delay } from "node:timers/promises";
import { chromium } from "playwright-core";

test("embedded admin panel with an isolated data directory", async (t) => {
  const dir = await mkdtemp(join(tmpdir(), "mailslot-test-"));
  const listener = createServer().listen(0, "127.0.0.1");
  await once(listener, "listening");
  const addr = "127.0.0.1:" + listener.address().port;
  const origin = "http://" + addr;
  const password = randomBytes(16).toString("hex");
  listener.close();
  const child = spawn(
    resolve(process.env.MAILSLOT_BINARY || "../build/mailslot"),
    [],
    {
      cwd: dir,
      env: {
        ADMIN_PASSWORD: password,
        MASTER_KEY: randomBytes(32).toString("base64"),
        LISTEN_ADDR: addr,
        BASE_URL: origin,
      },
    },
  );
  const exit = once(child, "exit").catch(() => []);
  t.after(async () => {
    child.kill();
    await exit;
    await rm(dir, { recursive: true, force: true });
  });
  for (let n = 0; n < 100; n++) {
    if (child.exitCode !== null) throw Error("Backend exited unexpectedly");
    if (
      await fetch(origin + "/healthz")
        .then((r) => r.ok)
        .catch(() => false)
    )
      break;
    await delay(100);
  }
  const browser = await chromium.launch({
    executablePath: process.env.CHROMIUM_PATH || "/usr/bin/chromium",
  });
  t.after(() => browser.close());
  const p = await browser.newPage({ locale: "zh-TW" });
  const cdp = await p.context().newCDPSession(p);
  await cdp.send("Emulation.setTimezoneOverride", {
    timezoneId: "Asia/Shanghai",
  });
  const errors = [];
  let cancelClear = false;
  p.on("pageerror", (e) => errors.push(e.message));
  p.on("dialog", (d) => {
    if (
      cancelClear ||
      d.message().includes("local messages outside the new scope")
    )
      return d.dismiss();
    return d.accept();
  });
  p.setDefaultTimeout(10000);
  const btn = (name) => p.getByRole("button", { name, exact: true }).first();
  const nav = (name) => p.getByRole("link", { name, exact: true }).click();
  const see = (name) => p.getByText(name, { exact: true }).waitFor();
  await p.goto(origin);
  await see("管理员登录");
  assert.equal(
    await p.evaluate(() => localStorage.getItem("language")),
    "zh-CN",
  );
  await btn("English").click();
  await p.reload();
  await see("Admin sign in");
  const icon = await p.locator('link[rel="icon"]').getAttribute("href");
  const favicon = await fetch(new URL(icon, origin));
  assert.equal(favicon.status, 200);
  assert.match(favicon.headers.get("content-type"), /^image\/svg\+xml/);
  await p.locator("input[type=password]").fill(password);
  await btn("Sign in").click();
  await p.getByRole("heading", { name: "Overview" }).waitFor();
  const manage = p.getByRole("link", { name: "Manage mailboxes", exact: true });
  await manage.waitFor();
  assert.equal(await manage.locator("svg").count(), 0);
  await nav("Rule sets");
  await btn("Create rule set").click();
  await p.getByLabel("Name", { exact: true }).fill("Example");
  await p.getByLabel("Include all current").check();
  await btn("+ Add rule").click();
  await p.getByLabel("Rule name").fill("Test");
  await p.getByLabel("Value").fill("OTP");
  await p.getByLabel("Action").first().selectOption("partial");
  await p.getByLabel("Subject", { exact: true }).check();
  await btn("Save rule set").click();
  await see("Example");
  await nav("MCP access");
  await btn("Create token").click();
  await p.getByLabel("Name", { exact: true }).fill("Test");
  await p.locator("dialog button.primary").click();
  await p.locator("dialog pre").waitFor();
  await btn("Close").click();
  await btn("Revoke").click();
  await see("Revoked");
  // Use a separate origin for the client's callback, intercepted locally.
  const callback = "https://mcp-client.example/callback";
  await p.route(callback + "**", (route) =>
    route.fulfill({ contentType: "text/plain", body: "Client callback" }),
  );
  const registered = await fetch(origin + "/oauth/register", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      client_name: "Browser fixture",
      redirect_uris: [callback],
      token_endpoint_auth_method: "none",
      grant_types: ["authorization_code", "refresh_token"],
    }),
  });
  assert.equal(registered.status, 201);
  const { client_id } = await registered.json();
  const verifier = randomBytes(32).toString("base64url");
  const resource = origin + "/mcp";
  const authorize =
    origin +
    "/oauth/authorize?" +
    new URLSearchParams({
      client_id,
      redirect_uri: callback,
      resource,
      state: "browser-state",
      response_type: "code",
      scope: "mcp:read",
      code_challenge_method: "S256",
      code_challenge: createHash("sha256").update(verifier).digest("base64url"),
    });
  await btn("Sign out").click();
  await see("Admin sign in");
  await p.goto(authorize);
  await p.locator("input[type=password]").fill(password);
  await btn("Sign in").click();
  await see("Browser fixture");
  await see(callback);
  assert.equal(await btn("Approve").isDisabled(), true);
  await btn("Deny").click();
  await p.waitForURL(callback + "**");
  assert.equal(new URL(p.url()).searchParams.get("error"), "access_denied");
  await p.goto(authorize);
  await p.getByLabel("Access rule set").selectOption("default");
  await btn("Approve").click();
  await p.waitForURL(callback + "**");
  const result = new URL(p.url()).searchParams;
  assert.equal(result.get("state"), "browser-state");
  assert.equal(result.get("iss"), origin);
  const exchange = await fetch(origin + "/oauth/token", {
    method: "POST",
    body: new URLSearchParams({
      grant_type: "authorization_code",
      code: result.get("code"),
      client_id,
      redirect_uri: callback,
      resource,
      code_verifier: verifier,
    }),
  });
  assert.equal(exchange.status, 200);
  const { access_token } = await exchange.json();
  await p.goto(origin + "/#tokens");
  const grant = p.getByRole("row").filter({ hasText: "Browser fixture" });
  await grant.getByRole("combobox").selectOption({ label: "Example" });
  await p.waitForFunction(
    () =>
      document
        .querySelector("section select")
        ?.selectedOptions[0].textContent.trim() === "Example",
  );
  await grant.getByRole("button", { name: "Revoke" }).click();
  await grant.getByText("Revoked").waitFor();
  const revoked = await fetch(resource, {
    method: "POST",
    headers: { Authorization: "Bearer " + access_token },
  });
  assert.equal(revoked.status, 401);
  await nav("Settings");
  const attachment = p.getByLabel("Max attachment (MB)");
  const cache = p.getByLabel("Active cache limit (MB)");
  assert.equal(await attachment.inputValue(), "25");
  assert.equal(await cache.inputValue(), "5120");
  await attachment.fill("12.5");
  await cache.fill("32.25");
  const settingsRequest = p.waitForRequest(
    (r) => r.url() === origin + "/api/settings" && r.method() === "PUT",
  );
  await btn("Save settings").click();
  const settings = (await settingsRequest).postDataJSON();
  assert.equal(settings.max_attachment, 12.5 * 1024 ** 2);
  assert.equal(settings.max_cache, 32.25 * 1024 ** 2);
  await see("Settings saved");
  assert.equal(await attachment.inputValue(), "12.5");
  assert.equal(await cache.inputValue(), "32.25");
  await nav("Messages");
  await see("No matching messages.");
  await nav("Mailboxes");
  const date = p.getByLabel("Start date (blank for all)");
  async function addMailbox(startDate) {
    await btn("Add mailbox").click();
    assert.match(await date.inputValue(), /^\d{4}-\d{2}-\d{2}$/);
    await date.fill(startDate);
    await p.getByLabel("Email address").fill("user@example.com");
    // Keep the fixture offline so no upstream accounts are touched.
    await p.getByLabel("IMAP host").fill("127.0.0.1");
    await p.getByLabel("Port").fill("1");
    await p.getByLabel("IMAP password").fill("test-only");
    await btn("Save").click();
  }
  await addMailbox("2024-01-01");
  await btn("Pause").click();
  await btn("Resume").waitFor();
  const db = new DatabaseSync(join(dir, "data", "mailslot.db"));
  t.after(() => db.close());
  db.exec("PRAGMA busy_timeout=10000");
  db.function("mailslot_lower", { deterministic: true }, (s) =>
    s.toLowerCase(),
  );
  const originalBox = db.prepare("SELECT id, start_utc FROM mailboxes").get();
  assert.equal(
    originalBox.start_utc,
    Date.parse("2023-12-31T16:00:00Z") / 1000,
  );
  const message = {
    id: "fixture",
    mailbox_id: originalBox.id,
    subject: "Retained message",
    text: "Retained local body",
    received_at: Date.parse("2024-01-02T02:00:00Z") / 1000,
  };
  const insertMessage = db.prepare(
    "INSERT INTO messages(id, mailbox_id, remote_id, received_at, data) VALUES (?, ?, ?, ?, ?)",
  );
  function insert(m) {
    insertMessage.run(
      m.id,
      m.mailbox_id,
      m.id,
      m.received_at,
      JSON.stringify(m),
    );
  }
  insert(message);
  await cdp.send("Emulation.setTimezoneOverride", {
    timezoneId: "America/Los_Angeles",
  });
  await p.reload();
  await btn("Edit").click();
  assert.equal(await date.inputValue(), "2024-01-01");
  await btn("Save").click();
  await date.waitFor({ state: "hidden" });
  assert.equal(
    db.prepare("SELECT start_utc FROM mailboxes").get().start_utc,
    originalBox.start_utc,
  );
  await btn("Edit").click();
  await date.fill("2024-01-03");
  const confirmation = p.waitForEvent("dialog");
  await btn("Save").click();
  assert.equal(
    (await confirmation).message(),
    "Remove 1 local messages outside the new scope?",
  );
  await btn("Close").click();
  await btn("Edit").click();
  assert.equal(await date.inputValue(), "2024-01-01");
  await btn("Close").click();

  // Local totals include mail hidden by the default rule set.
  for (let n = 1; n <= 40; n++) {
    insert({
      ...message,
      id: "sample-" + n,
      subject: "Sample " + n,
      received_at: message.received_at + n,
    });
  }
  const count = (value) =>
    p
      .getByRole("row")
      .filter({ hasText: "user@example.com" })
      .getByRole("cell", { name: String(value), exact: true })
      .waitFor();
  await nav("Overview");
  await count(41);
  await nav("Mailboxes");
  await count(41);
  await nav("Messages");
  await btn("Sample 40").waitFor();
  await btn("Page 2").click();
  await btn("Sample 20").waitFor();
  const jump = p.getByLabel("Page number");
  await jump.fill("4");
  assert.equal(await btn("Go to page").isDisabled(), true);
  await jump.fill("3");
  await jump.press("Enter");
  await btn("Retained message").waitFor();

  await nav("Rule sets");
  const editExample = p
    .getByRole("row")
    .filter({ hasText: "Example" })
    .getByRole("button", { name: "Edit & test" });
  await editExample.click();
  const dialog = p.getByRole("dialog");
  const recent = dialog.getByRole("listitem");
  await see("Sample 40");
  assert.equal(await recent.count(), 10);
  await see("Sample 31");
  const form = dialog.locator("form").first();
  const panelTitle = dialog.getByText("Test draft on local mail");
  assert.ok(
    (await panelTitle.boundingBox()).x >
      (await form.boundingBox()).x + (await form.boundingBox()).width,
  );
  await p.setViewportSize({ width: 375, height: 812 });
  assert.ok(
    (await panelTitle.boundingBox()).y >
      (await form.boundingBox()).y + (await form.boundingBox()).height,
  );
  assert.ok(await dialog.evaluate((d) => d.scrollWidth <= d.clientWidth));
  await p.setViewportSize({ width: 1280, height: 720 });
  await btn("Page 2").click();
  await see("Sample 30");
  await dialog.getByText("Sample 21", { exact: true }).click();
  await see("Test · No match");
  assert.ok(
    await panelTitle.evaluate((el) => {
      const { x, y } = el.getBoundingClientRect();
      return document.elementFromPoint(x + 1, y + 1) === el;
    }),
  );
  await p.getByLabel("Search local mail").fill("Retained message");
  await btn("Find messages").click();
  await dialog.getByText("Retained message", { exact: true }).click();
  await see("Test · No match");
  await p.getByLabel("Value").fill("Retained");
  await see("Test · Matched");
  await dialog.getByRole("heading", { name: "Rule test Partial" }).waitFor();

  const perMailbox = p.getByLabel("Customize rules by mailbox");
  assert.equal(await perMailbox.isChecked(), false);
  await perMailbox.check();
  const globalTab = p.getByRole("tab", { name: "Global" });
  const boxTab = p.getByRole("tab", { name: "user@example.com" });
  assert.equal(await globalTab.getAttribute("aria-selected"), "true");
  await boxTab.click();
  assert.equal(await p.getByLabel("Inherit global rules").isChecked(), true);
  assert.equal(await p.getByLabel("Value").count(), 0);
  await p
    .getByRole("tabpanel")
    .getByText("Retained", { exact: true })
    .waitFor();
  await p.getByLabel("Independent rules").check();
  assert.equal(await p.getByLabel("Value").inputValue(), "Retained");
  await p.getByLabel("Value").fill("Discard me");
  await p.getByLabel("Inherit global rules").check();
  await p.getByLabel("Independent rules").check();
  assert.equal(await p.getByLabel("Value").inputValue(), "Retained");
  await p.getByLabel("Value").fill("Independent");
  await globalTab.click();
  assert.equal(await p.getByLabel("Value").inputValue(), "Retained");
  await btn("Save rule set").click();
  await dialog.waitFor({ state: "hidden" });
  const readExample = () =>
    JSON.parse(
      db
        .prepare("SELECT data FROM rule_sets WHERE data->>'name' = 'Example'")
        .get().data,
    );
  assert.equal(readExample().per_mailbox, true);
  assert.equal(
    readExample().overrides[originalBox.id].rules[0].conditions[0].value,
    "Independent",
  );
  await editExample.click();
  await boxTab.click();
  cancelClear = true;
  await perMailbox.click();
  cancelClear = false;
  assert.equal(await perMailbox.isChecked(), true);
  assert.equal(await p.getByLabel("Value").inputValue(), "Independent");
  await perMailbox.uncheck();
  assert.equal(await boxTab.count(), 0);
  assert.equal(await p.getByLabel("Value").inputValue(), "Retained");
  await btn("Save rule set").click();
  await dialog.waitFor({ state: "hidden" });
  assert.equal(readExample().per_mailbox, false);
  assert.deepEqual(readExample().overrides, {});
  db.exec("DELETE FROM messages WHERE id LIKE 'sample-%'");
  await nav("Mailboxes");
  await btn("Archive").click();
  await btn("Restore").waitFor();
  await count(1);
  await nav("Messages");
  await p.getByLabel("Preview rule set").selectOption({ label: "Example" });
  await p
    .locator("label", { hasText: /^Mailbox/ })
    .locator("select")
    .selectOption(originalBox.id);
  await btn("Retained message").click();
  await see("Retained local body");
  await see("Test · Matched");
  await dialog.getByRole("heading", { name: "Rule test Hide" }).waitFor();
  await see("MCP cannot read this mailbox while its status is “Archived”.");
  await see("Hidden");
  await btn("Close").click();
  await nav("Mailboxes");
  await btn("Restore").click();
  const reset = p.getByLabel("Remove this mailbox");
  assert.equal(await reset.isChecked(), false);
  await reset.check();
  await btn("Close").click();
  await addMailbox("");
  await btn("Pause").waitFor();
  const newBox = db
    .prepare("SELECT id, start_date, start_utc FROM mailboxes WHERE id <> ?")
    .get(originalBox.id);
  assert.equal(newBox.start_date, "");
  assert.equal(newBox.start_utc, 0);
  assert.equal(
    db.prepare("SELECT status FROM mailboxes WHERE id = ?").get(originalBox.id)
      .status,
    "archived",
  );
  await btn("Edit").click();
  assert.equal(await date.inputValue(), "");
  await btn("Close").click();
  for (let remaining = 2; remaining > 0; remaining--) {
    await btn("Delete").click();
    await p.waitForFunction(
      (count) =>
        [...document.querySelectorAll("button")].filter(
          (b) => b.textContent.trim() === "Delete",
        ).length === count,
      remaining - 1,
    );
  }
  await see("No mailboxes yet.");
  await btn("简体中文").click();
  await p.reload();
  await see("还没有邮箱。");
  await p.setViewportSize({ width: 375, height: 812 });
  await btn("菜单").click();
  await btn("退出登录").click();
  await see("管理员登录");
  assert.deepEqual(errors, []);
});
