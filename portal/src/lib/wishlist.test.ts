import { afterEach, beforeEach, describe, expect, it } from "vitest";
import {
  GB,
  bytesToGBText,
  criteriaChips,
  criteriaFromForm,
  fmtReleaseDate,
  formFromCriteria,
  lastCheckText,
  parseDefaultCriteria,
  reasonText,
  routeForTab,
  statusLabel,
  statusTone,
  tabFromRoute,
  yearError,
  type CriteriaForm,
} from "./wishlist";
import type { WishlistCriteria, WishlistItem } from "../api";
import { LANGS, setLang, translate, type Lang, type TFn } from "../i18n";
import { messageText } from "./messages";

const tIn = (lang: Lang): TFn => (key, params) => translate(lang, key, params);
const t = tIn("en");

beforeEach(() => setLang("en"));
afterEach(() => setLang("en"));

const item = (over: Partial<WishlistItem> = {}): WishlistItem => ({
  id: "w1",
  media_type: "movie",
  tmdb_id: 1,
  title: "Movie",
  status: "WAITING",
  watch_releases: false,
  criteria: {},
  created_at: "2026-11-01T00:00:00Z",
  updated_at: "2026-11-01T00:00:00Z",
  ...over,
});

describe("criteriaChips", () => {
  it("empty criteria and explicit zeros summarise as any release", () => {
    expect(criteriaChips(t, {})).toEqual(["Any release"]);
    expect(criteriaChips(t, { min_size_bytes: 0, max_size_bytes: 0, min_seeders: 0, audio: "any", types: [], tracker_ids: [] })).toEqual([
      "Any release",
    ]);
  });

  it("resolution range: both, only minimum, only maximum, equal", () => {
    expect(criteriaChips(t, { min_resolution: "1080p", max_resolution: "2160p" })).toEqual(["1080p–2160p"]);
    expect(criteriaChips(t, { min_resolution: "720p" })).toEqual(["≥ 720p"]);
    expect(criteriaChips(t, { max_resolution: "1080p" })).toEqual(["≤ 1080p"]);
    expect(criteriaChips(t, { min_resolution: "1080p", max_resolution: "1080p" })).toEqual(["1080p"]);
  });

  it("size range in GB", () => {
    expect(criteriaChips(t, { min_size_bytes: 2 * GB, max_size_bytes: 20 * GB })).toEqual(["2–20 GB"]);
    expect(criteriaChips(t, { min_size_bytes: 4 * GB })).toEqual(["≥ 4 GB"]);
    expect(criteriaChips(t, { max_size_bytes: 1.5 * GB })).toEqual(["up to 1.5 GB"]);
  });

  it("audio, types, seeders and CAM become chips; 'any' does not", () => {
    expect(criteriaChips(t, { audio: "dubbed" })).toEqual(["Dubbed in Brazilian Portuguese"]);
    expect(criteriaChips(t, { audio: "subtitled" })).toEqual(["Subtitled in Brazilian Portuguese"]);
    expect(criteriaChips(t, { types: ["Remux", "WEB-DL"] })).toEqual(["Remux", "WEB-DL"]);
    expect(criteriaChips(t, { min_seeders: 1 })).toEqual(["≥ 1 seeder"]);
    expect(criteriaChips(t, { min_seeders: 3 })).toEqual(["≥ 3 seeders"]);
    expect(criteriaChips(t, { allow_low_quality: true })).toEqual(["CAM accepted"]);
  });
});

describe("statusLabel and statusTone", () => {
  it("the four statuses have a label in both languages and their own tone", () => {
    const all = ["WAITING", "GRABBED", "WATCHING", "CANCELLED"] as const;
    expect(all.map((s) => statusLabel(t, s))).toEqual(["Waiting", "Downloaded", "Watching", "Cancelled"]);
    for (const s of all) expect(statusLabel(tIn("pt-BR"), s)).not.toBe(statusLabel(t, s));
    expect(new Set(all.map(statusTone)).size).toBe(4);
  });
});

