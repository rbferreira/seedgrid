import { useEffect, useRef, useState } from "react";
import { ApiError, type Tracker, type WishlistCriteria } from "../api";
import { Spinner } from "../actions";
import {
  RESOLUTIONS,
  RELEASE_TYPES,
  formFromCriteria,
  criteriaFromForm,
  dialogKeyHandler,
  focusDialog,
  type CriteriaForm,
  type CriteriaFormErrors,
} from "../lib/wishlist";
import { useT } from "../i18n";

// The controls in the Tab order, in document order; anything with tabindex -1 is left out, so the
// list is what Tab really walks through.
function focusableIn(panel: HTMLElement | null): HTMLElement[] {
  if (!panel) return [];
  return Array.from(panel.querySelectorAll<HTMLElement>("button, input, select, textarea, a[href]")).filter(
    (el) => !el.hasAttribute("disabled") && el.tabIndex >= 0,
  );
}

/**
 * The wishlist criteria editor (ADR-049): one dialog for the three flows — add with criteria, edit
 * an item and the Cluster default. Validation is pure (lib/wishlist) and runs BEFORE sending, with
 * the message next to the field; the server's 400 shows in here, not in a toast that vanishes.
 * Cancel is the initial focus and Esc, like the other dialogs of the Portal.
 */
