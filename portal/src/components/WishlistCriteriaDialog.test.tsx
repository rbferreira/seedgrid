import { beforeEach, describe, expect, it, vi } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import { WishlistCriteriaDialog, WishlistCriteriaFields } from "./WishlistCriteriaDialog";
import { GB, criteriaFromForm, dialogKeyHandler, dialogSaveFailure, focusDialog, formFromCriteria } from "../lib/wishlist";
import { ApiError, type Tracker, type WishlistCriteria } from "../api";
import { descriptionDefault, exampleSite } from "../lib/taxonomy.fixtures";
import { setLang, translate, type TFn } from "../i18n";

// The criteria editor (ADR-049): one dialog to add with criteria, edit an item and the Cluster
// default. Validation is pure (lib/wishlist) and runs before sending; what leaves the form is
// BYTES, never the GB text the operator typed.

const t: TFn = (key, params) => translate("en", key, params);
beforeEach(() => setLang("en"));

const tracker = (id: string, source: string): Tracker => ({
  id,
  name: source,
  host: `${id}.tracker.example`,
  source,
  api_url: `https://${id}.tracker.example`,
  has_api_token: true,
  has_image_host_key: false,
  image_host_key_host: "",
  is_default: false,
  created_at: "2026-10-01T00:00:00Z",
  profile: exampleSite,
  description_default: descriptionDefault,
});
const TRACKERS = [tracker("t1", "FIRST"), tracker("t2", "SECOND")];

const initial: WishlistCriteria = {
  min_resolution: "1080p",
  max_resolution: "2160p",
  min_size_bytes: 2 * GB,
  max_size_bytes: 20 * GB,
  audio: "dubbed",
  types: ["Remux", "WEB-DL"],
  allow_low_quality: true,
  min_seeders: 3,
  tracker_ids: ["t1"],
};

const render = (opts?: { initial?: WishlistCriteria; defaultMode?: boolean; trackers?: Tracker[]; trackersFailed?: boolean }) =>
  renderToStaticMarkup(
    <WishlistCriteriaDialog
      title="Criteria for «Film»"
      initial={opts?.initial ?? {}}
      trackers={opts?.trackers ?? TRACKERS}
      trackersFailed={opts?.trackersFailed}
      defaultMode={opts?.defaultMode}
      onSave={async () => {}}
      onCancel={() => {}}
    />,
  );

describe("WishlistCriteriaDialog", () => {
  it("is a modal dialog labelled by its title, with Cancel and Save", () => {
    const html = render();
    expect(html).toContain('role="dialog"');
    expect(html).toContain('aria-modal="true"');
    expect(html).toContain('aria-labelledby="wishlist-criteria-title"');
    expect(html).toContain("Criteria for «Film»");
    expect(html).toContain(">Cancel<");
    expect(html).toContain(">Save<");
  });

  it("shows the item criteria: resolutions, GB, audio, types, seeders, CAM and trackers", () => {
    const html = render({ initial });
    expect(html).toContain('<option value="1080p" selected="">1080p</option>');
    expect(html).toContain('<option value="2160p" selected="">2160p</option>');
    expect(html).toContain('value="2"'); // minimum in GB, not bytes
    expect(html).toContain('value="20"');
    expect(html).toContain('value="3"'); // seeders
    // 6 types + CAM + 2 trackers = 9 boxes; Remux, WEB-DL, CAM and tracker t1 checked
    expect(html.match(/type="checkbox"/g)?.length).toBe(9);
    expect(html.match(/checked=""/g)?.length).toBe(4);
    expect(html).toContain("FIRST");
    expect(html).toContain("SECOND");
    expect(html).toContain('<label class="mb-1 block text-sm text-slate-300" for="wl-audio">');
    expect(html).toContain('<option value="dubbed" selected="">Dubbed in Brazilian Portuguese</option>');
  });

  it("empty criteria: Any resolution, nothing checked", () => {
    const html = render();
    expect(html.match(/<option value="" selected="">Any<\/option>/g)?.length).toBe(2);
    expect(html.match(/checked=""/g)?.length ?? 0).toBe(0);
    expect(html).toContain("Accept cinema recordings and samples (CAM, TS, sample)");
    expect(html).toContain("None checked = all.");
  });

  it("Cluster default mode says it only applies to the next movies", () => {
    expect(render({ defaultMode: true })).toContain("Applies to the movies added from now on");
    expect(render()).not.toContain("from now on");
  });

  it("without trackers with an API, says so instead of an empty list", () => {
    expect(render({ trackers: [] })).toContain("No tracker with a catalog API registered.");
  });

  it("a failure listing trackers replaces the no-tracker message", () => {
    const html = render({ trackers: [], trackersFailed: true });
    expect(html).toContain("Could not list the trackers.");
    expect(html).not.toContain("No tracker with a catalog API registered.");
  });

  it("accepted types and trackers are fieldsets with a legend", () => {
    const html = render();
    expect(html.match(/<fieldset/g)?.length).toBe(2);
    expect(html).toContain(">Accepted types</legend>");
    expect(html).toContain(">Trackers</legend>");
  });
});

