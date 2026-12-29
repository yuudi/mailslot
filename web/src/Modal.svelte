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
    split = false,
  }: {
    title: string;
    close: () => void;
    children: Snippet;
    wide?: boolean;
    split?: boolean;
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
  class={{ wide, split }}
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
  {#if split}
    <div class="dialog-content">{@render children()}</div>
  {:else}
    {@render children()}
  {/if}
</dialog>

<style>
  dialog.split {
    width: min(94vw, 1240px);
  }
  @media (width < 860px) {
    dialog.split {
      padding-bottom: 0;
    }
  }
  @media (min-width: 860px) {
    dialog.split[open] {
      display: flex;
      flex-direction: column;
      height: min(90dvh, 850px);
      overflow: hidden;
    }
    .dialog-content {
      flex: 1;
      min-height: 0;
    }
  }
</style>