export function WishlistCriteriaDialog({
  title,
  initial,
  trackers,
  trackersFailed = false,
  defaultMode = false,
  onSave,
  onCancel,
}: {
  title: string;
  initial: WishlistCriteria;
  trackers: Tracker[];
  /** Listing the trackers failed: the editor says so and keeps the ids already chosen. */
  trackersFailed?: boolean;
  /** "Cluster default" mode: says it only applies to the movies added from now on. */
  defaultMode?: boolean;
  onSave: (criteria: WishlistCriteria) => Promise<void>;
  onCancel: () => void;
}) {
  const t = useT();
  const [form, setForm] = useState<CriteriaForm>(() => formFromCriteria(initial));
  const [errors, setErrors] = useState<CriteriaFormErrors>({});
  const [serverError, setServerError] = useState("");
  const [busy, setBusy] = useState(false);
  const cancelRef = useRef<HTMLButtonElement>(null);
  const panelRef = useRef<HTMLDivElement>(null);
  // busy/onCancel by ref: the keyboard handler is installed ONCE on mount and reads the current
  // value. The parent recreates onCancel on every render; depending on it refocused Cancel and stole
  // focus from the field being edited.
  const live = useRef({ busy, onCancel });
  live.current = { busy, onCancel };

  useEffect(() => {
    const restore = focusDialog(cancelRef.current, document.activeElement as HTMLElement | null);
    const onKey = dialogKeyHandler(
      () => live.current,
      () => {
        const els = focusableIn(panelRef.current);
        const i = els.indexOf(document.activeElement as HTMLElement);
        return { inside: i >= 0, atFirst: i === 0, atLast: i === els.length - 1 };
      },
      (edge) => {
        const els = focusableIn(panelRef.current);
        (edge === "first" ? els[0] : els[els.length - 1])?.focus();
      },
    );
    window.addEventListener("keydown", onKey);
    return () => {
      window.removeEventListener("keydown", onKey);
      restore();
    };
  }, []);

  async function save() {
    const { criteria, errors: errs } = criteriaFromForm(t, form);
    setErrors(errs);
    if (Object.keys(errs).length > 0) return;
    setBusy(true);
    setServerError("");
    try {
      await onSave(criteria);
    } catch (err) {
      setServerError(err instanceof ApiError ? err.message : t("wishlist.dialog.saveFailed"));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4 backdrop-blur-sm"
      onClick={() => {
        // While saving, clicking the backdrop does not close: the answer (or the error) is on its way.
        if (!busy) onCancel();
      }}
    >
      <div
        ref={panelRef}
        role="dialog"
        aria-modal="true"
        aria-labelledby="wishlist-criteria-title"
        className="w-full max-w-xl rounded-2xl border border-slate-700 bg-slate-900 p-5 shadow-2xl"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="border-b border-slate-800 pb-3">
          <h2 id="wishlist-criteria-title" className="break-words text-sm font-semibold text-white">
            {title}
          </h2>
        </div>
        {defaultMode && (
          <p className="mt-2 rounded-xl border border-amber-500/30 bg-amber-500/10 px-3 py-2 text-xs text-amber-300">
            {t("wishlist.dialog.defaultNotice")}
          </p>
        )}

        <div className="mt-4 max-h-[65vh] overflow-y-auto pr-1">
          <WishlistCriteriaFields form={form} errors={errors} trackers={trackers} trackersFailed={trackersFailed} onChange={setForm} />
        </div>

        {serverError && (
          <p role="alert" className="mt-3 rounded-lg border border-red-500/30 bg-red-500/10 px-3 py-2 text-xs text-red-400">
            {serverError}
          </p>
        )}

        <div className="mt-5 flex gap-2">
          <button
            ref={cancelRef}
            type="button"
            onClick={onCancel}
            className="flex-1 rounded-full border border-slate-700 px-3 py-2 text-sm text-slate-300 transition hover:bg-slate-800"
          >
            {t("common.cancel")}
          </button>
          <button
            type="button"
            onClick={save}
            disabled={busy}
            className="flex-1 rounded-full border border-transparent bg-emerald-600 px-3 py-2 text-sm font-medium text-[#fff] transition hover:bg-emerald-500 disabled:opacity-40"
          >
            {busy ? (
              <span className="inline-flex items-center gap-2">
                <Spinner /> {t("common.saving")}
              </span>
            ) : (
              t("common.save")
            )}
          </button>
        </div>
      </div>
    </div>
  );
}

/**
 * The editor fields, controlled by whoever mounts them (the dialog above holds the state).
 * Separate so that the test can render a filled form and the field errors without a DOM — the
 * same pattern as the other components of the Portal.
 */
export function WishlistCriteriaFields({
  form,
  errors,
  trackers,
  trackersFailed = false,
  onChange,
}: {
  form: CriteriaForm;
  errors: CriteriaFormErrors;
  trackers: Tracker[];
  trackersFailed?: boolean;
  onChange: (form: CriteriaForm) => void;
}) {
  const t = useT();
  const set = <K extends keyof CriteriaForm>(key: K, value: CriteriaForm[K]) => onChange({ ...form, [key]: value });
  const toggle = (key: "types" | "trackerIds", value: string) => {
    const list = form[key];
    set(key, list.includes(value) ? list.filter((x) => x !== value) : [...list, value]);
  };
  // The error is tied to the field (aria-describedby) so the screen reader announces them together.
  const errProps = (key: keyof CriteriaForm, id: string) =>
    errors[key] ? { "aria-invalid": true as const, "aria-describedby": id } : {};
  const fieldError = (key: keyof CriteriaForm, id: string) =>
    errors[key] ? <p id={id} className="mt-1 text-xs text-red-400">{errors[key]}</p> : null;
  const labelCls = "mb-1 block text-sm text-slate-300";

  return (
    <div className="space-y-4">
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <div>
          <label className={labelCls} htmlFor="wl-min-res">{t("wishlist.form.minResolution")}</label>
          <select
            id="wl-min-res"
            value={form.minResolution}
            onChange={(e) => set("minResolution", e.target.value)}
            className="sg-field sg-select w-full"
            {...errProps("minResolution", "wl-min-res-err")}
          >
            <option value="">{t("wishlist.form.anyResolution")}</option>
            {RESOLUTIONS.map((r) => (
              <option key={r} value={r}>{r}</option>
            ))}
          </select>
          {fieldError("minResolution", "wl-min-res-err")}
        </div>
        <div>
          <label className={labelCls} htmlFor="wl-max-res">{t("wishlist.form.maxResolution")}</label>
          <select
            id="wl-max-res"
            value={form.maxResolution}
            onChange={(e) => set("maxResolution", e.target.value)}
            className="sg-field sg-select w-full"
            {...errProps("maxResolution", "wl-max-res-err")}
          >
            <option value="">{t("wishlist.form.anyResolution")}</option>
            {RESOLUTIONS.map((r) => (
              <option key={r} value={r}>{r}</option>
            ))}
          </select>
          {fieldError("maxResolution", "wl-max-res-err")}
        </div>
      </div>

      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <div>
          <label className={labelCls} htmlFor="wl-min-size">{t("wishlist.form.minSize")}</label>
          <input
            id="wl-min-size"
            value={form.minSizeGB}
            onChange={(e) => set("minSizeGB", e.target.value)}
            inputMode="decimal"
            placeholder={t("wishlist.form.noLimit")}
            className="sg-field w-full"
            {...errProps("minSizeGB", "wl-min-size-err")}
          />
          {fieldError("minSizeGB", "wl-min-size-err")}
        </div>
        <div>
          <label className={labelCls} htmlFor="wl-max-size">{t("wishlist.form.maxSize")}</label>
          <input
            id="wl-max-size"
            value={form.maxSizeGB}
            onChange={(e) => set("maxSizeGB", e.target.value)}
            inputMode="decimal"
            placeholder={t("wishlist.form.noLimit")}
            className="sg-field w-full"
            {...errProps("maxSizeGB", "wl-max-size-err")}
          />
          {fieldError("maxSizeGB", "wl-max-size-err")}
        </div>
      </div>

      <div>
        <label className={labelCls} htmlFor="wl-audio">{t("wishlist.audio.label")}</label>
        <select
          id="wl-audio"
          value={form.audio}
          onChange={(e) => set("audio", e.target.value as CriteriaForm["audio"])}
          className="sg-field sg-select w-full"
        >
          <option value="any">{t("wishlist.audio.any")}</option>
          <option value="dubbed">{t("wishlist.audio.dubbed")}</option>
          <option value="subtitled">{t("wishlist.audio.subtitled")}</option>
        </select>
        <p className="mt-1 text-xs text-slate-500">{t("wishlist.audio.help")}</p>
      </div>

      <fieldset className="min-w-0">
        <legend className={labelCls}>{t("wishlist.form.types")}</legend>
        <div className="grid grid-cols-2 gap-2 sm:grid-cols-3">
          {RELEASE_TYPES.map((type) => (
            <label key={type} className="flex items-center gap-2 text-sm text-slate-300">
              <input
                type="checkbox"
                className="sg-check"
                checked={form.types.includes(type)}
                onChange={() => toggle("types", type)}
              />
              {type}
            </label>
          ))}
        </div>
        <p className="mt-1 text-xs text-slate-500">{t("wishlist.form.typesHelp")}</p>
      </fieldset>

      <div>
        <label className={labelCls} htmlFor="wl-seeders">{t("wishlist.form.minSeeders")}</label>
        <input
          id="wl-seeders"
          type="number"
          min={0}
          value={form.minSeeders}
          onChange={(e) => set("minSeeders", e.target.value)}
          placeholder={t("wishlist.form.noMinimum")}
          className="sg-field w-32"
          {...errProps("minSeeders", "wl-seeders-err")}
        />
        {fieldError("minSeeders", "wl-seeders-err")}
      </div>

      <label className="flex items-start gap-2">
        <input
          type="checkbox"
          className="sg-check mt-0.5"
          checked={form.allowLowQuality}
          onChange={(e) => set("allowLowQuality", e.target.checked)}
        />
        <span>
          <span className="block text-sm text-slate-300">
            {t("wishlist.form.lowQuality")}
          </span>
          <span className="mt-0.5 block text-xs text-slate-500">
            {t("wishlist.form.lowQualityHelp")}
          </span>
        </span>
      </label>

      <fieldset className="min-w-0">
        <legend className={labelCls}>{t("wishlist.form.trackers")}</legend>
        {trackersFailed ? (
          <p className="text-xs text-amber-300">
            {t("wishlist.form.trackersFailed")}{" "}
            {t(form.trackerIds.length > 0 ? "wishlist.form.trackersKept" : "wishlist.form.trackersAll")}
          </p>
        ) : trackers.length === 0 ? (
          <p className="text-xs text-slate-500">{t("wishlist.form.noTrackers")}</p>
        ) : (
          <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
            {trackers.map((tr) => (
              <label key={tr.id} className="flex min-w-0 items-center gap-2 text-sm text-slate-300">
                <input
                  type="checkbox"
                  className="sg-check"
                  checked={form.trackerIds.includes(tr.id)}
                  onChange={() => toggle("trackerIds", tr.id)}
                />
                <span className="truncate" title={tr.source || tr.name}>{tr.source || tr.name}</span>
              </label>
            ))}
          </div>
        )}
        {!trackersFailed && (
          <p className="mt-1 text-xs text-slate-500">{t("wishlist.form.noneMeansAll")}</p>
        )}
      </fieldset>
    </div>
  );
}
