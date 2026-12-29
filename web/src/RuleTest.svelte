<script lang="ts">
  import { tick } from "svelte";
  import Search from "@lucide/svelte/icons/search";
  import {
    APIError,
    type Detail,
    type MessageSummary,
    type RuleSet,
    mailboxName,
    request,
  } from "./api.svelte";
  import { date, t } from "./locale.svelte";
  import Pagination from "./Pagination.svelte";
  import Preview from "./Preview.svelte";

  let { ruleSet, mailbox }: { ruleSet: RuleSet; mailbox: string } = $props();

  const limit = 10;
  type Page = { items: MessageSummary[]; total: number };
  let panel: HTMLDivElement;
  let query = $state("");
  let filter = $state({ page: 1, query: "" });
  let result = $state<Page>();
  let loading = $state(true);
  let listFailed = $state(false);

  let selected = $state<MessageSummary>();
  let tested = $state<{ id: string; detail: Detail }>();
  let testing = $state(false);
  let testError = $state("");
  const draft = $derived(JSON.stringify(ruleSet));
  let lastSelected = "";

  async function revealPanel() {
    await tick();
    panel?.scrollIntoView({ block: "start" });
  }

  function showPage(page: number, query: string) {
    selected = undefined;
    filter = { page, query };
    revealPanel();
  }

  async function loadMessages(params: URLSearchParams, signal: AbortSignal) {
    try {
      const value = await request<Page>(
        "messages?" + params,
        "GET",
        undefined,
        signal,
      );
      if (!signal.aborted) result = value;
    } catch {
      if (!signal.aborted) {
        result = undefined;
        listFailed = true;
      }
    } finally {
      if (!signal.aborted) loading = false;
    }
  }

  $effect(() => {
    const controller = new AbortController();
    const params = new URLSearchParams({
      summary: "true",
      mailbox_id: mailbox,
      q: filter.query,
      page: String(filter.page),
      limit: String(limit),
    });
    loading = true;
    listFailed = false;
    void loadMessages(params, controller.signal);
    return () => controller.abort();
  });

  async function test(id: string, json: string, signal: AbortSignal) {
    try {
      const detail = await request<Detail>(
        "preview",
        "POST",
        { id, rule_set: JSON.parse(json) },
        signal,
      );
      if (!signal.aborted) tested = { id, detail };
    } catch (error) {
      if (!signal.aborted) {
        tested = undefined;
        testError =
          error instanceof APIError && error.message === "invalid_rule"
            ? "invalid_rule"
            : "request_failed";
      }
    } finally {
      if (!signal.aborted) testing = false;
    }
  }

  $effect(() => {
    const id = selected?.id;
    testError = "";
    if (!id) {
      testing = false;
      tested = undefined;
      lastSelected = "";
      return;
    }

    const json = draft;
    const controller = new AbortController();
    testing = true;
    const delay = lastSelected === id ? 300 : 0;
    lastSelected = id;
    const timer = setTimeout(
      () => void test(id, json, controller.signal),
      delay,
    );
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  });
</script>

<div class="rule-test" bind:this={panel}>
  <h3>{t("Test draft on local mail", "使用本地邮件测试草稿")}</h3>
  <form
    class="message-search"
    onsubmit={(event) => {
      event.preventDefault();
      showPage(1, query);
    }}
  >
    <input
      type="search"
      aria-label={t("Search local mail", "搜索本地邮件")}
      placeholder={t("Search local mail", "搜索本地邮件")}
      bind:value={query}
    />
    <button type="submit">
      <Search />{t("Find messages", "查找邮件")}
    </button>
  </form>

  {#if selected}
    <div class="preview" aria-busy={testing} aria-live="polite">
      <strong>{selected.subject || t("(No subject)", "（无主题）")}</strong>
      {#if testing}
        <p class="status" role="status">
          {t("Testing draft…", "正在测试草稿…")}
        </p>
      {:else if testError}
        <p class="error" role="alert">
          {testError === "invalid_rule"
            ? t(
                "Invalid rule. Check conditions and RE2 expressions.",
                "规则无效，请检查条件及 RE2 表达式。",
              )
            : t("Could not test this message.", "无法测试该邮件。")}
        </p>
      {:else if tested?.id === selected.id}
        <Preview detail={tested.detail} />
      {/if}
    </div>
  {/if}

  <div class="message-results" aria-busy={loading}>
    {#if listFailed}
      <p class="error" role="alert">
        {t("Could not load messages.", "无法加载邮件。")}
      </p>
    {:else if loading && !result}
      <p class="status" role="status">
        {t("Loading messages…", "正在加载邮件…")}
      </p>
    {:else if result?.items?.length}
      <ul class="message-list">
        {#each result.items as message (message.id)}
          <li>
            <button
              type="button"
              aria-pressed={selected?.id === message.id}
              disabled={loading}
              onclick={() => {
                selected = { ...message };
                revealPanel();
              }}
            >
              <strong>
                {message.subject || t("(No subject)", "（无主题）")}
              </strong>
              <small>{message.from || "—"}</small>
              <small>
                {#if !mailbox}
                  {mailboxName(message.mailbox_id)} ·
                {/if}
                {date(message.received_at)}
              </small>
            </button>
          </li>
        {/each}
      </ul>
    {:else if !loading}
      <p class="status">
        {filter.query
          ? t("No matching messages.", "无匹配邮件。")
          : t("No local messages.", "暂无本地邮件。")}
      </p>
    {/if}
  </div>
  <Pagination
    page={filter.page}
    pages={Math.ceil((result?.total ?? 0) / limit)}
    onpage={(page) => showPage(page, filter.query)}
    disabled={loading}
  />
</div>

<style>
  .rule-test {
    display: grid;
    gap: 12px;
    min-width: 0;
    scroll-margin-top: 16px;
  }
  h3 {
    margin: 0;
  }
  .message-search {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
  }
  .message-search input {
    flex: 1 1 9rem;
    width: auto;
  }
  .message-search button {
    flex: none;
  }
  .preview {
    background: white;
    border: 1px solid var(--line);
    border-radius: 9px;
    padding: 12px;
  }
  .preview :global(h3) {
    margin-top: 10px;
  }
  .preview :global(pre:last-child) {
    margin-bottom: 0;
  }
  .preview .error,
  .status {
    margin: 0;
  }
  .message-list {
    list-style: none;
    border: 1px solid var(--line);
    border-radius: 9px;
    background: white;
    margin: 0;
    padding: 0;
  }
  .message-list li + li {
    border-top: 1px solid var(--line);
  }
  .message-list button {
    display: grid;
    justify-content: stretch;
    width: 100%;
    gap: 3px;
    border: 0;
    box-shadow: none;
    background: transparent;
    border-radius: 0;
    padding: 10px 12px;
    text-align: left;
  }
  .message-list li:first-child button {
    border-radius: 8px 8px 0 0;
  }
  .message-list li:last-child button {
    border-radius: 0 0 8px 8px;
  }
  .message-list li:only-child button {
    border-radius: 8px;
  }
  .message-list button:hover {
    background: #f0f6f6;
  }
  .message-list button[aria-pressed="true"] {
    background: #e8f5f1;
    color: var(--accent);
    box-shadow: inset 3px 0 var(--accent);
  }
  .message-list button:focus-visible {
    outline-offset: -3px;
  }
  .message-list small {
    margin: 0;
    font-weight: 400;
  }
</style>
