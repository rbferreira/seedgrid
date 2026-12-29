import { ApiError, type WishlistCriteria, type WishlistItem, type WishlistStatus } from "../api";
import { getLang, type Key, type TFn } from "../i18n";

/**
 * Pure rules of the Wishlist (ADR-049): the criteria summary chips, the status label and tone,
 * the round trip between the form (GB as text) and the payload (bytes), the last-check line and
 * the reading of the Cluster default. The component only renders.
 */

// The Portal uses base 1024 for sizes (fmtBytes); the GB form follows the same base.
export const GB = 1024 ** 3;

// The scale the form offers (the server knows more resolutions, but the operator chooses among
// these four — ADR-049). The order IS the ranking: the index compares minimum/maximum.
export const RESOLUTIONS = ["480p", "720p", "1080p", "2160p"] as const;
export const RELEASE_TYPES = ["Remux", "WEB-DL", "WEBRip", "HDTV", "Encode", "Full Disc"] as const;

const STATUSES: readonly WishlistStatus[] = ["WAITING", "GRABBED", "WATCHING", "CANCELLED"];

/** statusLabel: the status in the reader's language. An unknown one (newer CP) shows raw. */
export function statusLabel(t: TFn, status: WishlistStatus): string {
  return STATUSES.includes(status) ? t(`wishlist.status.${status}` as Key) : status;
}

// Badge tone by the Portal convention: amber = waiting, green = done, blue = watching,
// grey = out of the game. Same classes as the status badges (ui.tsx).
const STATUS_TONES: Record<WishlistStatus, string> = {
  WAITING: "bg-amber-500/15 text-amber-400 ring-amber-500/30",
  GRABBED: "bg-emerald-500/15 text-emerald-400 ring-emerald-500/30",
  WATCHING: "bg-blue-500/15 text-blue-400 ring-blue-500/30",
  CANCELLED: "bg-slate-500/15 text-slate-300 ring-slate-500/30",
};

export function statusTone(status: WishlistStatus): string {
  return STATUS_TONES[status] ?? STATUS_TONES.CANCELLED;
}

/**
 * bytesToGBText: bytes → GB text for the form, without trailing zeros. Two decimals are enough
 * for normal sizes; below ~5 MB they rounded to "0" and the limit vanished on reopening and
 * saving — there they go up to 4 significant digits.
 */
export function bytesToGBText(bytes?: number): string {
  if (!bytes || bytes <= 0) return "";
  const gb = bytes / GB;
  const twoDecimals = gb.toFixed(2);
  return String(parseFloat(parseFloat(twoDecimals) > 0 ? twoDecimals : gb.toPrecision(4)));
}

/**
 * criteriaChips: the criteria summary the card shows. The zero of each field means "no
 * restriction" and makes no chip; empty criteria summarise as "Any release".
 */
export function criteriaChips(t: TFn, c: WishlistCriteria): string[] {
  const chips: string[] = [];
  const minRes = c.min_resolution ?? "";
  const maxRes = c.max_resolution ?? "";
  if (minRes && maxRes) chips.push(minRes === maxRes ? minRes : `${minRes}–${maxRes}`);
  else if (minRes) chips.push(`≥ ${minRes}`);
  else if (maxRes) chips.push(`≤ ${maxRes}`);

  const minSize = c.min_size_bytes ?? 0;
  const maxSize = c.max_size_bytes ?? 0;
  if (minSize > 0 && maxSize > 0) {
    chips.push(minSize === maxSize ? `${bytesToGBText(minSize)} GB` : `${bytesToGBText(minSize)}–${bytesToGBText(maxSize)} GB`);
  } else if (minSize > 0) chips.push(`≥ ${bytesToGBText(minSize)} GB`);
  else if (maxSize > 0) chips.push(t("wishlist.chips.upTo", { size: bytesToGBText(maxSize) }));

  if (c.audio === "dubbed") chips.push(t("wishlist.audio.dubbed"));
  if (c.audio === "subtitled") chips.push(t("wishlist.audio.subtitled"));
  for (const type of c.types ?? []) chips.push(type);
  if ((c.min_seeders ?? 0) > 0) chips.push(t("wishlist.chips.seeders", { count: c.min_seeders! }));
  if (c.allow_low_quality) chips.push(t("wishlist.chips.lowQuality"));
  return chips.length > 0 ? chips : [t("wishlist.chips.any")];
}

