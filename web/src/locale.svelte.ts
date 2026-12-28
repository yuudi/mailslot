export const locale = $state({
  value: localStorage.getItem("language") === "zh-CN" ? "zh-CN" : "en",
});

export function t(en: string, zh?: string) {
  return locale.value === "zh-CN" && zh ? zh : en;
}

export function date(value?: number | null) {
  if (!value) return "—";
  return new Date(value * 1000).toLocaleString(locale.value, {
    month: "short",
    day: "numeric",
    year: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}

export function bytes(n: number) {
  if (!n) return "0 B";
  const power = Math.min(4, Math.floor(Math.log(n) / Math.log(1024)));
  return (
    (n / 1024 ** power).toLocaleString(locale.value, {
      maximumFractionDigits: 1,
    }) +
    " " +
    ["B", "KiB", "MiB", "GiB", "TiB"][power]
  );
}

export function localDate(daysAgo: number) {
  const now = new Date();
  now.setDate(now.getDate() - daysAgo);
  return [
    now.getFullYear(),
    String(now.getMonth() + 1).padStart(2, "0"),
    String(now.getDate()).padStart(2, "0"),
  ].join("-");
}
