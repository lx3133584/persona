// Pure helpers behind the usage sources page (docs/server/usage-windows.md "Account-pool gateways"), apart from the page so that they
// can be tested without a browser.
import { t } from "../i18n";
import { ago } from "../lib/format";
import { AdminError } from "./api";
import type { QuotaHubProviderPoolFilter, UsageSource, UsageSourceType, UsageTestResult } from "./types";

/** The intervals the page offers; the hub accepts 1 to 1440 minutes, so one set by hand in hub.json is shown too. */
export const POLL_CHOICES = [1, 5, 15, 30, 60];

export const typeLabel = (type: UsageSourceType | string): string =>
  type === "quota_hub"
    ? t("admin-pages-usage.type_quota_hub")
    : type === "generic"
      ? t("admin-pages-usage.type_generic")
      : type === "relay_key"
        ? t("admin-pages-usage.type_relay_key")
        : t("admin-pages-usage.type_relay");

/** Both relay types are read with a key (a management key, or an ordinary API key); generic and quota_hub gateways may need none. */
export const keyRequired = (type: UsageSourceType): boolean => type === "relay" || type === "relay_key";

/** The words for a failed read, by the code the hub gives (usagesource.Code*); a missing route depends on what the type reads. */
export function reasonText(code: string, type?: UsageSourceType | string): string {
  switch (code) {
    case "unauthorized":
      return t("admin-pages-usage.err_unauthorized");
    case "forbidden":
      return t("admin-pages-usage.err_forbidden");
    case "not_found":
      return type === "relay_key" ? t("admin-pages-usage.err_not_found_key") : t("admin-pages-usage.err_not_found");
    case "timeout":
      return t("admin-pages-usage.err_timeout");
    case "bad_response":
      return t("admin-pages-usage.err_bad_response");
    case "too_large":
      return t("admin-pages-usage.err_too_large");
    case "redirect":
      return t("admin-pages-usage.err_redirect");
    case "server_error":
      return t("admin-pages-usage.err_server_error");
    case "bad_config":
      return t("admin-pages-usage.err_bad_config");
    default:
      return t("admin-pages-usage.err_unreachable");
  }
}

/** The errors of this page's writes that the hub words itself, in the language of the request. */
const HUB_WORDS = new Set([
  "invalid_type",
  "invalid_url",
  "invalid_name",
  "invalid_key",
  "key_required",
  "invalid_poll",
  "invalid_quota_hub",
  "invalid_providers",
  "invalid_direct_sources",
  "too_many",
  "not_found",
  "busy",
]);
export const hubWords = (e: unknown): string | null => (e instanceof AdminError && HUB_WORDS.has(e.code) && e.message ? e.message : null);

/** What a test of the connection found, as one sentence. */
export function testText(r: UsageTestResult, type?: UsageSourceType): { ok: boolean; text: string } {
  if (!r.ok) return { ok: false, text: t("admin-pages-usage.test_failed", { reason: reasonText(r.code, type) }) };
  if (r.quota_hidden) return { ok: true, text: t("admin-pages-usage.test_hidden") };
  if (r.windows === 0) return { ok: true, text: t("admin-pages-usage.test_none", { listed: r.listed }) };
  const providers = Object.entries(r.providers)
    .sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]))
    .map(([name, n]) => `${name} ${n}`)
    .join(" · ");
  const head = t("admin-pages-usage.test_ok", { accounts: t("admin-pages-usage.n_accounts", { count: r.accounts }), windows: t("admin-pages-usage.n_windows", { count: r.windows }) });
  return { ok: true, text: providers ? `${head} (${providers})` : head };
}

const utf8 = new TextEncoder();

export type SourceTone = "green" | "red" | "orange" | "gray";

/** How a source is doing: off, not read yet, working (with what it saw) or failing (with why). */
export function sourceStatus(s: UsageSource, globalOn: boolean, now = Date.now()): { tone: SourceTone; label: string; detail?: string } {
  if (!s.enabled) return { tone: "gray", label: t("admin-pages-usage.status_off") };
  if (!globalOn) return { tone: "gray", label: t("admin-pages-usage.status_paused") };
  const st = s.status;
  const seen = st.seen?.quota_hidden
    ? t("admin-pages-usage.quota_hidden")
    : st.seen
      ? `${t("admin-pages-usage.n_accounts", { count: st.seen.accounts })} · ${t("admin-pages-usage.n_windows", { count: st.seen.windows })}`
      : "";
  if (st.error)
    return { tone: "red", label: t("admin-pages-usage.status_failed"), detail: st.ok_at ? `${reasonText(st.error, s.type)} · ${t("admin-pages-usage.last_ok", { ago: ago(st.ok_at, now) })}` : reasonText(st.error, s.type) };
  if (!st.ok_at) return { tone: "gray", label: t("admin-pages-usage.status_never") };
  const readAgo = t("admin-pages-usage.read_ago", { ago: ago(st.ok_at, now) });
  return { tone: "green", label: t("admin-pages-usage.status_ok"), detail: seen ? `${seen} · ${readAgo}` : readAgo };
}

