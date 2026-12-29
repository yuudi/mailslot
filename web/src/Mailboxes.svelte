<script lang="ts">
  import { onMount } from "svelte";
  import Plus from "@lucide/svelte/icons/plus";
  import {
    type Mailbox,
    app,
    request,
    run,
    APIError,
    oauthError,
    refresh,
    load,
  } from "./api.svelte";
  import { t, localDate } from "./locale.svelte";
  import Modal from "./Modal.svelte";
  import BoxTable from "./BoxTable.svelte";
  type Draft = Omit<
    Mailbox,
    "status" | "complete" | "last_error" | "last_success" | "message_count"
  > & { password: string };
  let draft = $state<Draft>();
  let restore = $state(false);
  let resetOverrides = $state(false);
  let original = $state("");
  let microsoftMailbox = $state<string>();
  let device = $state<{ url: string; code: string; attempt: string }>();
  let deviceSucceeded = $state(false);
  let deviceError = $state("");
  const usesOAuth = (box: Draft | Mailbox) =>
    ["gmail", "graph"].includes(box.provider);
  function edit(box?: Mailbox, restoring = false) {
    restore = restoring;
    resetOverrides = false;
    if (box) {
      const { message_count, ...fields } = box;
      draft = { ...fields, password: "" };
    } else {
      draft = {
        id: "",
        address: "",
        provider: "imap",
        host: "",
        port: 993,
        username: "",
        start_date: localDate(60),
        scope: "all",
        start_utc: 0,
        interval: 3600,
        cooldown: 60,
        password: "",
      };
    }
    original = box?.start_date ?? "";
  }
  async function authorize(box: Pick<Mailbox, "id" | "provider">) {
    if (box.provider === "graph") {
      const settings = await request<{
        microsoft: { device: boolean; configured: boolean };
      }>("settings");
      if (settings.microsoft.device && settings.microsoft.configured) {
        microsoftMailbox = box.id;
        return;
      }
    }
    await oauth(box.id);
  }
  async function oauth(id: string, personal = false) {
    const result = await request<{ url: string; code?: string; attempt_id?: string }>(
      "oauth/" + id + (personal ? "?account=personal" : ""),
      "POST",
    );
    microsoftMailbox = undefined;
    if (result.code && result.attempt_id) {
      deviceSucceeded = false;
      deviceError = "";
      device = { url: result.url, code: result.code, attempt: result.attempt_id };
    } else location.assign(result.url);
  }
  $effect(() => {
    const attempt = device?.attempt;
    if (!attempt) return;
    const controller = new AbortController();
    const retryMessage = "oauth_device_failed";
    let timer: ReturnType<typeof setTimeout>;
    async function check() {
      try {
        const result = await request<{ status: string; error?: string }>(
          "oauth/device/" + attempt,
          "GET",
          undefined,
          controller.signal,
        );
        if (controller.signal.aborted) return;
        if (result.status === "succeeded") {
          deviceSucceeded = true;
          void load(refresh);
        } else if (result.status === "failed") {
          deviceError = result.error || retryMessage;
        } else {
          timer = setTimeout(check, 2000);
        }
      } catch (err) {
        if (!controller.signal.aborted)
          deviceError = err instanceof APIError ? err.message : retryMessage;
      }
    }
    void check();
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  });
  function payload(box: Draft) {
    const start = box.start_date || "";
    return {
      ...box,
      host: box.provider === "gmail_imap" ? "imap.gmail.com" : box.host,
      username: box.username || box.address,
      start_date: start,
      start_utc: !start
        ? 0
        : start === original
          ? box.start_utc
          : Math.floor(new Date(start + "T00:00:00").valueOf() / 1000),
    };
  }
  async function save() {
    if (!draft) return;
    const box = payload(draft);
    let id = box.id;
    if (restore)
      await request("mailboxes/" + id + "/restore", "POST", {
        password: box.password,
        ...(resetOverrides ? { reset_overrides: true } : {}),
      });
    else if (id) {
      try {
        await request("mailboxes/" + id, "PUT", box);
      } catch (e) {
        if (!(
          e instanceof APIError &&
          e.status === 409 &&
          typeof e.data.count === "number"
        ))
          throw e;
        if (
          !confirm(
            t(
              "Remove " +
                e.data.count +
                " local messages outside the new scope?",
              "确认清理新范围外的 " + e.data.count + " 封本地邮件？",
            ),
          )
        )
          return;
        await request("mailboxes/" + id, "PUT", { ...box, confirm: true });
      }
    } else id = (await request<Mailbox>("mailboxes", "POST", box)).id;
    draft = undefined;
    await refresh();
    if (usesOAuth(box) && (!box.id || restore))
      await authorize({ id, provider: box.provider });
  }
  function action(box: Mailbox, name: string) {
    if (
      name === "archive" &&
      !confirm(
        t(
          "Archive " +
            box.address +
            "? This removes credentials and MCP access.",
          "归档 " + box.address + "？凭证和 MCP 访问权限将被移除。",
        ),
      )
    )
      return;
    if (
      name === "delete" &&
      !confirm(
        t(
          "Permanently delete all local messages, rules and credentials for " +
            box.address +
            "?",
          "永久删除 " + box.address + " 的所有本地邮件、关联规则及凭证？",
        ),
      )
    )
      return;
    run(async () => {
      const path = "mailboxes/" + box.id;
      if (name === "delete") await request(path + "?confirm=true", "DELETE");
      else await request(path + "/" + name, "POST");
      await refresh();
    });
  }
  onMount(() => {
    const timer = setInterval(() => {
      if (!document.hidden && !app.busy) load(refresh);
    }, 10000);
    return () => clearInterval(timer);
  });
