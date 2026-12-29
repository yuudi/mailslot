<script lang="ts">
  import { onMount } from "svelte";
  import Plus from "@lucide/svelte/icons/plus";
  import {
    APIError,
    type RuleSet,
    app,
    request,
    run,
    load,
    mailboxName,
  } from "./api.svelte";
  import { t } from "./locale.svelte";
  import Modal from "./Modal.svelte";
  import RuleEditor from "./RuleEditor.svelte";
  import RuleTest from "./RuleTest.svelte";

  let ruleSets = $state<RuleSet[]>([]);
  let draft = $state<RuleSet>();
  let scope = $state("");
  const included = $derived(
    draft
      ? app.boxes.filter(
          (box) => draft?.all || draft?.mailboxes.includes(box.id),
        )
      : [],
  );
  let form = $state<HTMLFormElement>();

  async function update() {
    ruleSets = await request<RuleSet[]>("rule-sets");
  }
  onMount(() => {
    load(update);
  });

  function edit(ruleSet?: RuleSet) {
    draft = ruleSet
      ? $state.snapshot(ruleSet)
      : {
          id: "",
          name: "",
          all: false,
          mailboxes: [],
          per_mailbox: false,
          global: { rules: [], default: { kind: "deny", fields: [] } },
          overrides: {},
          token_count: 0,
          oauth_count: 0,
          version: 0,
        };
    scope = "";
  }

  async function save() {
    if (!draft) return;
    const ruleSet = $state.snapshot(draft);
    if (ruleSet.id) {
      const path = "rule-sets/" + ruleSet.id;
      try {
        await request(path, "PUT", ruleSet);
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
              "This rule set has active MCP OAuth authorizations. Changing its rules or mailboxes can expand their access. Save these changes?",
              "该规则集有生效中的 MCP OAuth 授权。修改规则或邮箱范围可能扩大授权范围。确定保存？",
            ),
          )
        )
          return;
        await request(path + "?confirm_oauth=true", "PUT", ruleSet);
      }
    } else await request("rule-sets", "POST", ruleSet);
    draft = undefined;
    await update();
  }

  function duplicate(ruleSet: RuleSet) {
    const name = prompt(
      t("New rule set name", "新规则集名称"),
      ruleSet.name + t(" copy", " 副本"),
    );
    if (name)
      run(async () => {
        await request("rule-sets/" + ruleSet.id + "/duplicate", "POST", {
          name,
        });
        await update();
      });
  }

  function remove(ruleSet: RuleSet) {
    const { id, name, token_count: tokens, oauth_count: grants } = ruleSet;
    if (
      confirm(
        t(
          `Delete “${name}” and revoke ${tokens} bearer tokens and ${grants} OAuth grants?`,
          `删除「${name}」并撤销 ${tokens} 个 Bearer 令牌和 ${grants} 个 OAuth 授权？`,
        ),
      )
    )
      run(async () => {
        await request("rule-sets/" + id + "?confirm=true", "DELETE");
        await update();
      });
  }

  $effect.pre(() => {
    if (scope && !included.some((box) => box.id === scope)) scope = "";
  });

  function confirmDisable(event: MouseEvent) {
    if (
      draft?.per_mailbox &&
      !confirm(
        t(
          "Turn off mailbox-specific settings and clear all independent rules?",
          "关闭分邮箱设置并清除所有独立规则？",
        ),
      )
    )
      event.preventDefault();
  }

  function setPerMailbox(enabled: boolean) {
    if (!draft) return;
    draft.per_mailbox = enabled;
    if (!enabled) {
      scope = "";
      draft.overrides = {};
    }
  }

  function confirmInheritance(event: MouseEvent) {
    if (
      draft?.overrides[scope] &&
      !confirm(
        t(
          "Discard this mailbox’s independent rules and inherit the global rules?",
          "放弃此邮箱的独立规则并恢复继承全局规则？",
        ),
      )
    )
      event.preventDefault();
  }

  function navigateTabs(event: KeyboardEvent) {
    const tab = event.currentTarget as HTMLButtonElement;
    const tabs = [
      ...tab.parentElement!.querySelectorAll<HTMLButtonElement>('[role="tab"]'),
    ];
    const index = tabs.indexOf(tab);
    let next: number;
    switch (event.key) {
      case "ArrowLeft":
        next = (index + tabs.length - 1) % tabs.length;
        break;
      case "ArrowRight":
        next = (index + 1) % tabs.length;
        break;
      case "Home":
        next = 0;
        break;
      case "End":
        next = tabs.length - 1;
        break;
      default:
        return;
    }
    event.preventDefault();
    tabs[next]?.click();
    tabs[next]?.focus();
  }
