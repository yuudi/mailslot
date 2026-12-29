<script lang="ts">
  import { onMount } from "svelte";
  import { app, mailboxName, request, run, type RuleSet } from "./api.svelte";
  import { date, t } from "./locale.svelte";

  type ConsentRequest = {
    client_name: string;
    client_id: string;
    redirect_uri: string;
    resource: string;
    scope: string;
    expires_at: number;
  };
  let { requestId }: { requestId: string } = $props();
  let consent = $state<ConsentRequest>();
  let ruleSets = $state<RuleSet[]>([]);
  let ruleSetId = $state("");
  let ruleSet = $derived(ruleSets.find((r) => r.id === ruleSetId));
  let loading = $state(true);
  let path = $derived("mcp-oauth/requests/" + encodeURIComponent(requestId));

  onMount(() => {
    const controller = new AbortController();
    if (!/^[A-Za-z0-9_-]{43}$/.test(requestId)) {
      loading = false;
      return;
    }
    Promise.all([
      request<ConsentRequest>(path, "GET", undefined, controller.signal),
      request<RuleSet[]>("rule-sets", "GET", undefined, controller.signal),
    ])
      .then(([details, options]) => {
        consent = details;
        ruleSets = options;
      })
      .catch(() => {})
      .finally(() => (loading = false));
    return () => controller.abort();
  });

  function decide(approve: boolean) {
    if (approve && !ruleSet) return;
    run(async () => {
      const { redirect_uri } = await request<{ redirect_uri: string }>(
        path,
        "POST",
        {
          approve,
          rule_set_id: ruleSet?.id ?? "",
          rule_set_version: ruleSet?.version ?? 0,
        },
      );
      location.replace(redirect_uri);
    });
  }
</script>

<h1>{t("Authorize MCP access", "授权 MCP 访问")}</h1>
{#if loading}
  <p>{t("Loading authorization request…", "正在加载授权请求…")}</p>
{:else if consent}
  <p>
    {t(
      "This client’s identity is unverified. Approve only if you recognize the client and its callback address.",
      "此客户端的身份未经验证。请仅在确认客户端和回调地址后批准。",
    )}
  </p>
  <dl>
    <dt>{t("Client", "客户端")}</dt>
    <dd>
      <strong>
        <bdi>{consent.client_name || consent.client_id}</bdi>
      </strong><small>{consent.client_id}</small>
    </dd>
    <dt>{t("Callback address", "回调地址")}</dt>
    <dd><code>{consent.redirect_uri}</code></dd>
    <dt>{t("MCP server", "MCP 服务器")}</dt>
    <dd><code>{consent.resource}</code></dd>
    <dt>{t("Access", "访问权限")}</dt>
    <dd>
      {t("Read-only mail access", "只读邮件访问")} ({consent.scope})
    </dd>
    <dt>{t("Request expires", "请求到期时间")}</dt>
    <dd>{date(consent.expires_at)}</dd>
  </dl>
  <form
    onsubmit={(e) => {
      e.preventDefault();
      decide(true);
    }}
  >
    <label>
      {t("Access rule set", "访问规则集")}
      <select required bind:value={ruleSetId} disabled={app.busy}>
        <option value="">{t("Choose a rule set", "选择规则集")}</option>
        {#each ruleSets as option}<option value={option.id}>
            {option.name}
          </option>{/each}
      </select>
    </label>
    {#if ruleSet}
      <p>
        {t("Mailboxes", "邮箱")} ·
        {ruleSet.all
          ? t("All current and future mailboxes", "全部当前及未来邮箱")
          : ruleSet.mailboxes?.map(mailboxName).join(", ") || t("None", "无")}
      </p>
      <p>
        {t(
          "The selected rule set controls which messages and fields the client can read.",
          "所选规则集决定客户端可读取的邮件及其字段。",
        )}
      </p>
    {/if}
    <footer class="row">
      <button type="button" disabled={app.busy} onclick={() => decide(false)}>
        {t("Deny", "拒绝")}
      </button>
      <button class="primary" disabled={app.busy || !ruleSet}>
        {t("Approve", "批准")}
      </button>
    </footer>
  </form>
{:else}
  <p role="alert">
    {t(
      "This authorization request is unavailable. Start again from your MCP client.",
      "此授权请求当前不可用。请在 MCP 客户端重新发起授权。",
    )}
  </p>
  <a href="#tokens">{t("Back to MCP access", "返回 MCP 接入")}</a>
{/if}

<style>
  dt {
    font-weight: 600;
  }
  dd {
    margin: 0 0 10px;
    overflow-wrap: anywhere;
  }
</style>