/** The criteria editor form: sizes in GB as text (comma or dot). */
export type CriteriaForm = {
  minResolution: string;
  maxResolution: string;
  minSizeGB: string;
  maxSizeGB: string;
  audio: "any" | "dubbed" | "subtitled";
  types: string[];
  minSeeders: string;
  allowLowQuality: boolean;
  trackerIds: string[];
};

export type CriteriaFormErrors = Partial<Record<keyof CriteriaForm, string>>;

export function formFromCriteria(c: WishlistCriteria): CriteriaForm {
  return {
    minResolution: c.min_resolution ?? "",
    maxResolution: c.max_resolution ?? "",
    minSizeGB: bytesToGBText(c.min_size_bytes),
    maxSizeGB: bytesToGBText(c.max_size_bytes),
    audio: c.audio === "dubbed" || c.audio === "subtitled" ? c.audio : "any",
    types: [...(c.types ?? [])],
    minSeeders: c.min_seeders ? String(c.min_seeders) : "",
    allowLowQuality: !!c.allow_low_quality,
    trackerIds: [...(c.tracker_ids ?? [])],
  };
}

// Plain decimal number (the comma is already a dot): "0x10", "1e500" and "Infinity" are not
// sizes the operator typed, and the payload is finite bytes. The "-" is accepted only so that
// the "Can't be negative" error is specific.
const DECIMAL = /^-?(?:\d+|\d*\.\d+)$/;

// parseGB takes a comma or a dot. Empty = no limit (undefined); invalid text returns NaN — the
// caller turns it into a field error.
function parseGB(text: string): number | undefined {
  const t = text.trim().replace(",", ".");
  if (t === "") return undefined;
  if (!DECIMAL.test(t)) return NaN;
  const n = Number(t);
  return Number.isFinite(n) ? n : NaN;
}

/**
 * criteriaFromForm: form → payload, with per-field validation BEFORE sending.
 * The payload omits the zeros (the zero of each field means "no restriction" on the server); the
 * errors stay on the field the operator has to fix, not in a toast that vanishes.
 */
export function criteriaFromForm(t: TFn, f: CriteriaForm): { criteria: WishlistCriteria; errors: CriteriaFormErrors } {
  const errors: CriteriaFormErrors = {};
  const criteria: WishlistCriteria = {};

  const ranks = RESOLUTIONS as readonly string[];
  if (f.minResolution && f.maxResolution && ranks.indexOf(f.minResolution) > ranks.indexOf(f.maxResolution)) {
    errors.minResolution = t("wishlist.errors.resolutionOrder");
  }
  if (f.minResolution) criteria.min_resolution = f.minResolution;
  if (f.maxResolution) criteria.max_resolution = f.maxResolution;

  const minParsed = parseGB(f.minSizeGB);
  const maxParsed = parseGB(f.maxSizeGB);
  if (minParsed !== undefined) {
    if (Number.isNaN(minParsed)) errors.minSizeGB = t("wishlist.errors.sizeNotNumber");
    else if (minParsed < 0) errors.minSizeGB = t("wishlist.errors.negative");
  }
  if (maxParsed !== undefined) {
    if (Number.isNaN(maxParsed)) errors.maxSizeGB = t("wishlist.errors.sizeNotNumber");
    else if (maxParsed < 0) errors.maxSizeGB = t("wishlist.errors.negative");
  }
  // 0 means "no limit", like empty, on both fields: minimum 5 with maximum 0 is NOT a cross
  // error — it is "no maximum".
  const minGB = minParsed !== undefined && minParsed > 0 ? minParsed : undefined;
  const maxGB = maxParsed !== undefined && maxParsed > 0 ? maxParsed : undefined;
  if (minGB !== undefined && maxGB !== undefined && minGB > maxGB) {
    errors.minSizeGB = t("wishlist.errors.sizeOrder");
  }
  if (minGB !== undefined) criteria.min_size_bytes = Math.round(minGB * GB);
  if (maxGB !== undefined) criteria.max_size_bytes = Math.round(maxGB * GB);

  // "any" is left out of the payload: the server normalises empty to any.
  if (f.audio !== "any") criteria.audio = f.audio;
  if (f.types.length > 0) criteria.types = [...f.types];

  const seedText = f.minSeeders.trim();
  if (seedText !== "") {
    const n = DECIMAL.test(seedText) ? Number(seedText) : NaN;
    if (Number.isNaN(n) || !Number.isFinite(n)) errors.minSeeders = t("wishlist.errors.notNumber");
    else if (!Number.isInteger(n)) errors.minSeeders = t("wishlist.errors.notInteger");
    else if (n < 0) errors.minSeeders = t("wishlist.errors.negative");
    else if (n > 0) criteria.min_seeders = n;
  }

  if (f.allowLowQuality) criteria.allow_low_quality = true;
  if (f.trackerIds.length > 0) criteria.tracker_ids = [...f.trackerIds];
  return { criteria, errors };
}