</script>

<section>
  <header>
    <h2>{t("Rule sets", "规则集")}</h2>
    <button class="primary" onclick={() => edit()}>
      <Plus />{t("Create rule set", "创建规则集")}
    </button>
  </header>
  <div class="scroll">
    <table>
      <thead>
        <tr>
          {#each [t("Rule set", "规则集"), t("Mailboxes", "邮箱"), t("Rules", "规则"), t("Tokens", "令牌"), t("OAuth grants", "OAuth 授权"), t("Actions", "操作")] as heading}
            <th>{heading}</th>
          {/each}
        </tr>
      </thead>
      <tbody>
        {#each ruleSets as ruleSet (ruleSet.id)}
          <tr>
            <td><strong>{ruleSet.name}</strong></td>
            <td>
              {ruleSet.all
                ? t("All & future", "全部及未来邮箱")
                : ruleSet.mailboxes.map(mailboxName).join(", ") || "—"}
            </td>
            <td>
              {ruleSet.global.rules.length +
                Object.values(ruleSet.overrides).reduce(
                  (count, group) => count + group.rules.length,
                  0,
                )}
            </td>
            <td>{ruleSet.token_count}</td>
            <td>{ruleSet.oauth_count}</td>
            <td>
              <div class="row">
                <button onclick={() => edit(ruleSet)}>
                  {t("Edit & test", "编辑与测试")}
                </button>
                <button onclick={() => duplicate(ruleSet)}>
                  {t("Duplicate", "复制")}
                </button>
                {#if ruleSet.id !== "default"}
                  <button class="danger" onclick={() => remove(ruleSet)}>
                    {t("Delete", "删除")}
                  </button>
                {/if}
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
    split
    title={draft.id
      ? t("Edit rule set", "编辑规则集")
      : t("Create rule set", "创建规则集")}
    close={() => (draft = undefined)}
  >
    <div class="rule-set-layout">
      <form
        bind:this={form}
        class="rule-set-form"
        onsubmit={(event) => event.preventDefault()}
      >
        <label>
          {t("Name", "名称")}
          <input required bind:value={draft.name} />
        </label>
        <fieldset class="mailbox-selection">
          <legend>{t("Mailboxes", "邮箱")}</legend>
          <label class="inline">
            <input type="checkbox" bind:checked={draft.all} />
            {t(
              "Include all current and future mailboxes",
              "包含全部及未来新增邮箱",
            )}
          </label>
          {#if !draft.all}
            <div class="mailbox-options">
              {#each app.boxes as box (box.id)}
                <label class="inline">
                  <input
                    type="checkbox"
                    value={box.id}
                    bind:group={draft.mailboxes}
                  />
                  {box.address}
                  {#if box.status === "archived"}
                    <span class="tag">{t("Archived", "已归档")}</span>
                  {/if}
                </label>
              {/each}
            </div>
          {/if}
        </fieldset>

        <div class="rule-settings">
          <label class="inline">
            <input
              type="checkbox"
              checked={draft.per_mailbox}
              onclick={confirmDisable}
              onchange={(event) => setPerMailbox(event.currentTarget.checked)}
            />
            {t("Customize rules by mailbox", "分邮箱设置")}
          </label>
          {#if draft.per_mailbox}
            <div
              class="scope-tabs"
              role="tablist"
              aria-label={t("Rule scope", "规则范围")}
            >
              {#each [{ id: "", address: t("Global", "全局"), status: "" }, ...included] as box (box.id)}
                <button
                  id={"rule-scope-tab-" + box.id}
                  type="button"
                  role="tab"
                  aria-controls="rule-scope-panel"
                  aria-selected={scope === box.id}
                  tabindex={scope === box.id ? 0 : -1}
                  onclick={() => (scope = box.id)}
                  onkeydown={navigateTabs}
                >
                  {box.address}{box.status === "archived"
                    ? t(" (Archived)", "（已归档）")
                    : ""}
                </button>
              {/each}
            </div>
            <div
              id="rule-scope-panel"
              role="tabpanel"
              aria-labelledby={"rule-scope-tab-" + scope}
              class="scope-panel"
            >
              {#if scope}
                <fieldset class="rule-source">
                  <legend>{t("Mailbox rules", "邮箱规则")}</legend>
                  <label class="inline">
                    <input
                      type="radio"
                      name="rule-source"
                      checked={!draft.overrides[scope]}
                      onclick={confirmInheritance}
                      onchange={() => {
                        if (draft) delete draft.overrides[scope];
                      }}
                    />
                    {t("Inherit global rules", "继承全局")}
                  </label>
                  <label class="inline">
                    <input
                      type="radio"
                      name="rule-source"
                      checked={!!draft.overrides[scope]}
                      onchange={() => {
                        if (draft)
                          draft.overrides[scope] = $state.snapshot(
                            draft.global,
                          );
                      }}
                    />
                    {t("Independent rules", "独立设置")}
                  </label>
                </fieldset>
                {#if draft.overrides[scope]}
                  <RuleEditor set={draft.overrides[scope]} />
                {:else}
                  <RuleEditor set={draft.global} readonly />
                {/if}
              {:else}
                <RuleEditor set={draft.global} />
              {/if}
            </div>
          {:else}
            <RuleEditor set={draft.global} />
          {/if}
        </div>
      </form>
      {#key scope}
        <div class="test-pane">
          <RuleTest ruleSet={draft} mailbox={scope} />
        </div>
      {/key}
      <footer>
        <button
          type="button"
          class="primary"
          disabled={app.busy}
          onclick={() => {
            if (form?.reportValidity()) run(save);
          }}
        >
          {t("Save rule set", "保存规则集")}
        </button>
      </footer>
    </div>
  </Modal>
{/if}

<style>
  .rule-set-layout,
  .rule-set-form,
  .rule-settings,
  .scope-panel {
    display: grid;
    align-content: start;
    gap: 16px;
    min-width: 0;
  }
  .mailbox-selection,
  .rule-source {
    margin: 0;
    gap: 12px;
  }
  .mailbox-options {
    display: grid;
    gap: 8px 16px;
    grid-template-columns: repeat(auto-fit, minmax(min(100%, 14rem), 1fr));
  }
  .mailbox-options:empty {
    display: none;
  }
  .scope-tabs {
    display: flex;
    align-items: stretch;
    gap: 5px;
    min-width: 0;
    overflow-x: auto;
    padding: 4px;
    border: 1px solid var(--line);
    border-radius: 9px;
    background: #f4f7f7;
  }
  .scope-tabs button {
    flex: none;
    max-width: none;
    min-height: 35px;
    background: transparent;
    border-color: transparent;
    box-shadow: none;
    white-space: nowrap;
  }
  .scope-tabs button:hover {
    background: #eaf3f2;
  }
  .scope-tabs button[aria-selected="true"] {
    color: var(--accent);
    border-color: var(--line);
    background: white;
    box-shadow: var(--shadow);
  }
  .scope-tabs button:focus-visible {
    outline-offset: -2px;
  }
  .rule-source {
    display: flex;
    flex-wrap: wrap;
    gap: 10px 18px;
  }
  input[type="radio"] {
    accent-color: var(--accent);
    block-size: 16px;
    inline-size: 16px;
    min-height: 0;
    flex: none;
    margin: 0;
    box-shadow: none;
  }
  .test-pane {
    min-width: 0;
    padding: 16px;
    border: 1px solid var(--line);
    border-radius: 12px;
    background: #f7fafa;
  }
  footer {
    margin: 0;
    padding-block: 14px;
    border-top: 1px solid var(--line);
    position: sticky;
    bottom: 0;
    background: white;
  }
  @media (min-width: 860px) {
    .rule-set-layout {
      height: 100%;
      grid-template-columns: minmax(0, 3fr) minmax(0, 2fr);
      grid-template-rows: minmax(0, 1fr) auto;
      align-content: stretch;
    }
    .rule-set-form,
    .test-pane {
      overflow: auto;
      overscroll-behavior: contain;
      scrollbar-gutter: stable;
    }
    .rule-set-form {
      padding: 4px 6px 4px 4px;
    }
    footer {
      grid-column: 1 / -1;
      padding-bottom: 0;
    }
  }
</style>