// Initial focus runs ONCE on mount (the effect does not depend on onCancel, which the parent
// recreates on every render) and the cleanup gives focus back to the opener; the keyboard reads
// busy/onCancel by ref. The Portal tests have no DOM, so the semantics live in these pure functions.
describe("WishlistCriteriaDialog keyboard and focus", () => {
  const setup = (busy: boolean) => {
    const onCancel = vi.fn();
    const focusEdge = vi.fn();
    let pos = { inside: true, atFirst: false, atLast: false };
    const handler = dialogKeyHandler(() => ({ busy, onCancel }), () => pos, focusEdge);
    const ev = (key: string, shiftKey = false) => ({ key, shiftKey, preventDefault: vi.fn() });
    return { handler, onCancel, focusEdge, ev, setPos: (p: typeof pos) => (pos = p) };
  };

  it("Esc closes when idle and NOT while saving", () => {
    const idle = setup(false);
    idle.handler(idle.ev("Escape"));
    expect(idle.onCancel).toHaveBeenCalledTimes(1);
    const saving = setup(true);
    saving.handler(saving.ev("Escape"));
    expect(saving.onCancel).not.toHaveBeenCalled();
  });

  it("Tab on the last goes to the first; Shift+Tab on the first goes to the last", () => {
    const s = setup(false);
    s.setPos({ inside: true, atFirst: false, atLast: true });
    const e1 = s.ev("Tab");
    s.handler(e1);
    expect(e1.preventDefault).toHaveBeenCalled();
    expect(s.focusEdge).toHaveBeenCalledWith("first");
    s.setPos({ inside: true, atFirst: true, atLast: false });
    const e2 = s.ev("Tab", true);
    s.handler(e2);
    expect(e2.preventDefault).toHaveBeenCalled();
    expect(s.focusEdge).toHaveBeenCalledWith("last");
  });

  it("Tab in the middle of the dialog is left alone", () => {
    const s = setup(false);
    const e = s.ev("Tab");
    s.handler(e);
    expect(e.preventDefault).not.toHaveBeenCalled();
    expect(s.focusEdge).not.toHaveBeenCalled();
  });

  it("focus that escaped comes back through the nearest edge", () => {
    const s = setup(false);
    s.setPos({ inside: false, atFirst: false, atLast: false });
    s.handler(s.ev("Tab"));
    expect(s.focusEdge).toHaveBeenCalledWith("first");
    s.handler(s.ev("Tab", true));
    expect(s.focusEdge).toHaveBeenCalledWith("last");
  });

  it("other keys do nothing", () => {
    const s = setup(false);
    s.handler(s.ev("Enter"));
    s.handler(s.ev("a"));
    expect(s.onCancel).not.toHaveBeenCalled();
    expect(s.focusEdge).not.toHaveBeenCalled();
  });

  it("initial focus goes to Cancel and cleanup returns it to the opener", () => {
    const cancel = { focus: vi.fn() };
    const opener = { focus: vi.fn() };
    const restore = focusDialog(cancel, opener);
    expect(cancel.focus).toHaveBeenCalledTimes(1);
    expect(opener.focus).not.toHaveBeenCalled();
    restore();
    expect(opener.focus).toHaveBeenCalledTimes(1);
    expect(() => focusDialog(null, null)()).not.toThrow();
  });
});

