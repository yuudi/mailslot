<script lang="ts">
  import ChevronLeft from "@lucide/svelte/icons/chevron-left";
  import ChevronRight from "@lucide/svelte/icons/chevron-right";
  import { t } from "./locale.svelte";

  let {
    page,
    pages,
    onpage,
    disabled = false,
  }: {
    page: number;
    pages: number;
    onpage: (page: number) => void;
    disabled?: boolean;
  } = $props();

  let input = $state("");
  let target = $derived(/^\d+$/.test(input.trim()) ? Number(input) : 0);
  let numbers = $derived.by(() => {
    if (pages <= 1) return [];
    const first = Math.max(2, page - 2);
    const last = Math.min(pages - 1, page + 2);
    const nearby = Array.from(
      { length: Math.max(0, last - first + 1) },
      (_, i) => first + i,
    );
    return [1, ...nearby, pages];
  });

  function goTo(n: number) {
    if (disabled || n === page || n < 1 || n > pages) return;
    input = "";
    onpage(n);
  }
</script>

{#if pages > 1}
  <nav class="pagination" aria-label={t("Pagination", "分页")}>
    <div class="page-buttons">
      <button
        type="button"
        aria-label={t("Previous page", "上一页")}
        disabled={disabled || page <= 1}
        onclick={() => goTo(page - 1)}
      >
        <ChevronLeft />
      </button>
      {#each numbers as n, i (n)}
        {#if i > 0 && n - numbers[i - 1] > 1}
          <span aria-hidden="true">…</span>
        {/if}
        <button
          type="button"
          class={{ primary: page === n }}
          aria-label={t(`Page ${n}`, `第 ${n} 页`)}
          aria-current={page === n ? "page" : undefined}
          {disabled}
          onclick={() => goTo(n)}
        >
          {n}
        </button>
      {/each}
      <button
        type="button"
        aria-label={t("Next page", "下一页")}
        disabled={disabled || page >= pages}
        onclick={() => goTo(page + 1)}
      >
        <ChevronRight />
      </button>
    </div>
    <div class="page-jump">
      <input
        type="text"
        inputmode="numeric"
        aria-label={t("Page number", "页码")}
        placeholder={String(page)}
        {disabled}
        bind:value={input}
        onkeydown={(e) => {
          if (e.key === "Enter") {
            e.preventDefault();
            goTo(target);
          }
        }}
      />
      <button
        type="button"
        aria-label={t("Go to page", "跳转到页码")}
        disabled={disabled || target < 1 || target > pages || target === page}
        onclick={() => goTo(target)}
      >
        {t("Go", "跳转")}
      </button>
    </div>
  </nav>
{/if}

<style>
  .pagination,
  .page-buttons,
  .page-jump {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px;
  }
  .pagination {
    justify-content: flex-end;
    gap: 10px 16px;
    margin-top: 28px;
  }
  .page-buttons {
    justify-content: flex-end;
    min-width: 0;
  }
  .page-buttons button {
    min-width: 39px;
    padding-inline: 8px;
  }
  .page-buttons span {
    color: var(--muted);
  }
  .page-jump input {
    width: 64px;
  }
</style>