describe("formFromCriteria / criteriaFromForm round trip", () => {
  const full: WishlistCriteria = {
    min_resolution: "1080p",
    max_resolution: "2160p",
    min_size_bytes: 2 * GB,
    max_size_bytes: 20 * GB,
    audio: "dubbed",
    types: ["Remux", "WEB-DL"],
    allow_low_quality: true,
    min_seeders: 3,
    tracker_ids: ["t1", "t2"],
  };
  const base = () => formFromCriteria({});

  it("payload to form to payload gives the same", () => {
    const form = formFromCriteria(full);
    expect([form.minSizeGB, form.maxSizeGB, form.minSeeders]).toEqual(["2", "20", "3"]);
    expect(criteriaFromForm(t, form)).toEqual({ criteria: full, errors: {} });
    expect(criteriaFromForm(t, base())).toEqual({ criteria: {}, errors: {} });
  });

  it("bytes to GB text without trailing zeros, and small limits survive", () => {
    expect([bytesToGBText(20 * GB), bytesToGBText(1.5 * GB), bytesToGBText(0), bytesToGBText()]).toEqual(["20", "1.5", "", ""]);
    expect(bytesToGBText(1024 ** 2)).toBe("0.0009766");
    expect(bytesToGBText(4 * 1024 ** 2)).toBe("0.003906");
    expect(criteriaChips(t, { min_size_bytes: 1024 ** 2 })).toEqual(["≥ 0.0009766 GB"]);
    expect(criteriaFromForm(t, formFromCriteria({ min_size_bytes: 1024 ** 2 })).criteria.min_size_bytes).toBeGreaterThan(0);
  });

  it("takes comma or dot; 'any', empty lists and zeros are left out", () => {
    const { criteria } = criteriaFromForm(t, { ...base(), minSizeGB: "1,5", maxSizeGB: "20.5" });
    expect([criteria.min_size_bytes, criteria.max_size_bytes]).toEqual([Math.round(1.5 * GB), Math.round(20.5 * GB)]);
    const zeros: CriteriaForm = { ...base(), audio: "any", minSeeders: "0", minSizeGB: "0", maxSizeGB: "0" };
    expect(criteriaFromForm(t, zeros)).toEqual({ criteria: {}, errors: {} });
  });

  it("errors stay on their own field", () => {
    expect(criteriaFromForm(t, { ...base(), minSizeGB: "30", maxSizeGB: "20" }).errors).toEqual({
      minSizeGB: "The minimum can't be above the maximum",
    });
    expect(criteriaFromForm(t, { ...base(), minResolution: "2160p", maxResolution: "1080p" }).errors.minResolution).toBeDefined();
    expect(criteriaFromForm(t, { ...base(), minSizeGB: "-1", maxSizeGB: "abc", minSeeders: "-2" }).errors).toEqual({
      minSizeGB: "Can't be negative",
      maxSizeGB: "Enter a number in GB",
      minSeeders: "Can't be negative",
    });
    expect(criteriaFromForm(t, { ...base(), minSeeders: "1.5" }).errors.minSeeders).toBe("Use a whole number");
    expect(criteriaFromForm(t, { ...base(), minSeeders: "many" }).errors.minSeeders).toBe("Enter a number");
  });

  it("Infinity, huge numbers, hex and scientific notation are refused", () => {
    for (const text of ["Infinity", "-Infinity", "1e500", "0x10", "1e3", "9".repeat(400)]) {
      const { criteria, errors } = criteriaFromForm(t, { ...base(), minSizeGB: text });
      expect(errors.minSizeGB).toBe("Enter a number in GB");
      expect(criteria.min_size_bytes).toBeUndefined();
    }
  });

  it("zero is no limit on both fields: minimum 5 with maximum 0 is not a cross error", () => {
    const { criteria, errors } = criteriaFromForm(t, { ...base(), minSizeGB: "5", maxSizeGB: "0" });
    expect(errors).toEqual({});
    expect(criteria).toEqual({ min_size_bytes: 5 * GB });
  });
});

describe("yearError", () => {
  it("empty is no year; 4 digits between 1888 and the current year + 5 pass", () => {
    for (const ok of ["", "   ", "2026", "1888", "2031"]) expect(yearError(t, ok, 2026)).toBe("");
    for (const bad of ["abc", "26", "-1", "20266", "20.6"]) expect(yearError(t, bad, 2026)).toBe("Use 4 digits (e.g. 2026)");
    expect(yearError(t, "1887", 2026)).toContain("1888");
    expect(yearError(t, "2032", 2026)).toContain("2031");
  });
});

