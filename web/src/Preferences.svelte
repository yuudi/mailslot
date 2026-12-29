<script lang="ts">
  import { onMount } from "svelte";
  import { app, request, run, load } from "./api.svelte";
  import { t, locale } from "./locale.svelte";
  type Provider = {
    configured: boolean;
    client_id: string;
    client_secret?: string;
    callback: string;
    device?: boolean;
    default_client_id?: string;
  };
  type Settings = {
    max_attachment: number;
    max_cache: number;
    active_bytes: number;
    archived_bytes: number;
    google: Provider;
    microsoft: Provider;
  };
  const bytesPerMB = 1024 ** 2;
  let settings = $state<Settings>();
  let maxAttachmentMB = $state<number>();
  let maxCacheMB = $state<number>();
  const providers = ["google", "microsoft"] as const;
  async function update() {
    settings = await request<Settings>("settings");
    maxAttachmentMB = settings.max_attachment / bytesPerMB;
    maxCacheMB = settings.max_cache / bytesPerMB;
  }
  async function save() {
    if (!settings || maxAttachmentMB === undefined || maxCacheMB === undefined)
      return;
    await request("settings", "PUT", {
      ...settings,
      max_attachment: Math.round(maxAttachmentMB * bytesPerMB),
      max_cache: Math.round(maxCacheMB * bytesPerMB),
    });
    await update();
  }
  function megabytes(bytes: number) {
    return (
      (bytes / bytesPerMB).toLocaleString(locale.value, {
        maximumFractionDigits: 6,
      }) + " MB"
    );
  }
  onMount(() => {
    load(update);
  });
</script>

<section>
  <label class="inline">
    {t("Language", "界面语言")}<select bind:value={locale.value}>
      <option value="en">English</option><option value="zh-CN">简体中文</option>
    </select>
  </label>
</section>
{#if settings}
  <form
    onsubmit={(e) => {
      e.preventDefault();
      run(save, t("Settings saved", "设置已保存"));
    }}
  >
    <section>
      <h2>{t("OAuth applications", "OAuth 应用")}</h2>
      <p>
        {t(
          "Changing an app may require reauthorizing its mailboxes. Leave secrets blank to keep them.",
          "修改应用后可能需要重新授权关联邮箱。密钥留空则保留原值。",
        )}
      </p>
      {#each providers as key}
        {#each [settings[key]] as provider}
          <fieldset>
            <legend>
              {key === "google" ? "Google" : "Microsoft"} · {provider.configured
                ? t("Configured", "已配置")
                : t("Not configured", "未配置")}
            </legend>
            {#if key === "microsoft"}<label class="inline">
                <input type="checkbox" bind:checked={provider.device} />{t(
                  "Use device code authorization",
                  "采用设备码授权",
                )}
              </label>{/if}
            {#if key === "microsoft"}
              <p>
                {provider.device
                  ? t(
                      "For your own app, enable Allow public client flows in Microsoft Entra. Device authorization uses the Microsoft verification page.",
                      "使用自有应用时，请在 Microsoft Entra 中启用「允许公共客户端流」。设备码授权在 Microsoft 验证页面完成。",
                    )
                  : t(
                      "In Microsoft Entra, register the redirect URI under the Web platform and enter the client secret Value below.",
                      "请在 Microsoft Entra 的 Web 平台中登记回调地址，并在下方填写客户端密码的「值」。",
                    )}
                {t(
                  "For Outlook.com, the app must support personal Microsoft accounts.",
                  "Outlook.com 需要应用支持个人 Microsoft 帐户。",
                )}
              </p>
            {/if}
            {#if !provider.device}<small>
                {t("Redirect URI", "回调地址")}
              </small><code>{provider.callback}</code>{/if}
            <div class="grid">
              <label>Client ID<input
                  bind:value={provider.client_id}
                  placeholder={provider.device ? provider.default_client_id : undefined}
                />
                {#if provider.device && provider.default_client_id}
                  <small>{t(
                    "Leave Client ID blank to use the built-in Microsoft application.",
                    "Client ID 留空时使用内置 Microsoft 应用。",
                  )}</small>
                {/if}
              </label>
              {#if !provider.device}<label>
                  Client secret<input
                    type="password"
                    autocomplete="new-password"
                    bind:value={provider.client_secret}
                  />
                </label>{/if}
            </div>
          </fieldset>
        {/each}
      {/each}
    </section>
    <section>
      <h2>{t("Attachment storage", "附件存储")}</h2>
      <p>
        {t("Active", "活动缓存")} · {megabytes(settings.active_bytes)} &nbsp; {t(
          "Archived",
          "归档缓存",
        )} · {megabytes(settings.archived_bytes)}
      </p>
      <div class="grid">
        <label>
          {t("Max attachment (MB)", "单附件上限（MB）")}<input
            type="number"
            required
            min={1 / bytesPerMB}
            max="1024"
            step="any"
            bind:value={maxAttachmentMB}
          />
        </label>
        <label>
          {t("Active cache limit (MB)", "活动缓存上限（MB）")}<input
            type="number"
            required
            min="0"
            step="any"
            bind:value={maxCacheMB}
          />
        </label>
      </div>
      <footer>
        <button
          type="button"
          disabled={app.busy}
          onclick={() => {
            if (
              confirm(t("Clear active attachment cache?", "清理活动附件缓存？"))
            )
              run(async () => {
                await request("cache/clear", "POST");
                await update();
              });
          }}
        >
          {t("Clear active cache", "清理活动缓存")}
        </button>
        <button class="primary" disabled={app.busy}>
          {t("Save settings", "保存设置")}
        </button>
      </footer>
    </section>
  </form>
{/if}
