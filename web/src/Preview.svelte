<script lang="ts">
  import { type Detail, decisionName, stateName } from "./api.svelte";
  import { t } from "./locale.svelte";
  let { detail }: { detail: Detail } = $props();
</script>

<h3>
  {t("Rule test", "规则测试")}
  <span class={"tag " + detail.decision}>{decisionName(detail.decision)}</span>
</h3>
{#if detail.message.parse_error}<p class="error">
    {t(
      "Message parsing failed. Uncertain matches are hidden.",
      "邮件解析失败，无法判定时隐藏。",
    )}
  </p>{/if}
<ol>
  {#each detail.trace || [] as item}<li>
      {item.name} · {decisionName(item.result)}
    </li>{/each}
</ol>
<h3>{t("Fields visible to MCP", "MCP 可见字段")}</h3>
{#if detail.blocked_by}
  <p>
    {detail.blocked_by === "out_of_scope"
      ? t("This message is outside the sync scope.", "这封邮件不在同步范围内。")
      : t(
          `MCP cannot read this mailbox while its status is “${stateName(detail.blocked_by)}”.`,
          `邮箱状态为“${stateName(detail.blocked_by)}”，MCP 暂时无法读取。`,
        )}
  </p>
{/if}
<pre>{detail.visible
    ? JSON.stringify(detail.visible, null, 2)
    : t("Hidden", "完全隐藏")}</pre>
