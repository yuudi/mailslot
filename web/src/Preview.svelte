<script lang="ts">
  import { type Detail, decisionName } from "./api.svelte";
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
<h3>{t("Visible fields", "可见字段")}</h3>
<pre>{detail.visible
    ? JSON.stringify(detail.visible, null, 2)
    : t("Hidden", "完全隐藏")}</pre>
