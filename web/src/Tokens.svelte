<script lang="ts">
  import { onMount } from "svelte";
  import Plus from "@lucide/svelte/icons/plus";
  import { type Role, app, request, run, load, stateName } from "./api.svelte";
  import { t, date } from "./locale.svelte";
  import Modal from "./Modal.svelte";
  type Credential = {
    id: string;
    role_id: string;
    created_at: number;
    last_used: number;
    expires_at: number;
    status: string;
  };
  type Token = Credential & { name: string; prefix: string };
  type Grant = Credential & {
    client_name: string;
    client_id: string;
    redirect_uri: string;
  };
  let grants = $state<Grant[]>([]);
  let roles = $state<Role[]>([]),
    tokens = $state<Token[]>([]);
  let creating = $state(false),
    name = $state(""),
    role = $state("default"),
    expiry = $state(""),
    secret = $state("");
  async function update() {
    [tokens, grants] = await Promise.all([
      request<Token[]>("tokens"),
      request<Grant[]>("mcp-oauth/grants"),
    ]);
  }
  onMount(() => {
    load(async () => {
      roles = await request<Role[]>("roles");
      await update();
    });
  });
  async function create() {
    secret = (
      await request<{ token: string }>("tokens", "POST", {
        name,
        role_id: role,
        expires_at: expiry ? Math.floor(new Date(expiry).valueOf() / 1000) : 0,
      })
    ).token;
    creating = false;
    await update();
  }
  function endpoint(item: Token | Grant) {
    return ("client_id" in item ? "mcp-oauth/grants/" : "tokens/") + item.id;
  }
  function reassign(item: Token | Grant, select: HTMLSelectElement) {
    const next = roles.find((r) => r.id === select.value);
    select.value = item.role_id;
    if (!next || next.id === item.role_id) return;
    const oauth = "client_id" in item;
    const message = oauth
      ? t(
          `Grant this client access as “${next.name}”? This may expose more mail and will invalidate existing cursors.`,
          `确认授权此客户端使用「${next.name}」角色？这可能让它读取更多邮件，并会使现有游标失效。`,
        )
      : t(
          "Changing roles invalidates existing cursors. Continue?",
          "改绑角色会使旧游标失效，确定继续？",
        );
    if (confirm(message))
      run(async () => {
        await request(endpoint(item), "PUT", {
          role_id: next.id,
          ...(oauth ? { role_version: next.version, confirm: true } : {}),
        });
        await update();
      });
  }
  function revoke(item: Token | Grant) {
    const message =
      "client_id" in item
        ? t(
            "Revoke this client’s access and refresh tokens?",
            "撤销此客户端的访问令牌和刷新令牌？",
          )
        : t("Revoke token ", "撤销令牌 ") + item.name + "?";
    if (confirm(message))
      run(async () => {
        await request(endpoint(item), "DELETE");
        await update();
      });
  }
</script>

{#snippet credentials(items: (Token | Grant)[])}
  <div class="scroll">
    <table>
      <thead>
        <tr>
          {#each [t("Name", "名称"), t("Role", "角色"), t("Status", "状态"), t("Created", "创建时间"), t("Last used", "最近使用"), t("Expires", "到期时间"), ""] as heading}<th>
              {heading}
            </th>{/each}
        </tr>
      </thead>
      <tbody>
        {#each items as token}
          <tr>
            <td>
              {#if "client_id" in token}
                <bdi>{token.client_name || token.client_id}</bdi>
                <small>{token.client_id}</small>
                <small class="callback">{token.redirect_uri}</small>
              {:else}
                {token.name}<small>{token.prefix}…</small>
              {/if}
            </td>
            <td>
              <select
                aria-label={t("Role", "角色")}
                value={token.role_id}
                disabled={app.busy || token.status !== "active"}
                onchange={(e) => reassign(token, e.currentTarget)}
              >
                {#each roles as r}<option value={r.id}>
                    {r.name}
                  </option>{/each}
              </select>
            </td>
            <td>
              <span class={"tag " + token.status}>
                {stateName(token.status)}
              </span>
            </td><td>{date(token.created_at)}</td><td>
              {date(token.last_used)}
            </td><td>{date(token.expires_at)}</td>
            <td>
              {#if token.status !== "revoked"}<button
                  disabled={app.busy}
                  class="danger"
                  onclick={() => revoke(token)}
                >
                  {t("Revoke", "撤销")}
                </button>{/if}
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
  </div>
{/snippet}

<section>
  <h2>{t("OAuth grants", "OAuth 授权")}</h2>
  <p>
    {t(
      "For clients with OAuth dynamic registration, connect over Streamable HTTP and choose a role in the browser. Remote connections require HTTPS.",
      "支持 OAuth 动态注册的客户端可通过 Streamable HTTP 连接，在浏览器中选择角色。远程连接需要 HTTPS。",
    )}
  </p>
  <code>{app.session?.base_url}/mcp</code>
  {#if grants.length}
    {@render credentials(grants)}
  {:else}
    <p class="empty">{t("No OAuth grants yet.", "暂无 OAuth 授权。")}</p>
  {/if}
</section>
<section>
  <header>
    <h2>{t("Bearer tokens", "Bearer 令牌")}</h2>
    <button
      class="primary"
      onclick={() => {
        creating = true;
        name = expiry = "";
        role = "default";
      }}
    >
      <Plus />{t("Create token", "创建令牌")}
    </button>
  </header>
  {#if tokens.length}
    {@render credentials(tokens)}
  {:else}<p class="empty">{t("No tokens created.", "尚未创建令牌。")}</p>{/if}
</section>
<section>
  <h2>{t("Bearer token configuration", "Bearer 令牌配置示例")}</h2>
  <pre>{JSON.stringify(
      {
        mcpServers: {
          mailslot: {
            type: "http",
            url: app.session?.base_url + "/mcp",
            headers: { Authorization: "Bearer <token>" },
          },
        },
      },
      null,
      2,
    )}</pre>
</section>
{#if creating}
  <Modal title={t("Create token", "创建令牌")} close={() => (creating = false)}>
    <form
      onsubmit={(e) => {
        e.preventDefault();
        run(create);
      }}
    >
      <label>{t("Name", "名称")}<input required bind:value={name} /></label>
      <label>
        {t("Role", "角色")}<select bind:value={role}>
          {#each roles as r}<option value={r.id}>{r.name}</option>{/each}
        </select>
      </label>
      <label>
        {t("Expiry (optional)", "到期时间（可选）")}<input
          type="datetime-local"
          bind:value={expiry}
        />
      </label>
      <button class="primary" disabled={app.busy}>{t("Create", "创建")}</button>
    </form>
  </Modal>
{:else if secret}
  <Modal
    title={t("Save your token now", "请立即保存令牌")}
    close={() => (secret = "")}
  >
    <p>{t("This token is shown only once.", "完整令牌仅展示一次。")}</p>
    <pre>{secret}</pre>
  </Modal>
{/if}

<style>
  .callback {
    max-width: 22rem;
    white-space: normal;
    overflow-wrap: anywhere;
  }
</style>
