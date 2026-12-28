<script lang="ts">
  import { onMount } from "svelte";
  import Plus from "@lucide/svelte/icons/plus";
  import { type Role, app, request, run, load, stateName } from "./api.svelte";
  import { t, date } from "./locale.svelte";
  import Modal from "./Modal.svelte";
  type Token = {
    id: string;
    name: string;
    prefix: string;
    role_id: string;
    created_at: number;
    last_used: number;
    expires_at: number;
    status: string;
  };
  let roles = $state<Role[]>([]),
    tokens = $state<Token[]>([]);
  let creating = $state(false),
    name = $state(""),
    role = $state("default"),
    expiry = $state(""),
    secret = $state("");
  async function update() {
    tokens = (await request<Token[]>("tokens")) || [];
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
  function reassign(token: Token, select: HTMLSelectElement) {
    const role_id = select.value;
    select.value = token.role_id;
    if (
      confirm(
        t(
          "Changing roles invalidates existing cursors. Continue?",
          "改绑角色会使旧游标失效，确定继续？",
        ),
      )
    )
      run(async () => {
        await request("tokens/" + token.id, "PUT", { role_id });
        await update();
      });
  }
</script>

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
          {#each tokens as token}
            <tr>
              <td>{token.name}<small>{token.prefix}…</small></td>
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
                    onclick={() => {
                      if (
                        confirm(
                          t("Revoke token ", "撤销令牌 ") + token.name + "?",
                        )
                      )
                        run(async () => {
                          await request("tokens/" + token.id, "DELETE");
                          await update();
                        });
                    }}
                  >
                    {t("Revoke", "撤销")}
                  </button>{/if}
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {:else}<p class="empty">{t("No tokens created.", "尚未创建令牌。")}</p>{/if}
</section>
<section>
  <h2>{t("Client configuration", "客户端配置示例")}</h2>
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
