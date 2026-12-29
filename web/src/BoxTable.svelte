<script lang="ts">
  import { type Snippet } from "svelte";
  import { type Mailbox, app, stateName, oauthError } from "./api.svelte";
  import { t, date, locale } from "./locale.svelte";
  let { actions }: { actions?: Snippet<[Mailbox]> } = $props();
</script>

{#if app.boxes.length}
  <div class="scroll">
    <table>
      <thead>
        <tr>
          <th>{t("Mailbox", "邮箱")}</th><th>{t("Messages", "邮件数")}</th><th>
            {t("Status", "状态")}
          </th><th>
            {t("Last success", "上次成功")}
          </th>{#if actions}<th>{t("Actions", "操作")}</th>{/if}
        </tr>
      </thead>
      <tbody>
        {#each app.boxes as box (box.id)}
          <tr>
            <td>
              <strong>{box.address}</strong><small>
                {{
                  gmail_imap: "Gmail · IMAP",
                  gmail: "Gmail · OAuth",
                  graph: "Microsoft Graph",
                  imap: "IMAP",
                }[box.provider]} · {box.scope === "all"
                  ? t("All mail", "全部邮件")
                  : t("Inbox", "收件箱")} ·
                <span>{box.start_date || t("All dates", "所有日期")}</span>
              </small>
            </td>
            <td>{box.message_count.toLocaleString(locale.value)}</td>
            <td>
              <span class={"tag " + box.status}>{stateName(box.status)}</span>
              {#if !box.complete && box.status === "active"}<small>
                  {t("Initial sync in progress", "首次同步进行中")}
                </small>{/if}
              {#if box.last_error}<small class="danger">
                  {{
                    sync_failed: t("Sync failed", "同步失败"),
                    authorization_failed: t("Authorization failed", "授权失败"),
                    reauthorize: t("Reauthorization required", "请重新授权"),
                  }[box.last_error] ||
                    oauthError(box.last_error) ||
                    box.last_error}
                </small>{/if}
            </td>
            <td>{date(box.last_success)}</td>
            {#if actions}<td>
                <div class="row">{@render actions(box)}</div>
              </td>{/if}
          </tr>
        {/each}
      </tbody>
    </table>
  </div>
{:else}
  <p class="empty">{t("No mailboxes yet.", "还没有邮箱。")}</p>
{/if}

<style>
  th,
  span {
    white-space: nowrap;
  }
</style>
