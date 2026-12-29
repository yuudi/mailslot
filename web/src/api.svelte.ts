import { t } from "./locale.svelte";
export type Mailbox = {
  id: string;
  address: string;
  provider: "imap" | "gmail_imap" | "gmail" | "graph";
  host: string;
  port: number;
  username: string;
  start_date: string;
  scope: "all" | "inbox";
  status: string;
  last_error: string;
  last_success: number;
  interval: number;
  cooldown: number;
  start_utc: number;
  complete: boolean;
  message_count: number;
};
export type Session = { csrf: string; base_url: string };
export const app = $state({
  session: null as Session | null,
  boxes: [] as Mailbox[],
  error: "",
  notice: "",
  busy: false,
});
export class APIError extends Error {
  constructor(
    public status: number,
    public data: Record<string, unknown>,
  ) {
    super(String(data.error || status));
  }
}
export async function request<T = void>(
  path: string,
  method = "GET",
  data?: unknown,
  signal?: AbortSignal,
): Promise<T> {
  const headers: Record<string, string> = {};
  if (app.session && method !== "GET")
    headers["X-CSRF-Token"] = app.session.csrf;
  if (data !== undefined) headers["Content-Type"] = "application/json";
  const res = await fetch("/api/" + path, {
    method,
    headers,
    body: JSON.stringify(data),
    cache: "no-store",
    signal,
  });
  const value = await res.json().catch(() => null);
  if (!res.ok) {
    if (res.status === 401 && path !== "login") app.session = null;
    throw new APIError(res.status, value || {});
  }
  return value;
}
export async function refresh() {
  const boxes = await request<Mailbox[]>("mailboxes");
  if (app.session) app.boxes = boxes || [];
}
export async function run(action: () => Promise<void>, message = "") {
  if (app.busy) return;
  app.error = app.notice = "";
  app.busy = true;
  try {
    await action();
    app.notice = message;
  } catch (err) {
    app.error =
      err instanceof APIError
        ? {
            connection_failed: t(
              "Connection failed. Check server and credentials.",
              "连接失败，请检查主机及凭证。",
            ),
            invalid_mailbox: t(
              "Check the address, server, date and intervals.",
              "请检查地址、主机、日期和间隔。",
            ),
            invalid_rule: t(
              "Invalid rule. Check conditions and RE2 expressions.",
              "规则无效，请检查条件及 RE2 表达式。",
            ),
            invalid_transition: t(
              "This action is unavailable. Refresh and try again.",
              "当前状态不支持此操作，请刷新重试。",
            ),
          }[err.message] ||
          oauthError(err.message) ||
          {
            400: t("Check your input.", "请检查输入。"),
            401: t(
              "Invalid credentials or expired session.",
              "登录凭证无效或会话已过期。",
            ),
            403: t(
              "Request denied. Please reload.",
              "请求被拒绝，请刷新页面。",
            ),
            404: t("Item not found.", "找不到该项。"),
            409: t(
              "Conflict. Refresh and try again.",
              "出现冲突，请刷新重试。",
            ),
            429: t(
              "Too many requests. Try again later.",
              "请求过多，请稍后再试。",
            ),
          }[err.status] ||
          t("Request failed.", "请求失败。")
        : t(
            "Unable to load data. Check the connection and try again.",
            "无法加载数据，请检查网络并重试。",
          );
  } finally {
    app.busy = false;
  }
}
export const oauthError = (key: string) =>
  ({
    oauth_not_configured: t(
      "Configure the OAuth application in Settings before authorizing.",
      "请先在设置中配置 OAuth 应用，再授权邮箱。",
    ),
    oauth_mailbox_unavailable: t(
      "This mailbox is unavailable. Refresh and try again.",
      "此邮箱当前不可用，请刷新重试。",
    ),
    oauth_device_start_failed: t(
      "Could not start Microsoft device authorization. Check the app settings and server connectivity.",
      "无法启动 Microsoft 设备码授权，请检查应用配置和服务器网络。",
    ),
    oauth_device_failed: t(
      "Could not complete device authorization. Check the Microsoft app settings and try a new code.",
      "设备码授权失败，请检查 Microsoft 应用配置并重新获取设备码。",
    ),
    oauth_device_expired: t(
      "The device code expired. Start authorization again for a new code.",
      "设备码已过期，请重新发起授权。",
    ),
    oauth_device_attempt_unavailable: t(
      "This device authorization is unavailable. Start again from the mailbox’s Authorize button.",
      "本次设备码授权已不可用，请点击该邮箱的「授权」按钮重新开始。",
    ),
    oauth_device_client_rejected: t(
      "Microsoft rejected the app. Check the Client ID, supported account types, and Allow public client flows in Entra.",
      "Microsoft 拒绝了该应用，请在 Entra 中检查客户端 ID、支持的帐户类型和「允许公共客户端流」。",
    ),
    oauth_access_denied: t(
      "Authorization was denied. Start again and approve the requested permissions.",
      "授权被拒绝，请重新发起授权并同意请求的权限。",
    ),
    oauth_no_refresh_token: t(
      "The provider returned no refresh token. Check offline access and authorize again.",
      "服务商未返回刷新令牌，请检查离线访问权限，再重新授权。",
    ),
    oauth_account_mismatch: t(
      "The authorized account differs from this mailbox. Use its primary address and sign in to that account.",
      "授权账户与此邮箱不匹配，请使用邮箱的主地址并登录对应账户。",
    ),
    oauth_profile_failed: t(
      "Could not verify the authorized mailbox. Check delegated permissions and server connectivity.",
      "无法验证授权邮箱，请检查委托权限和服务器网络。",
    ),
    oauth_save_failed: t(
      "Could not save the authorization. Try again.",
      "无法保存授权，请重试。",
    ),
  })[key];
