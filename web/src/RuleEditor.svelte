<script lang="ts">
  import ChevronDown from "@lucide/svelte/icons/chevron-down";
  import ChevronUp from "@lucide/svelte/icons/chevron-up";
  import GripVertical from "@lucide/svelte/icons/grip-vertical";
  import X from "@lucide/svelte/icons/x";
  import {
    type Action,
    type RuleGroup,
    type Condition,
    decisionName,
  } from "./api.svelte";
  import { t } from "./locale.svelte";
  let { set, readonly = false }: { set: RuleGroup; readonly?: boolean } =
    $props();
  let dragging = -1;
  const fields = $derived<Record<string, string>>({
    from: t("From", "发件人"),
    to: t("To", "收件人"),
    cc: t("Cc", "抄送"),
    subject: t("Subject", "主题"),
    text: t("Body", "正文"),
    mailbox: t("Mailbox", "邮箱"),
    folder: t("Folder", "文件夹"),
    label: t("Label", "标签"),
    attachment: t("Attachment", "附件"),
  });
  const names = $derived<Record<string, string>>({
    exact: t("Equals", "等于"),
    domain: t("Domain", "域名"),
    contains: t("Contains", "包含"),
    regex: t("Regex (RE2)", "正则 (RE2)"),
    name: t("Name contains", "文件名包含"),
    type: t("MIME type", "文件类型"),
    exists: t("Exists", "是否存在"),
  });
  const address = ["exact", "domain", "contains", "regex"];
  const ops: Record<string, string[]> = {
    from: address,
    to: address,
    cc: address,
    subject: ["exact", "contains", "regex"],
    text: ["contains", "regex"],
    mailbox: ["exact"],
    folder: ["exact", "contains"],
    label: ["exact", "contains"],
    attachment: ["exists", "name", "type", "regex"],
  };
  const partial = $derived({
    ...fields,
    folders: t("Folders & labels", "文件夹与标签"),
    attachments: t("Attachment metadata", "附件元数据"),
  } as Record<string, string>);
  function condition(): Condition {
    return { field: "subject", op: "contains", value: "" };
  }
  function move(from: number, to: number) {
    if (from < 0 || from === to) return;
    set.rules.splice(to, 0, ...set.rules.splice(from, 1));
  }
  function change(c: Condition, op: string) {
    c.op = op;
    c.value = op === "exists" ? "true" : "";
  }
</script>