function isLoopbackHost(hostname: string): boolean {
  const h = hostname.toLowerCase().replace(/^\[|\]$/g, "");
  if (h === "localhost" || h === "::1") return true;
  const parts = h.split(".");
  if (parts.length !== 4 || parts[0] !== "127") return false;
  return parts.every((p) => /^\d{1,3}$/.test(p) && Number(p) <= 255);
}

/** A usable address: http(s) with a host, and no credentials in it (the key has its own field).
 *  Quota Hub restricts plain http:// to loopback hosts (localhost, 127.0.0.0/8, ::1). */
export function validUrl(raw: string, type?: UsageSourceType): boolean {
  const s = raw.trim();
  if (!s || /\s/.test(s) || utf8.encode(s).length > 512) return false;
  if (!/^https?:\/\/[^/?#]/i.test(s) || /^https?:\/\/[^/?#]*@/i.test(s)) return false;
  try {
    const u = new URL(s);
    if ((u.protocol !== "http:" && u.protocol !== "https:") || u.hostname === "" || u.username || u.password) return false;
    if (type === "quota_hub" && u.protocol === "http:" && !isLoopbackHost(u.hostname)) return false;
    return true;
  } catch {
    return false;
  }
}

const PROVIDER_RE = /^[a-z0-9][a-z0-9_-]{0,31}$/;

/** Format provider pool filters for the multiline form input (`provider: pool-a, pool-b`). */
export function formatProviderPools(filters?: QuotaHubProviderPoolFilter[]): string {
  if (!filters || filters.length === 0) return "";
  return filters.map((f) => (f.pools && f.pools.length > 0 ? `${f.provider}: ${f.pools.join(", ")}` : f.provider)).join("\n");
}

/** Parse multiline provider pool filters (`provider: pool-a, pool-b` per line, or `provider` for all pools). */
export function parseProviderPools(raw: string): { ok: true; value: QuotaHubProviderPoolFilter[] } | { ok: false } {
  const byProvider = new Map<string, string[]>();
  const order: string[] = [];
  for (const line of raw.split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const colon = trimmed.indexOf(":");
    const provider = (colon >= 0 ? trimmed.slice(0, colon) : trimmed).trim().toLowerCase();
    if (!PROVIDER_RE.test(provider)) return { ok: false };
    if (!byProvider.has(provider)) {
      byProvider.set(provider, []);
      order.push(provider);
    }
    if (colon >= 0) {
      const rest = trimmed.slice(colon + 1).trim();
      if (rest) {
        const list = byProvider.get(provider)!;
        for (const piece of rest.split(",")) {
          const pool = piece.trim();
          if (!pool || pool.length > 64) return { ok: false };
          if (!list.includes(pool)) list.push(pool);
        }
      }
    }
  }
  if (order.length > 16) return { ok: false };
  return {
    ok: true,
    value: order.map((provider) => {
      const pools = byProvider.get(provider)!;
      return pools.length > 0 ? { provider, pools } : { provider };
    }),
  };
}

/** The address as the hub keeps it (no query, fragment or trailing slash), to tell whether an edit moved it. */
export function normalUrl(raw: string): string {
  const s = raw.trim();
  if (!validUrl(s)) return s;
  const m = /^(https?):\/\/([^/?#]+)/i.exec(s);
  if (!m) return s;
  const u = new URL(s);
  return `${m[1].toLowerCase()}://${m[2]}${u.pathname.replace(/\/+$/, "")}`;
}

/** Whether saving needs the key typed again: the source now points elsewhere (or is another type) than the saved one. */
export function needsKeyAgain(saved: Pick<UsageSource, "url" | "type">, form: { url: string; type: UsageSourceType }): boolean {
  return normalUrl(form.url) !== normalUrl(saved.url) || form.type !== saved.type;
}
