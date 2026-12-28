<script lang="ts">
  import { onMount } from "svelte";
  import Inbox from "@lucide/svelte/icons/inbox";
  import Mail from "@lucide/svelte/icons/mail";
  import Eye from "@lucide/svelte/icons/eye";
  import HardDrive from "@lucide/svelte/icons/hard-drive";
  import Plus from "@lucide/svelte/icons/plus";
  import {
    type Role,
    type Result,
    app,
    load,
    request,
    refresh,
  } from "./api.svelte";
  import { t, bytes } from "./locale.svelte";
  import BoxTable from "./BoxTable.svelte";
  let roles = $state<Role[]>([]);
  let role = $state("default");
  let stats = $state<{ messages: number; bytes: number }>();
  let visible = $state<number>();
  async function update() {
    const id = role;
    const [s, r] = await Promise.all([
      request<typeof stats>("stats"),
      request<Result>("messages?limit=1&role_id=" + encodeURIComponent(id)),
      refresh(),
    ]);
    stats = s;
    if (id === role) visible = r.visible;
  }
  onMount(() => {
    load(async () => {
      roles = await request<Role[]>("roles");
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
    {t("View as", "选择角色")}<select
      bind:value={role}
      onchange={(e) => {
        role = e.currentTarget.value;
        visible = undefined;
        load(update);
      }}
    >
      {#each roles as r}<option value={r.id}>{r.name}</option>{/each}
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
      <Plus />{t("Manage mailboxes", "管理邮箱")}
    </a>
  </header>
  <BoxTable />
</section>