describe("dialogSaveFailure, what becomes of a save error", () => {
  it("401 logs out in any mode", () => {
    for (const mode of ["add", "edit", "default"] as const) {
      expect(dialogSaveFailure(new ApiError(401, "session expired"), mode)).toBe("logout");
    }
  });

  it("409 wishlist_duplicate in add mode closes the dialog and reloads the list", () => {
    expect(dialogSaveFailure(new ApiError(409, "exists", "wishlist_duplicate"), "add")).toBe("duplicate");
  });

  it("the same 409 on edit/default, and any other error, stays in the dialog", () => {
    expect(dialogSaveFailure(new ApiError(409, "exists", "wishlist_duplicate"), "edit")).toBe("dialog");
    expect(dialogSaveFailure(new ApiError(409, "exists", "wishlist_duplicate"), "default")).toBe("dialog");
    expect(dialogSaveFailure(new ApiError(400, "invalid criteria"), "add")).toBe("dialog");
    expect(dialogSaveFailure(new Error("network"), "add")).toBe("dialog");
  });
});

describe("WishlistCriteriaFields, validation next to the field", () => {
  it("each field shows its own error", () => {
    const form = { ...formFromCriteria({}), minSizeGB: "30", maxSizeGB: "20", minResolution: "2160p", maxResolution: "1080p" };
    const { errors } = criteriaFromForm(t, form);
    const html = renderToStaticMarkup(
      <WishlistCriteriaFields form={form} errors={errors} trackers={TRACKERS} onChange={() => {}} />,
    );
    expect(html.match(/The minimum can&#x27;t be above the maximum/g)?.length).toBe(2);
  });

  it("without errors there is no field message", () => {
    const html = renderToStaticMarkup(
      <WishlistCriteriaFields form={formFromCriteria({})} errors={{}} trackers={TRACKERS} onChange={() => {}} />,
    );
    expect(html).not.toContain("text-red-400");
  });

  it("a field with an error gets aria-invalid and aria-describedby", () => {
    const form = { ...formFromCriteria({}), minSizeGB: "abc" };
    const { errors } = criteriaFromForm(t, form);
    const html = renderToStaticMarkup(
      <WishlistCriteriaFields form={form} errors={errors} trackers={TRACKERS} onChange={() => {}} />,
    );
    expect(html).toContain('aria-invalid="true"');
    expect(html).toContain('aria-describedby="wl-min-size-err"');
    expect(html).toContain('id="wl-min-size-err"');
  });

  it("trackers unavailable: says so and keeps the chosen ids in the payload", () => {
    const form = formFromCriteria({ tracker_ids: ["t1"] });
    const html = renderToStaticMarkup(
      <WishlistCriteriaFields form={form} errors={{}} trackers={[]} trackersFailed onChange={() => {}} />,
    );
    expect(html).toContain("Could not list the trackers.");
    expect(html).toContain("The trackers already chosen are kept when you save.");
    expect(html).not.toContain("No tracker with a catalog API registered.");
    const { criteria, errors } = criteriaFromForm(t, form);
    expect(errors).toEqual({});
    expect(criteria.tracker_ids).toEqual(["t1"]);
  });

  it("trackers unavailable and none chosen: saving keeps all the Cluster trackers", () => {
    const html = renderToStaticMarkup(
      <WishlistCriteriaFields form={formFromCriteria({})} errors={{}} trackers={[]} trackersFailed onChange={() => {}} />,
    );
    expect(html).toContain("Saving keeps all the Cluster&#x27;s trackers.");
  });
});

describe("WishlistCriteriaDialog, the payload that leaves", () => {
  it("is filled in GB (comma or dot) and sends bytes in base 1024", () => {
    const form = { ...formFromCriteria({}), minSizeGB: "1,5", maxSizeGB: "20.5", minResolution: "1080p", audio: "dubbed" as const };
    const { criteria, errors } = criteriaFromForm(t, form);
    expect(errors).toEqual({});
    expect(criteria.min_size_bytes).toBe(Math.round(1.5 * GB));
    expect(criteria.max_size_bytes).toBe(Math.round(20.5 * GB));
    expect(criteria.min_resolution).toBe("1080p");
    expect(criteria.audio).toBe("dubbed");
  });

  it("round trip: saving without touching returns the same criteria", () => {
    const { criteria, errors } = criteriaFromForm(t, formFromCriteria(initial));
    expect(errors).toEqual({});
    expect(criteria).toEqual(initial);
  });

  it("an invalid form leaves the error on the field", () => {
    const { errors } = criteriaFromForm(t, { ...formFromCriteria({}), minSizeGB: "30", maxSizeGB: "20" });
    expect(errors.minSizeGB).toBe("The minimum can't be above the maximum");
  });
});