export function mailboxName(id: string) {
  return app.boxes.find((b) => b.id === id)?.address || id;
}

export type Action = { kind: "allow" | "partial" | "deny"; fields: string[] };
export type Condition = { field: string; op: string; value: string };
export type Rule = {
  name: string;
  enabled: boolean;
  mode: "and" | "or";
  conditions: Condition[];
  action: Action;
};
export type RuleGroup = { rules: Rule[]; default: Action };
export type RuleSet = {
  id: string;
  name: string;
  all: boolean;
  mailboxes: string[];
  global: RuleGroup;
  per_mailbox: boolean;
  overrides: Record<string, RuleGroup>;
  token_count: number;
  oauth_count: number;
  version: number;
};
export type MessageSummary = {
  id: string;
  mailbox_id: string;
  from: string;
  subject: string;
  received_at: number;
  parse_error: boolean;
};
export type Message = MessageSummary & {
  to: string[];
  cc: string[];
  text: string;
  folders: string[];
  labels: string[];
  attachments: {
    id: string;
    name: string;
    type: string;
    size: number;
    reference: boolean;
  }[];
};
export type Result = {
  items: (MessageSummary & { decision: string })[];
  total: number;
  visible: number;
};
export type Detail = {
  message: Message;
  decision: string;
  blocked_by: string;
  trace: { name: string; result: string }[];
  visible: unknown;
};
export const decisionName = (key: string) =>
  ({
    allow: t("Allow", "完全允许"),
    partial: t("Partial", "部分可见"),
    deny: t("Hide", "完全隐藏"),
    match: t("Matched", "命中"),
    miss: t("No match", "未命中"),
    disabled: t("Disabled", "已停用"),
    unknown: t("Unknown", "无法判断"),
  })[key] || key;
export const stateName = (key: string) =>
  ({
    active: t("Active", "正常"),
    paused: t("Paused", "已暂停"),
    pending: t("Pending", "待授权"),
    restoring: t("Restoring", "恢复中"),
    archived: t("Archived", "已归档"),
    revoked: t("Revoked", "已撤销"),
    expired: t("Expired", "已过期"),
  })[key] || key;

export async function load(action: () => Promise<void>) {
  try {
    await action();
  } catch {
    app.error = t(
      "Could not load this page. Try refreshing.",
      "加载失败，请尝试刷新。",
    );
  }
}