</script>

<section>
  <header>
    <h2>{t("Accounts", "邮箱账户")}</h2>
    <button class="primary" onclick={() => edit()}>
      <Plus />{t("Add mailbox", "添加邮箱")}
    </button>
  </header>
  <BoxTable>
    {#snippet actions(box)}
      {#if box.status === "archived"}
        <button onclick={() => edit(box, true)}>{t("Restore", "恢复")}</button>
      {:else}
        {#if ["active", "paused"].includes(box.status)}
          <button onclick={() => action(box, "sync")}>
            {t("Sync", "同步")}
          </button>
          <button
            onclick={() =>
              action(box, box.status === "paused" ? "resume" : "pause")}
          >
            {box.status === "paused"
              ? t("Resume", "恢复同步")
              : t("Pause", "暂停")}
          </button>
        {/if}
        {#if usesOAuth(box)}<button onclick={() => run(() => authorize(box))}>
            {t("Authorize", "授权")}
          </button>{/if}
        <button onclick={() => edit(box)}>{t("Edit", "编辑")}</button>
        <button onclick={() => action(box, "archive")}>
          {t("Archive", "归档")}
        </button>
      {/if}
      <button class="danger" onclick={() => action(box, "delete")}>
        {t("Delete", "删除")}
      </button>
    {/snippet}
  </BoxTable>
</section>
{#if microsoftMailbox}
  <Modal
    title={t("Choose your Microsoft account type", "选择 Microsoft 帐户类型")}
    close={() => (microsoftMailbox = undefined)}
  >
    <footer>
      <button
        disabled={app.busy}
        onclick={() => run(() => oauth(microsoftMailbox!, true))}
      >{t("Personal Microsoft account", "个人 Microsoft 帐户")}</button>
      <button disabled={app.busy} onclick={() => run(() => oauth(microsoftMailbox!))}>
        {t("Work or school account", "工作或学校帐户")}
      </button>
    </footer>
  </Modal>
{/if}
{#if device}
  <Modal
    title={deviceSucceeded
      ? t("Device authorization successful", "设备授权成功")
      : t("Device authorization", "设备授权")}
    close={() => (device = undefined)}
  >
    {#if deviceSucceeded}
      <p role="status">
        {t("Mailslot saved the mailbox authorization.", "Mailslot 已保存该邮箱的授权。")}
      </p>
      <footer>
        <button class="primary" onclick={() => (device = undefined)}>{t("Done", "完成")}</button>
      </footer>
    {:else if deviceError}
      <p class="error" role="alert">
        {oauthError(deviceError) || oauthError("oauth_device_failed")}
      </p>
    {:else}
      <p>
        {t(
          "Enter this code at the Microsoft verification page.",
          "在 Microsoft 验证页面输入此代码。",
        )}
      </p>
      <pre>{device.code}</pre>
      <a href={device.url} target="_blank" rel="noreferrer">{device.url}</a>
      <p>
        {t(
          "After signing in, return here to see the authorization result. If your organization blocks device codes, switch to Web OAuth in Settings.",
          "登录后请返回此处查看授权结果。若组织禁用设备码，请在设置中改用 Web OAuth。",
        )}
      </p>
    {/if}
  </Modal>
{/if}
{#if draft}
  <Modal
    title={restore
      ? t("Restore mailbox", "恢复邮箱")
      : draft.id
        ? t("Edit mailbox", "编辑邮箱")
        : t("Add mailbox", "添加邮箱")}
    close={() => (draft = undefined)}
  >
    <form
      onsubmit={(e) => {
        e.preventDefault();
        run(save);
      }}
    >
      <label>
        {t("Provider", "服务商")}
        <select
          bind:value={draft.provider}
          disabled={!!draft.id}
          onchange={() => {
            if (draft) {
              draft.password = draft.host = draft.username = "";
              draft.port = 993;
            }
          }}
        >
          <option value="imap">{t("Custom IMAP", "自定义 IMAP")}</option>
          <option value="gmail_imap">
            Gmail · {t("App password", "应用专用密码")}
          </option>
          <option value="gmail">Gmail · OAuth</option><option value="graph">
            Outlook · Microsoft Graph
          </option>
        </select>
      </label>
      <label>
        {t("Email address", "邮箱地址")}<input
          type="email"
          required
          disabled={!!draft.id}
          bind:value={draft.address}
        />
      </label>
      {#if draft.provider === "imap"}
        <div class="grid">
          <label>
            {t("IMAP host (TLS)", "IMAP 主机 (TLS)")}<input
              required
              bind:value={draft.host}
              disabled={!!draft.id}
            />
          </label>
          <label>
            {t("Port", "端口")}<input
              type="number"
              required
              min="1"
              max="65535"
              bind:value={draft.port}
              disabled={!!draft.id}
            />
          </label>
        </div>
        <label>
          {t("Username", "用户名")}<input
            placeholder={draft.address}
            bind:value={draft.username}
            disabled={!!draft.id}
          />
        </label>
      {/if}
      {#if !usesOAuth(draft)}
        {#if draft.provider === "gmail_imap"}<a
            target="_blank"
            rel="noreferrer"
            href={"https://support.google.com/accounts/answer/185833?hl=" +
              t("en", "zh-Hans")}
          >
            {t(
              "Create an app password with 2-Step Verification. Never enter your Google password.",
              "开启两步验证并创建应用专用密码，切勿输入 Google 主密码。",
            )}
          </a>{/if}
        <label>
          {draft.provider === "gmail_imap"
            ? t("App password", "应用专用密码")
            : t("IMAP password", "IMAP 密码")}
          <input
            type="password"
            autocomplete="new-password"
            required={!draft.id || restore}
            placeholder={draft.id && !restore
              ? t("Leave blank to keep", "留空保持不变")
              : ""}
            bind:value={draft.password}
          />
        </label>
      {:else}
        <p>
          {draft.provider === "graph"
            ? t("Manage the Microsoft OAuth application in", "可在以下页面管理 Microsoft OAuth 应用")
            : t("Configure your OAuth application first in", "请先配置 OAuth 应用，前往")}
          <a href="#settings">{t("Settings", "设置")}</a>。
        </p>
      {/if}
      {#if restore}
        <label class="inline">
          <input type="checkbox" bind:checked={resetOverrides} />
          {t(
            "Remove this mailbox’s independent rules for all rule sets and inherit their global rules. This may expand existing MCP OAuth access.",
            "清除此邮箱在全部规则集中的独立规则，改用各规则集的全局规则。这可能扩大现有 MCP OAuth 授权的访问范围。",
          )}
        </label>
      {:else}
        <div class="grid">
          <label>
            {t("Start date (blank for all)", "开始日期（留空不限）")}<input
              type="date"
              bind:value={draft.start_date}
            />
          </label>
          <label>
            {t("Scope", "范围")}<select bind:value={draft.scope}>
              <option value="all">{t("All mail", "全部邮件")}</option><option
                value="inbox"
              >
                {t("Inbox only", "仅收件箱")}
              </option>
            </select>
          </label>
          <label>
            {t("Sync interval (s)", "同步间隔（秒）")}<input
              required
              type="number"
              min="1"
              bind:value={draft.interval}
            />
          </label>
          <label>
            {t("MCP cooldown (s)", "MCP 冷却（秒）")}<input
              required
              type="number"
              min="0"
              bind:value={draft.cooldown}
            />
          </label>
        </div>
        <small>
          {t(
            "Uses local midnight. All mail excludes spam, trash and drafts. Narrowing scope removes local copies.",
            "按本地午夜计算。全部邮件排除垃圾邮件、已删除和草稿。缩小范围会清理本地副本。",
          )}
        </small>
      {/if}
      <footer>
        {#if !usesOAuth(draft)}
          <button
            type="button"
            disabled={!draft.password || app.busy}
            onclick={() =>
              run(
                () => request("test", "POST", payload(draft!)),
                t("Connection successful", "连接成功"),
              )}
          >
            {t("Test connection", "测试连接")}
          </button>
        {/if}
        <button class="primary" disabled={app.busy}>
          {restore ? t("Restore", "恢复") : t("Save", "保存")}
        </button>
      </footer>
      {#if app.notice}<div class="notice">{app.notice}</div>{/if}
    </form>
  </Modal>
{/if}