{#snippet action(a: Action)}
  <label class="inline">
    {t("Action", "动作")}
    <select bind:value={a.kind}>
      {#each ["deny", "partial", "allow"] as kind}<option value={kind}>
          {decisionName(kind)}
        </option>{/each}
    </select>
  </label>
  {#if a.kind === "partial"}
    <div class="row">
      <label class="inline">
        <input type="checkbox" checked disabled />ID + {t(
          "Received",
          "收取时间",
        )}
      </label>
      {#each ["from", "mailbox", "folders", "subject", "attachments"] as key}
        <label class="inline">
          <input
            type="checkbox"
            checked={a.fields?.includes(key) || false}
            onchange={(e) =>
              (a.fields = e.currentTarget.checked
                ? [...(a.fields || []), key]
                : (a.fields || []).filter((k) => k !== key))}
          />{partial[key]}
        </label>
      {/each}
    </div>
  {/if}
{/snippet}
{#snippet actionSummary(a: Action)}
  <span class={"tag " + a.kind}>{decisionName(a.kind)}</span>
  {#if a.kind === "partial"}
    <small>
      {[
        "ID",
        t("Received", "收取时间"),
        ...(a.fields || []).map((key) => partial[key]),
      ].join(" · ")}
    </small>
  {/if}
{/snippet}
{#if readonly}
  <div class="rule-summary">
    {#each set.rules as rule, i (rule)}
      <div class="summary-card">
        <div class="summary-title">
          <strong>{rule.name || `${t("Rule", "规则")} ${i + 1}`}</strong>
          {#if !rule.enabled}
            <span class="tag">{decisionName("disabled")}</span>
          {/if}
        </div>
        <small>
          {rule.mode === "and"
            ? t("Match all conditions", "匹配全部条件")
            : t("Match any condition", "匹配任一条件")}
        </small>
        <ul>
          {#each rule.conditions as c}
            <li>
              {fields[c.field]} · {names[c.op]} ·
              <strong>
                {c.op === "exists"
                  ? c.value === "true"
                    ? t("Yes", "是")
                    : t("No", "否")
                  : c.value}
              </strong>
            </li>
          {/each}
        </ul>
        {@render actionSummary(rule.action)}
      </div>
    {/each}
    <div class="summary-card">
      <div class="summary-title">
        <strong>{t("Default when no match", "未命中时默认动作")}</strong>
      </div>
      {@render actionSummary(set.default)}
    </div>
  </div>
{:else}
  <p>
    {t(
      "First match wins. Use body conditions for quoted messages. Drag to reorder.",
      "首条命中即停止。请用正文条件保护引用内容。拖动调整顺序。",
    )}
  </p>
  {#each set.rules as rule, i (rule)}
    <fieldset
      ondragover={(e) => e.preventDefault()}
      ondrop={(e) => {
        e.preventDefault();
        move(dragging, i);
        dragging = -1;
      }}
    >
      <legend>{t("Rule", "规则")} {i + 1}</legend>
      <div class="row">
        <button
          type="button"
          class="icon"
          aria-label={t("Drag", "拖动")}
          draggable="true"
          ondragstart={(e) => {
            dragging = i;
            e.dataTransfer?.setData("text/plain", String(i));
          }}
          ondragend={() => (dragging = -1)}
        >
          <GripVertical />
        </button>
        <input
          class="grow"
          aria-label={t("Rule name", "规则名")}
          required
          bind:value={rule.name}
          placeholder={t("Rule name", "规则名")}
        />
        <label class="inline">
          <input type="checkbox" bind:checked={rule.enabled} />{t(
            "Enabled",
            "启用",
          )}
        </label>
        <button
          type="button"
          class="icon"
          aria-label={t("Move up", "上移")}
          disabled={i === 0}
          onclick={() => move(i, i - 1)}
        >
          <ChevronUp />
        </button>
        <button
          type="button"
          class="icon"
          aria-label={t("Move down", "下移")}
          disabled={i === set.rules.length - 1}
          onclick={() => move(i, i + 1)}
        >
          <ChevronDown />
        </button>
        <button
          type="button"
          class="danger"
          onclick={() => set.rules.splice(i, 1)}
        >
          {t("Remove rule", "删除规则")}
        </button>
      </div>
      <label class="inline">
        {t("Match", "匹配")}<select bind:value={rule.mode}>
          <option value="and">{t("All (AND)", "全部 (AND)")}</option><option
            value="or"
          >
            {t("Any (OR)", "任一 (OR)")}
          </option>
        </select>
      </label>
      {#each rule.conditions as c, j}
        <div class="row">
          <select
            aria-label={t("Field", "字段")}
            value={c.field}
            onchange={(e) => {
              c.field = e.currentTarget.value;
              change(c, ops[c.field][0]);
            }}
          >
            {#each Object.entries(fields) as [key, label]}<option value={key}>
                {label}
              </option>{/each}
          </select>
          <select
            aria-label={t("Operator", "匹配方式")}
            value={c.op}
            onchange={(e) => change(c, e.currentTarget.value)}
          >
            {#each ops[c.field] as op}<option value={op}>
                {names[op]}
              </option>{/each}
          </select>
          {#if c.op === "exists"}
            <select aria-label={t("Exists", "是否存在")} bind:value={c.value}>
              <option value="true">{t("Yes", "是")}</option><option
                value="false"
              >
                {t("No", "否")}
              </option>
            </select>
          {:else}
            <input
              class="grow"
              required
              aria-label={t("Value", "值")}
              placeholder={c.field === "mailbox"
                ? t("Address or ID", "邮箱地址或 ID")
                : names[c.op]}
              bind:value={c.value}
            />
          {/if}
          <button
            type="button"
            class="icon"
            aria-label={t("Remove condition", "删除条件")}
            disabled={rule.conditions.length === 1}
            onclick={() => rule.conditions.splice(j, 1)}
          >
            <X />
          </button>
        </div>
      {/each}
      <button type="button" onclick={() => rule.conditions.push(condition())}>
        + {t("Condition", "条件")}
      </button>
      {@render action(rule.action)}
    </fieldset>
  {/each}
  <button
    type="button"
    onclick={() =>
      set.rules.push({
        name: "",
        mode: "and",
        enabled: true,
        conditions: [condition()],
        action: { kind: "deny", fields: [] },
      })}
  >
    + {t("Add rule", "添加规则")}
  </button>
  <fieldset>
    <legend>
      {t("Default when no match", "未命中时默认动作")}
    </legend>{@render action(set.default)}
  </fieldset>
{/if}

<style>
  p,
  fieldset {
    margin: 0;
  }
  .rule-summary {
    display: grid;
    gap: 10px;
  }
  .summary-card {
    border: 1px solid var(--line);
    border-radius: 10px;
    padding: 12px 14px;
    background: #f7fafa;
  }
  .summary-title {
    display: flex;
    gap: 8px;
    align-items: center;
    margin-bottom: 8px;
  }
  ul {
    padding-inline-start: 20px;
    margin-block: 8px;
  }
</style>
