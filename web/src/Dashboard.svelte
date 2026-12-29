<script lang="ts">
  import { onMount } from "svelte";
  import Inbox from "@lucide/svelte/icons/inbox";
  import Mail from "@lucide/svelte/icons/mail";
  import Eye from "@lucide/svelte/icons/eye";
  import HardDrive from "@lucide/svelte/icons/hard-drive";
  import {
    type RuleSet,
    type Result,
    app,
    load,
    request,
    refresh,
  } from "./api.svelte";
  import { t, bytes } from "./locale.svelte";
  import BoxTable from "./BoxTable.svelte";
  let ruleSets = $state<RuleSet[]>([]);
  let ruleSet = $state("default");
  let stats = $state<{ messages: number; bytes: number }>();
  let visible = $state<number>();
  async function update() {
    const id = ruleSet;
    const [s, r] = await Promise.all([
      request<typeof stats>("stats"),
      request<Result>("messages?limit=1&rule_set_id=" + encodeURIComponent(id)),
      refresh(),
    ]);
    stats = s;
    if (id === ruleSet) visible = r.visible;
  }
  onMount(() => {
    load(async () => {
      ruleSets = await request<RuleSet[]>("rule-sets");
      await update();
    });
    const timer = setInterval(() => {
      if (!document.hidden && !app.busy) load(update);
    }, 30000);
    return () => clearInterval(timer);
  });
</script>

<div class="row">
  <label class="inline">
    {t("Rule set", "规则集")}<select
      bind:value={ruleSet}
      onchange={(e) => {
        ruleSet = e.currentTarget.value;
        visible = undefined;
        load(update);
      }}
    >
      {#each ruleSets as r}<option value={r.id}>{r.name}</option>{/each}
    </select>
  </label>
</div>
<div class="metrics">
  {#each [[Inbox, t("Mailboxes", "邮箱"), app.boxes.length], [Mail, t("Messages", "邮件"), stats?.messages], [Eye, t("Visible messages", "可见邮件"), visible], [HardDrive, t("Disk usage", "磁盘占用"), stats && bytes(stats.bytes)]] as const as [Icon, label, value]}
    <section>
      <header><span>{label}</span><Icon /></header>
      <strong>{value ?? "—"}</strong>
    </section>
  {/each}
</div>
<section>
  <header>
    <h2>{t("Mailbox activity", "同步状态")}</h2>
    <a class="button primary" href="#mailboxes">
      {t("Manage mailboxes", "管理邮箱")}
    </a>
  </header>
  <BoxTable />
</section>