describe("reasonText: why it was not downloaded", () => {
  const why = (lang: Lang, last_reason: string, last_params?: Record<string, unknown>) =>
    reasonText(tIn(lang), item({ last_reason, last_params, last_detail: "fallback" }));

  it("every known reason has a sentence of its own in both languages", () => {
    const cases: [string, Record<string, unknown>?][] = [
      ["no_release"],
      ["no_match", { total: 2, counts: { size: 2 } }],
      ["other_version", { versions: ["A.1080p"] }],
      ["grabbed", { tracker: "tracker.example", release: "R" }],
      ["already_in_cluster", { release: "R" }],
      ["no_tracker"],
      ["trackers_inactive"],
      ["trackers_unreachable", { detail: "timeout" }],
      ["no_eligible_node", { nodes: ["n1"] }],
      ["no_node_with_space"],
      ["download_failed", { detail: "denied" }],
      ["add_failed", { detail: "boom" }],
    ];
    for (const [reason, params] of cases) {
      const [en, pt] = [why("en", reason, params), why("pt-BR", reason, params)];
      for (const text of [en, pt]) {
        expect(text, reason).not.toBe("fallback");
        expect(text, reason).not.toMatch(/[{}]|undefined/);
      }
      expect(pt, reason).not.toBe(en);
    }
  });

  it("no_match: plural total and the groups in the order the server tests them", () => {
    expect(why("en", "no_match", { total: 1, counts: { seeders: 1 } })).toBe(
      "1 release in the catalog, none matches: 1 below the minimum seeders",
    );
    expect(why("en", "no_match", { total: 3, counts: { audio: 1, size: 2 } })).toBe(
      "3 releases in the catalog, none matches: 2 with size out of range; 1 without the requested audio",
    );
    const pt = tIn("pt-BR");
    expect(why("pt-BR", "no_match", { total: 3, counts: { audio: 1, size: 2 } })).toBe(
      pt("wishlist.reason.no_match", {
        count: 3,
        groups: `${pt("wishlist.group.size", { n: 2 })}; ${pt("wishlist.group.audio", { n: 1 })}`,
      }),
    );
    expect(why("pt-BR", "no_match", { total: 1, counts: { size: 1 } })).toContain("1 release ");
    expect(why("pt-BR", "no_match", { total: 2, counts: { size: 2 } })).toContain("2 releases ");
  });

  it("other versions and storage-blocked nodes may be empty", () => {
    expect(why("en", "other_version", { versions: [] })).toBe("the Cluster already has another version of this movie");
    expect(why("en", "other_version", { versions: ["A", "B"] })).toContain("«A», «B»");
    expect(why("en", "no_eligible_node", { nodes: [] })).toBe("no eligible Seed Node at the moment");
    expect(why("en", "no_eligible_node", { nodes: ["n1", "n2"] })).toContain("storage failing on n1, n2");
  });

  it("appends the trackers that did not answer", () => {
    for (const lang of LANGS) {
      expect(why(lang, "no_release", { unanswered: ["A", "B"] })).toContain(
        tIn(lang)("wishlist.reason.unanswered", { trackers: "A, B" }),
      );
    }
  });

  it("unknown code, unknown group or missing data falls back to last_detail", () => {
    expect(why("en", "new_code", { unanswered: ["A"] })).toBe("fallback");
    expect(why("en", "no_match", { total: 1, counts: { new_group: 1 } })).toBe("fallback");
    expect(why("en", "grabbed")).toBe("fallback");
    expect(why("en", "add_failed", {})).toBe("fallback");
    expect(reasonText(t, item({ last_detail: "old record" }))).toBe("old record");
    expect(reasonText(t, item())).toBe("");
  });
});

