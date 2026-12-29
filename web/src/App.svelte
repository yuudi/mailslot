<script lang="ts">
  import { onMount } from "svelte";
  import LayoutDashboard from "@lucide/svelte/icons/layout-dashboard";
  import Mail from "@lucide/svelte/icons/mail";
  import Inbox from "@lucide/svelte/icons/inbox";
  import ShieldCheck from "@lucide/svelte/icons/shield-check";
  import KeyRound from "@lucide/svelte/icons/key-round";
  import Settings from "@lucide/svelte/icons/settings";
  import LogOut from "@lucide/svelte/icons/log-out";
  import Languages from "@lucide/svelte/icons/languages";
  import Menu from "@lucide/svelte/icons/menu";
  import X from "@lucide/svelte/icons/x";
  import ArrowRight from "@lucide/svelte/icons/arrow-right";
  import RefreshCw from "@lucide/svelte/icons/refresh-cw";
  import { app, request, run, refresh, type Session } from "./api.svelte";
  import { locale, t } from "./locale.svelte";
  import Dashboard from "./Dashboard.svelte";
  import Mailboxes from "./Mailboxes.svelte";
  import Messages from "./Messages.svelte";
  import RuleSets from "./RuleSets.svelte";
  import Tokens from "./Tokens.svelte";
  import MCPConsent from "./MCPConsent.svelte";
  import Preferences from "./Preferences.svelte";
  const pages = $derived([
    ["overview", t("Overview", "概览"), LayoutDashboard, Dashboard],
    ["mailboxes", t("Mailboxes", "邮箱"), Inbox, Mailboxes],
    ["messages", t("Messages", "邮件"), Mail, Messages],
    ["rule-sets", t("Rule sets", "规则集"), ShieldCheck, RuleSets],
    ["tokens", t("MCP access", "MCP 接入"), KeyRound, Tokens],
    ["settings", t("Settings", "系统设置"), Settings, Preferences],
  ] as const);
  let route = $state(location.hash.slice(1));
  let consent = $derived(route === "oauth" || route.startsWith("oauth?"));
  let requestId = $derived(
    new URLSearchParams(route.slice("oauth?".length)).get("request") || "",
  );
  let page = $derived(pages.find((p) => p[0] === route) || pages[0]);
  let Component = $derived(page[3]);
  let ready = $state(false);
  let username = $state("admin"),
    password = $state("");
  let expanded = $state(false),
    revision = $state(0);
  $effect(() => {
    document.documentElement.lang = locale.value;
    localStorage.setItem("language", locale.value);
  });
  onMount(() => {
    run(async () => {
      try {
        app.session = await request<Session>("session");
      } catch (e) {
        if (app.session) throw e;
      }
      if (app.session) await refresh();
    }).finally(() => (ready = true));
  });
  function login(e: SubmitEvent) {
    e.preventDefault();
    run(async () => {
      app.session = await request<Session>("login", "POST", {
        username,
        password,
      });
      password = "";
      await refresh();
    });
  }
  async function logout() {
    await request("logout", "POST");
    app.session = null;
    app.boxes = [];
    location.hash = "";
  }
</script>

<svelte:window
  onhashchange={() => {
    route = location.hash.slice(1);
    expanded = false;
    app.error = app.notice = "";
  }}
/>
<svelte:head>
  <title
    >{app.session
      ? consent
        ? t("Authorize MCP access", "授权 MCP 访问")
        : page[1]
      : t("Sign in", "登录")} · Mailslot</title
  >
</svelte:head>
{#snippet brand()}
  <div class="brand"><span><Mail strokeWidth={2.2} /></span>Mailslot</div>
{/snippet}
{#snippet language()}
  <button
    type="button"
    class="ghost"
    onclick={() => (locale.value = locale.value === "en" ? "zh-CN" : "en")}
  >
    <Languages />{t("简体中文", "English")}
  </button>
{/snippet}
{#snippet alert()}
  {#if app.error || app.notice}<div
      role="alert"
      class={app.error ? "error" : "notice"}
    >
      {app.error || app.notice}<button
        class="icon"
        aria-label={t("Dismiss", "关闭")}
        onclick={() => (app.error = app.notice = "")}
      >
        <X />
      </button>
    </div>{/if}
{/snippet}
{#if !ready}
  <main class="center">{@render brand()}</main>
{:else if !app.session}
  <main class="center">
    <form class="login" onsubmit={login}>
      <header>{@render brand()}{@render language()}</header>
      <h1>{t("Admin sign in", "管理员登录")}</h1>
      {#if consent}
        <p>
          {t(
            "Sign in to review the MCP access request.",
            "请登录以查看 MCP 访问请求。",
          )}
        </p>
      {/if}
      {@render alert()}
      <label>
        {t("Username", "用户名")}<input
          required
          autocomplete="username"
          bind:value={username}
        />
      </label>
      <label>
        {t("Password", "密码")}<input
          required
          type="password"
          autocomplete="current-password"
          bind:value={password}
        />
      </label>
      <button class="primary" disabled={app.busy}>
        {t("Sign in", "登录")}<ArrowRight />
      </button>
    </form>
  </main>
{:else if consent}
  <main class="center">
    <section class="login consent-card">
      <header>{@render brand()}{@render language()}</header>
      {@render alert()}
      {#key requestId}<MCPConsent {requestId} />{/key}
    </section>
  </main>
{:else}
  <aside class={{ expanded }}>
    <header>
      {@render brand()}<button
        class="icon mobile"
        aria-label={t("Menu", "菜单")}
        aria-expanded={expanded}
        onclick={() => (expanded = !expanded)}
      >
        {#if expanded}<X />{:else}<Menu />{/if}
      </button>
    </header>
    <nav>
      {#each pages as [key, label, Icon]}
        <a
          href={"#" + key}
          aria-current={page[0] === key ? "page" : undefined}
          onclick={() => (expanded = false)}
        >
          <Icon />{label}
        </a>
      {/each}
    </nav>
    <footer>
      {@render language()}<button
        class="ghost"
        disabled={app.busy}
        onclick={() => run(logout)}
      >
        <LogOut />{t("Sign out", "退出登录")}
      </button>
    </footer>
  </aside>
  <main class="workspace">
    <header>
      <h1>{page[1]}</h1>
      <button
        disabled={app.busy}
        onclick={() =>
          run(async () => {
            await refresh();
            revision++;
          })}
      >
        <RefreshCw class={app.busy ? "spin" : ""} />{t("Refresh", "刷新")}
      </button>
    </header>
    {@render alert()}
    {#key revision}
      <Component />
    {/key}
  </main>
{/if}

<style>
  .consent-card {
    width: min(100%, 620px);
  }
</style>
