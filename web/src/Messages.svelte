<script lang="ts">
  import { onMount } from "svelte";
  import ChevronLeft from "@lucide/svelte/icons/chevron-left";
  import ChevronRight from "@lucide/svelte/icons/chevron-right";
  import Search from "@lucide/svelte/icons/search";
  import {
    type Role,
    type Result,
    type Detail,
    app,
    load,
    request,
    run,
    decisionName,
    mailboxName,
  } from "./api.svelte";
  import { t, date, bytes } from "./locale.svelte";
  import Modal from "./Modal.svelte";
  import Preview from "./Preview.svelte";
  let roles = $state<Role[]>([]),
    role = $state("default"),
    mailbox = $state(""),
    q = $state(""),
    page = $state(1);
  let result = $state<Result>(),
    detail = $state<Detail>();
  let seq = 0;
  async function search(n = 1) {
    const id = ++seq;
    const value = await request<Result>(
      "messages?" +
        new URLSearchParams({
          role_id: role,
          mailbox_id: mailbox,
          q,
          page: String(n),
          limit: "20",
        }),
    );
    if (seq === id) {
      result = value;
      page = n;
    }
  }
  onMount(() => {
    load(async () => {
      roles = await request<Role[]>("roles");
      await search();
    });
  });
</script>

<section>
  <form
    class="row"
    onsubmit={(e) => {
      e.preventDefault();
      run(() => search());
    }}
  >
    <label>
      {t("Preview role", "预览角色")}<select
        bind:value={role}
        onchange={(e) => {
          role = e.currentTarget.value;
          load(search);
        }}
      >
        {#each roles as r}<option value={r.id}>{r.name}</option>{/each}
      </select>
    </label>
    <label>
      {t("Mailbox", "邮箱")}<select
        bind:value={mailbox}
        onchange={(e) => {
          mailbox = e.currentTarget.value;
          load(search);
        }}
      >
        <option value="">
          {t("All mailboxes", "全部邮箱")}
        </option>{#each app.boxes as b}<option value={b.id}>
            {b.address}
            {b.status === "archived" ? t("(Archived)", "（已归档）") : ""}
          </option>{/each}
      </select>
    </label>
    <label class="grow">
      {t("Search local mail", "搜索本地邮件")}<input
        type="search"
        bind:value={q}
      />
    </label>
    <button class="primary" disabled={app.busy}>
      <Search />{t("Search", "搜索")}
    </button>
  </form>
  {#if result}
    <p>
      {t("Total", "总数")} · {result.total} &nbsp; {t("Visible", "可见")} · {result.visible}
    </p>
    {#if result.items?.length}
      <div class="scroll">
        <table>
          <thead>
            <tr>
              {#each [t("Subject", "主题"), t("From", "发件人"), t("Mailbox", "邮箱"), t("Received", "收取时间"), t("Rule", "规则结果")] as heading}<th>
                  {heading}
                </th>{/each}
            </tr>
          </thead>
          <tbody>
            {#each result.items as m}
              <tr>
                <td>
                  <button
                    class="link"
                    onclick={() =>
                      run(async () => {
                        detail = await request<Detail>(
                          "messages/" +
                            m.id +
                            "?role_id=" +
                            encodeURIComponent(role),
                        );
                      })}
                  >
                    {m.subject || t("(No subject)", "（无主题）")}
                  </button>
                </td>
                <td>{m.from}</td><td>{mailboxName(m.mailbox_id)}</td><td>
                  {date(m.received_at)}
                </td><td>
                  <span class={"tag " + m.decision}>
                    {decisionName(m.decision)}
                  </span>
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
      <footer>
        <button
          aria-label={t("Previous", "上一页")}
          disabled={page <= 1 || app.busy}
          onclick={() => run(() => search(page - 1))}
        >
          <ChevronLeft />
        </button>{page} / {Math.ceil(result.total / 20)}<button
          aria-label={t("Next", "下一页")}
          disabled={page * 20 >= result.total || app.busy}
          onclick={() => run(() => search(page + 1))}
        >
          <ChevronRight />
        </button>
      </footer>
    {:else}<p class="empty">
        {t("No matching messages.", "无匹配邮件。")}
      </p>{/if}
  {/if}
</section>
{#if detail}
  {#each [detail.message] as m}
    <Modal
      wide
      title={m.subject || t("(No subject)", "（无主题）")}
      close={() => (detail = undefined)}
    >
      <strong>{m.from}</strong>
      <p>{date(m.received_at)} · {mailboxName(m.mailbox_id)}</p>
      <div>{t("To", "收件人")} · {m.to?.join(", ")}</div>
      {#if m.cc?.length}<div>{t("Cc", "抄送")} · {m.cc.join(", ")}</div>{/if}
      <pre>{m.text}</pre>
      {#each m.attachments || [] as a}<small>
          {a.name} · {a.type} · {bytes(a.size)}
          {#if !a.reference}<a
              download
              href={"/api/messages/" +
                encodeURIComponent(m.id) +
                "/attachments/" +
                encodeURIComponent(a.id)}
            >
              {t("Download", "下载")}
            </a>{/if}
        </small>{/each}
      <Preview {detail} />
    </Modal>
  {/each}
{/if}