describe("the refusal activity", () => {
  const detail = {
    movie: "Movie (2026)",
    trackers: ["A", "B"],
    release: "R",
    size_bytes: 3 * 1024 ** 3,
    reason_code: "size_above",
    max_bytes: 2 * 1024 ** 3,
    others: 2,
  };
  const say = (lang: Lang, over: Record<string, unknown> = {}) => {
    setLang(lang);
    return messageText("activity", "wishlist_refused", { ...detail, ...over }, "stored");
  };

  it("builds the sentence from reason_code, sizes through the byte formatter", () => {
    expect(say("en")).toBe(
      "Wishlist: «Movie (2026)» is out on A, B, but was not downloaded: size 3.00 GB above the maximum 2.00 GB (and 2 more outside the criteria)",
    );
    for (const part of ["3.00 GB", "2.00 GB", "A, B", translate("pt-BR", "wishlist.activity.more", { count: 2 })]) {
      expect(say("pt-BR")).toContain(part);
    }
    expect(say("pt-BR")).not.toBe(say("en"));
  });

  it("no tracker and no other release leave no dangling text; one other is singular", () => {
    expect(say("en", { trackers: [], others: 0 })).toBe(
      "Wishlist: «Movie (2026)» is out, but was not downloaded: size 3.00 GB above the maximum 2.00 GB",
    );
    expect(say("en", { others: 1 })).toContain("(and 1 more outside the criteria)");
  });

  it("an unknown reason or a missing param shows the stored message", () => {
    expect(say("en", { reason_code: "new_code" })).toBe("stored");
    expect(say("en", { max_bytes: undefined })).toBe("stored");
  });

  it("new releases are plural and name the trackers", () => {
    const p = { movie: "M", count: 4, trackers: ["A"] };
    expect(messageText("activity", "wishlist_new_releases", p, "x")).toBe("4 new releases of «M» on A");
  });
});

describe("lastCheckText", () => {
  const now = new Date("2026-11-30T12:00:00Z").getTime();
  const at = (last_checked_at?: string, over: Partial<WishlistItem> = {}) => lastCheckText(t, item({ last_checked_at, ...over }), now);

  it("without a check, or with an invalid date, says so", () => {
    expect(at()).toBe("Not checked yet");
    expect(at("junk")).toBe("Not checked yet");
  });

  it("age and reason", () => {
    expect(at("2026-11-30T11:48:00Z", { last_reason: "no_release" })).toBe(
      "Checked 12 min ago — no release of this movie in the trackers' catalog",
    );
    expect(at("2026-11-30T11:59:30Z")).toBe("Checked just now");
    expect(at("2026-11-30T09:00:00Z")).toBe("Checked 3 h ago");
    expect(at("2026-11-28T12:00:00Z")).toBe("Checked 2 d ago");
    expect(at("2026-09-01T12:00:00Z")).toBe("Checked on 9/1/2026");
    expect(at("2026-11-30T12:05:00Z")).toBe("Checked just now"); // browser clock behind the server
  });
});

describe("parseDefaultCriteria", () => {
  it("valid JSON objects become criteria; anything else is {}", () => {
    expect(parseDefaultCriteria('{"audio":"dubbed"}')).toEqual({ audio: "dubbed" });
    for (const raw of ["", "   ", "{", "not json", "[]", "null", "42", '"text"']) expect(parseDefaultCriteria(raw)).toEqual({});
  });
});

describe("fmtReleaseDate", () => {
  it("follows the language and does not slip a day with the time zone", () => {
    expect(fmtReleaseDate("2026-05-01")).toBe("5/1/2026");
    setLang("pt-BR");
    expect(fmtReleaseDate("2026-05-01")).toBe("01/05/2026");
    expect([fmtReleaseDate(), fmtReleaseDate(""), fmtReleaseDate("May 2026")]).toEqual(["", "", ""]);
  });
});

describe("tabs in the URL", () => {
  it("reads the tab from the query; unknown or missing is the list", () => {
    expect(tabFromRoute("/wishlist")).toBe("list");
    expect(tabFromRoute("/wishlist?tab=other")).toBe("list");
    expect(tabFromRoute("/wishlist?x=1")).toBe("list");
    expect(routeForTab("list")).toBe("/wishlist");
    expect(routeForTab("search")).toBe("/wishlist?tab=search");
    for (const tab of ["list", "watched", "upcoming", "search"] as const) expect(tabFromRoute(routeForTab(tab))).toBe(tab);
  });
});
