<script lang="ts">
  import { onMount } from "svelte";
  import Plus from "@lucide/svelte/icons/plus";
  import {
    APIError,
    type Role,
    type Detail,
    type Message,
    type Result,
    app,
    request,
    run,
    load,
    mailboxName,
  } from "./api.svelte";
  import { t, date } from "./locale.svelte";
  import Modal from "./Modal.svelte";
  import RuleEditor from "./RuleEditor.svelte";
  import Preview from "./Preview.svelte";
  let roles = $state<Role[]>([]),
    draft = $state<Role>(),
    scope = $state("");
  let query = $state(""),
    messages = $state<Message[]>([]),
    preview = $state<Detail>();
  async function update() {
    roles = await request<Role[]>("roles");
  }
  onMount(() => {
    load(update);
  });
  function edit(role?: Role) {
    draft = role
      ? $state.snapshot(role)
      : {
          id: "",
          name: "",
          description: "",
          all: false,
          mailboxes: [],
          global: { rules: [], default: { kind: "deny", fields: [] } },
          overrides: {},
          token_count: 0,
          oauth_count: 0,
          version: 0,
        };
    scope = query = "";
    messages = [];
    preview = undefined;
  }
  async function save() {
    if (!draft) return;
    const role = $state.snapshot(draft);
    if (role.id) {
      const path = "roles/" + role.id;
      try {
        await request(path, "PUT", role);
      } catch (error) {
        if (
          !(error instanceof APIError) ||
          error.status !== 409 ||
          error.message !== "oauth_confirmation_required"
        )
          throw error;
        if (
          !confirm(
            t(
              "This role has active MCP OAuth authorizations. Changing its rules or mailboxes can expand their access. Save these changes?",
              "该角色有生效中的 MCP OAuth 授权。修改规则或邮箱范围可能扩大授权范围。确定保存？",
            ),
          )
        )
          return;
        await request(path + "?confirm_oauth=true", "PUT", role);
      }
    } else await request("roles", "POST", role);
    draft = undefined;
    await update();
  }
  function duplicate(r: Role) {
    const name = prompt(
      t("New role name", "新角色名称"),
      r.name + t(" copy", " 副本"),
    );
    if (name)
      run(async () => {
        await request("roles/" + r.id + "/duplicate", "POST", { name });
        await update();
      });
  }
  function remove(r: Role) {
    if (
      confirm(
        t(
          "Delete " +
            r.name +
            " and revoke " +
            r.token_count +
            " bearer tokens and " +
            r.oauth_count +
            " OAuth grants?",
          "删除 " +
            r.name +
            " 并撤销 " +
            r.token_count +
            " 个 Bearer 令牌和 " +
            r.oauth_count +
            " 个 OAuth 授权？",
        ),
      )
    )
      run(async () => {
        await request("roles/" + r.id + "?confirm=true", "DELETE");
        await update();
      });
  }
  async function search() {
    messages =
      (
        await request<Result>(
          "messages?role_id=default&page=1&limit=20&q=" +
            encodeURIComponent(query),
        )
      ).items || [];
  }
</script>