// The rejection groups, in the order the Control Plane tests them.
const GROUPS = ["tracker", "quality", "resolution", "size", "audio", "type", "seeders"];

function knownReason(t: TFn, item: WishlistItem): string {
  const p = item.last_params ?? {};
  const str = (key: string) => (typeof p[key] === "string" ? (p[key] as string) : "");
  const list = (key: string) => (Array.isArray(p[key]) ? (p[key] as string[]) : []);
  const reason = item.last_reason;
  switch (reason) {
    case "no_release":
    case "no_tracker":
    case "trackers_inactive":
    case "no_node_with_space":
      return t(`wishlist.reason.${reason}`);
    case "no_match": {
      const counts = (p.counts ?? {}) as Record<string, number>;
      // A group this Portal does not know (newer CP) would silently drop releases from the sum.
      if (typeof p.total !== "number" || Object.keys(counts).some((g) => !GROUPS.includes(g))) return "";
      const groups = GROUPS.filter((g) => counts[g] > 0).map((g) => t(`wishlist.group.${g}` as Key, { n: counts[g] }));
      return groups.length ? t("wishlist.reason.no_match", { count: p.total, groups: groups.join("; ") }) : "";
    }
    case "other_version": {
      const versions = list("versions").map((v) => `«${v}»`);
      return versions.length
        ? t("wishlist.reason.otherVersionNamed", { versions: versions.join(", ") })
        : t("wishlist.reason.otherVersion");
    }
    case "grabbed":
      return str("tracker") && str("release") ? t("wishlist.reason.grabbed", { tracker: str("tracker"), release: str("release") }) : "";
    case "already_in_cluster":
      return str("release") ? t("wishlist.reason.already_in_cluster", { release: str("release") }) : "";
    case "no_eligible_node": {
      const nodes = list("nodes");
      return nodes.length
        ? t("wishlist.reason.noEligibleNodeStorage", { nodes: nodes.join(", ") })
        : t("wishlist.reason.noEligibleNode");
    }
    case "trackers_unreachable":
    case "download_failed":
    case "add_failed":
      return str("detail") ? t(`wishlist.reason.${reason}`, { detail: str("detail") }) : "";
    default:
      return "";
  }
}

/**
 * reasonText: why the last check ended as it did, built from last_reason + last_params (ADR-041),
 * with the trackers that did not answer appended. An unknown code, or one without the data its
 * sentence needs, shows last_detail, the English fallback the Control Plane recorded.
 */
export function reasonText(t: TFn, item: WishlistItem): string {
  const text = knownReason(t, item);
  if (!text) return item.last_detail ?? "";
  const unanswered = item.last_params?.unanswered;
  return Array.isArray(unanswered) && unanswered.length
    ? `${text} ${t("wishlist.reason.unanswered", { trackers: unanswered.join(", ") })}`
    : text;
}

const MIN = 60_000;
const HOUR = 60 * MIN;
const DAY = 24 * HOUR;

/**
 * lastCheckText: the last-check line — "Checked 12 min ago — <reason>". Without a check yet it
 * says so. `now` is a parameter so the function stays pure (and the test does not depend on the clock).
 */
export function lastCheckText(t: TFn, item: WishlistItem, now: number): string {
  if (!item.last_checked_at) return t("wishlist.checked.never");
  const at = new Date(item.last_checked_at).getTime();
  if (Number.isNaN(at)) return t("wishlist.checked.never");
  // A browser clock behind the server would give a negative age.
  const age = Math.max(0, now - at);
  let when: string;
  if (age < MIN) when = t("wishlist.checked.now");
  else if (age < HOUR) when = t("wishlist.checked.minutes", { n: Math.floor(age / MIN) });
  else if (age < DAY) when = t("wishlist.checked.hours", { n: Math.floor(age / HOUR) });
  else if (age < 30 * DAY) when = t("wishlist.checked.days", { n: Math.floor(age / DAY) });
  else when = t("wishlist.checked.on", { date: new Date(at).toLocaleDateString(getLang()) });
  const reason = reasonText(t, item);
  return reason ? `${when} — ${reason}` : when;
}

/**
 * parseDefaultCriteria: the wishlist.default_criteria setting is a JSON string also editable as
 * text in Settings — invalid or empty must not break the page, it becomes {}.
 */
