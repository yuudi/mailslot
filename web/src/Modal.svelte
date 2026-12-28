<script lang="ts">
  import { onMount, type Snippet } from "svelte";
  import X from "@lucide/svelte/icons/x";
  import { app } from "./api.svelte";
  import { t } from "./locale.svelte";
  let {
    title,
    close,
    children,
    wide = false,
  }: {
    title: string;
    close: () => void;
    children: Snippet;
    wide?: boolean;
  } = $props();
  let dialog: HTMLDialogElement;
  onMount(() => {
    dialog.showModal();
    app.error = "";
    return () => {
      app.error = "";
    };
  });
</script>

<dialog
  bind:this={dialog}
  aria-label={title}
  class={{ wide }}
  oncancel={(e) => {
    e.preventDefault();
    if (!app.busy) close();
  }}
>
  <header>
    <h2>{title}</h2>
    <button
      class="icon"
      aria-label={t("Close", "关闭")}
      disabled={app.busy}
      onclick={close}
    >
      <X />
    </button>
  </header>
  {#if app.error}<div class="error" role="alert">{app.error}</div>{/if}
  {@render children()}
</dialog>