<section>
  <header>
    <h2>{t("Access roles", "访问角色")}</h2>
    <button class="primary" onclick={() => edit()}>
      <Plus />{t("Create role", "创建角色")}
    </button>
  </header>
  <div class="scroll">
    <table>
      <thead>
        <tr>
          {#each [t("Role", "角色"), t("Mailboxes", "邮箱"), t("Rules", "规则"), t("Tokens", "令牌"), t("OAuth grants", "OAuth 授权"), t("Actions", "操作")] as h}<th>
              {h}
            </th>{/each}
        </tr>
      </thead>
      <tbody>
        {#each roles as r}
          <tr>
            <td><strong>{r.name}</strong><small>{r.description}</small></td>
            <td>
              {r.all
                ? t("All & future", "全部及未来邮箱")
                : r.mailboxes?.map(mailboxName).join(", ") || "—"}
            </td>
            <td>
              {r.global.rules.length +
                Object.values(r.overrides || {}).reduce(
                  (n, s) => n + s.rules.length,
                  0,
                )}
            </td>
            <td>{r.token_count}</td>
            <td>{r.oauth_count}</td>
            <td>
              <div class="row">
                <button onclick={() => edit(r)}>
                  {t("Edit & test", "编辑与测试")}
                </button><button onclick={() => duplicate(r)}>
                  {t("Duplicate", "复制")}
                </button>
                {#if r.id !== "default"}<button
                    class="danger"
                    onclick={() => remove(r)}
                  >
                    {t("Delete", "删除")}
                  </button>{/if}
              </div>
            </td>
          </tr>
        {/each}
      </tbody>
    </table>
  </div>
</section>
{#if draft}
  <Modal
    wide
    title={draft.id ? t("Edit role", "编辑角色") : t("Create role", "创建角色")}
    close={() => (draft = undefined)}
  >
    <form
      onsubmit={(e) => {
        e.preventDefault();
        run(save);
      }}
      oninput={() => (preview = undefined)}
    >
      <div class="grid">
        <label>
          {t("Name", "名称")}<input required bind:value={draft.name} />
        </label>
        <label>
          {t("Description", "说明")}<input bind:value={draft.description} />
        </label>
      </div>
      <label class="inline">
        <input type="checkbox" bind:checked={draft.all} />{t(
          "Include all current and future mailboxes",
          "包含全部及未来新增邮箱",
        )}
      </label>
      {#if !draft.all}
        <div class="row">
          {#each app.boxes as box}<label class="inline">
              <input
                type="checkbox"
                value={box.id}
                bind:group={draft.mailboxes}
              />{box.address}
            </label>{/each}
        </div>
      {/if}
      <label>
        {t("Rule set", "规则集")}
        <select bind:value={scope}>
          <option value="">{t("Global", "角色全局")}</option>
          {#each app.boxes as box}<option value={box.id}>
              {box.address} · {draft.overrides[box.id]
                ? t("Independent", "独立")
                : t("Inherited", "继承")}
            </option>{/each}
        </select>
      </label>
      {#if !scope}
        <RuleEditor set={draft.global} />
      {:else if draft.overrides[scope]}
        <button
          type="button"
          onclick={() => {
            if (
              draft &&
              confirm(t("Discard independent rules?", "放弃独立规则？"))
            )
              delete draft.overrides[scope];
          }}
        >
          {t("Revert to inherited", "恢复继承")}
        </button>
        <RuleEditor set={draft.overrides[scope]} />
      {:else}
        <div class="row">
          <button
            type="button"
            onclick={() => {
              if (draft) draft.overrides[scope] = $state.snapshot(draft.global);
            }}
          >
            {t("Copy global rules", "复制全局规则")}
          </button>
          <button
            type="button"
            onclick={() => {
              if (draft)
                draft.overrides[scope] = {
                  rules: [],
                  default: { kind: "deny", fields: [] },
                };
            }}
          >
            {t("Start independent rules", "新建独立规则")}
          </button>
        </div>
      {/if}
      <fieldset>
        <legend>{t("Test draft on local mail", "使用本地邮件测试草稿")}</legend>
        <div class="row">
          <input
            class="grow"
            aria-label={t("Search", "搜索")}
            bind:value={query}
          /><button type="button" onclick={() => run(search)}>
            {t("Find messages", "查找邮件")}
          </button>
        </div>
        {#if messages.length}
          <select
            aria-label={t("Test message", "测试邮件")}
            onchange={(e) => {
              const id = e.currentTarget.value;
              if (id)
                run(async () => {
                  preview = await request<Detail>("preview", "POST", {
                    id,
                    role: draft,
                  });
                });
              e.currentTarget.value = "";
            }}
          >
            <option value="">{t("Choose a message", "选择邮件")}</option>
            {#each messages as m}<option value={m.id}>
                {date(m.received_at)} · {m.from} · {m.subject}
              </option>{/each}
          </select>
        {/if}
        {#if preview}<Preview detail={preview} />{/if}
      </fieldset>
      <footer>
        <button class="primary" disabled={app.busy}>
          {t("Save role", "保存角色")}
        </button>
      </footer>
    </form>
  </Modal>
{/if}