export function parseDefaultCriteria(raw: string): WishlistCriteria {
  const t = raw.trim();
  if (!t) return {};
  try {
    const v: unknown = JSON.parse(t);
    if (v && typeof v === "object" && !Array.isArray(v)) return v as WishlistCriteria;
  } catch {
    /* invalid JSON falls back to empty criteria */
  }
  return {};
}

/** fmtReleaseDate: a TMDB date (YYYY-MM-DD) in the reader's format, without a time zone shift. */
export function fmtReleaseDate(iso?: string): string {
  const m = (iso ?? "").match(/^(\d{4})-(\d{2})-(\d{2})/);
  if (!m) return "";
  // new Date("2026-05-01") is midnight UTC and would show the day before west of it; build it in local time.
  return new Date(Number(m[1]), Number(m[2]) - 1, Number(m[3])).toLocaleDateString(getLang());
}

/**
 * yearError: the search year — empty means "no year"; anything else must be 4 digits between 1888
 * (the first film) and the current year + 5 (announced releases). The message goes next to the
 * field and the search does not run with an invalid year. `currentYear` is a parameter so the
 * function stays pure.
 */
export function yearError(t: TFn, text: string, currentYear: number): string {
  const typed = text.trim();
  if (typed === "") return "";
  if (!/^\d{4}$/.test(typed)) return t("wishlist.errors.yearDigits", { year: currentYear });
  const y = Number(typed);
  if (y < 1888 || y > currentYear + 5) return t("wishlist.errors.yearRange", { year: currentYear + 5 });
  return "";
}

// What becomes of an error saving the dialog: 401 logs out (like the other actions of the page);
// 409 wishlist_duplicate in add mode closes the dialog and reloads the list (like addMovie); the rest
// shows inside the dialog, next to the fields — not in a toast that vanishes.
export type DialogSaveFailure = "logout" | "duplicate" | "dialog";
export function dialogSaveFailure(err: unknown, mode: "add" | "edit" | "default"): DialogSaveFailure {
  if (err instanceof ApiError && err.status === 401) return "logout";
  if (mode === "add" && err instanceof ApiError && err.status === 409 && err.code === "wishlist_duplicate") return "duplicate";
  return "dialog";
}

// The page tabs live in the URL (#/wishlist?tab=…) so that deep links and the browser's back
// button work. The hash router returns the whole path; these two functions are the contract between
// it and the page (an unknown value falls back to the default tab, "My list").
export type WishlistTab = "list" | "watched" | "upcoming" | "search";

export function tabFromRoute(route: string): WishlistTab {
  const tab = new URLSearchParams(route.split("?")[1] ?? "").get("tab");
  return tab === "watched" || tab === "upcoming" || tab === "search" ? tab : "list";
}

export function routeForTab(tab: WishlistTab): string {
  return tab === "list" ? "/wishlist" : `/wishlist?tab=${tab}`;
}

// Keyboard and focus of the criteria dialog, pure so that the test needs no DOM (like
// nextOption). The component installs the handler ONCE on mount and reads busy/onCancel by ref: a
// parent re-render (which recreates onCancel) must not steal focus from the field being edited.
type DialogPosition = { inside: boolean; atFirst: boolean; atLast: boolean };

export function dialogKeyHandler(
  live: () => { busy: boolean; onCancel: () => void },
  position: () => DialogPosition,
  focusEdge: (edge: "first" | "last") => void,
): (e: { key: string; shiftKey: boolean; preventDefault: () => void }) => void {
  return (e) => {
    const { busy, onCancel } = live();
    // Esc closes — except while saving, when the answer (or the error) is on its way.
    if (e.key === "Escape") {
      if (!busy) onCancel();
      return;
    }
    if (e.key !== "Tab") return;
    // Tab is trapped in the dialog: from the last back to the first, Shift+Tab from the first to
    // the last; focus that escaped comes back through the nearest edge.
    const p = position();
    let edge: "first" | "last" | null = null;
    if (!p.inside) edge = e.shiftKey ? "last" : "first";
    else if (e.shiftKey && p.atFirst) edge = "last";
    else if (!e.shiftKey && p.atLast) edge = "first";
    if (!edge) return;
    e.preventDefault();
    focusEdge(edge);
  };
}

/** focusDialog: initial focus goes to Cancel; the returned function gives it back to the opener. */
export function focusDialog(cancel: { focus: () => void } | null, opener: { focus: () => void } | null): () => void {
  cancel?.focus();
  return () => opener?.focus();
}
