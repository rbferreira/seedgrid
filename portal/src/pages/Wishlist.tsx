import { useCallback, useEffect, useRef, useState, type Dispatch, type ReactNode, type SetStateAction } from "react";
import {
  ApiError,
  addWishlistItem,
  deleteWishlistItem,
  getSettings,
  getTrackers,
  getWishlist,
  getWishlistNowPlaying,
  getWishlistUpcoming,
  searchWishlistMovies,
  updateSetting,
  updateWishlistItem,
  type Tracker,
  type WishlistCriteria,
  type WishlistItem,
  type WishlistMovie,
  type WishlistPage,
  type WishlistStatus,
} from "../api";
import { fmtBytes } from "../components/ui";
import { Spinner, toast } from "../actions";
import { askConfirm } from "../components/ConfirmDialog";
import { PillSwitch } from "../components/PillSwitch";
import { WishlistCriteriaDialog } from "../components/WishlistCriteriaDialog";
import { navigate, useRoute } from "../router";
import {
  criteriaChips,
  dialogSaveFailure,
  fmtReleaseDate,
  lastCheckText,
  parseDefaultCriteria,
  routeForTab,
  statusLabel,
  statusTone,
  tabFromRoute,
  yearError,
  type WishlistTab,
} from "../lib/wishlist";
import { getLang, rich, translate, useT, type Key, type TFn } from "../i18n";

// Wishlist (ADR-049): the Cluster waits for the movie and downloads it when a release that meets
// the criteria shows up. Four tabs — My list, Watched, Upcoming and Search — with the tab in the URL
// (#/wishlist?tab=…) so that deep links and the browser's back button work. There is ONE list only
// (GET /wishlist): the tabs slice it and the badges of the TMDB grid come from the same state, so
// adding/editing/removing shows everywhere without reloading the page.

const TABS: { value: WishlistTab; key: Key }[] = [
  { value: "list", key: "wishlist.tabs.list" },
  { value: "watched", key: "wishlist.tabs.watched" },
  { value: "upcoming", key: "wishlist.tabs.upcoming" },
  { value: "search", key: "wishlist.tabs.search" },
];

const FILTERS: { value: "" | WishlistStatus; key: Key }[] = [
  { value: "", key: "wishlist.filters.all" },
  { value: "WAITING", key: "wishlist.status.WAITING" },
  { value: "GRABBED", key: "wishlist.status.GRABBED" },
  { value: "CANCELLED", key: "wishlist.status.CANCELLED" },
];

// For the callbacks: useT returns a new function on every render, so a callback that depended on it
// would be recreated each time and re-run the effects that load the data.
const tr: TFn = (key, params) => translate(getLang(), key, params);

// Generic chip, same look as Explore.
function Chip({ children, tone, title }: { children: ReactNode; tone?: string; title?: string }) {
  return (
    <span
      title={title}
      className={
        "inline-flex shrink-0 items-center gap-1 rounded-full px-2.5 py-1 text-xs font-medium ring-1 ring-inset " +
        (tone ?? "bg-slate-800 text-slate-300 ring-slate-700")
      }
    >
      {children}
    </span>
  );
}

// WatchSwitch: the "tell me about other releases" switch. A role="switch" button with the sliding
// capsule of the PillSwitch — the text is the label, the state goes in aria-checked. `locked` blocks
// the change the server would refuse (a cancelled item is not watched) and the title says why.
function WatchSwitch({
  on,
  busy,
  locked,
  lockReason,
  onChange,
}: {
  on: boolean;
  busy: boolean;
  locked?: string;
  lockReason?: string;
  onChange: (v: boolean) => void;
}) {
  const t = useT();
  return (
    <button
      type="button"
      role="switch"
      aria-checked={on}
      disabled={busy || !!locked}
      title={locked ? lockReason : t("wishlist.card.watch")}
      onClick={() => onChange(!on)}
      className="flex items-center gap-2 rounded-full text-xs text-slate-400 transition hover:text-slate-200 focus-visible:ring-2 focus-visible:ring-emerald-500/50 focus-visible:ring-offset-2 focus-visible:ring-offset-slate-900 disabled:cursor-not-allowed disabled:opacity-50"
    >
      <span
        aria-hidden="true"
        className={
          "relative inline-flex h-5 w-9 shrink-0 items-center rounded-full border transition-colors duration-200 " +
          (on ? "border-emerald-500/40 bg-emerald-600" : "border-slate-700 bg-slate-950")
        }
      >
        <span
          className={
            "absolute left-0.5 h-3.5 w-3.5 rounded-full bg-[#fff] shadow-sm transition-transform duration-200 " +
            (on ? "translate-x-4" : "translate-x-0")
          }
        />
      </span>
      {t("wishlist.card.watch")}
    </button>
  );
}

// TmdbDisabledNotice: without the TMDB key (503 tmdb_disabled) there is no discovery — say where to
// register it instead of a generic error. My list and Watched keep working.
export function TmdbDisabledNotice({ canConfigure }: { canConfigure: boolean }) {
  const t = useT();
  return (
    <div className="max-w-2xl rounded-2xl border border-amber-500/30 bg-amber-500/10 p-6 text-sm text-amber-300">
      <p className="font-medium">{t("wishlist.tmdb.title")}</p>
      <p className="mt-1 leading-relaxed">
        {t("wishlist.tmdb.needsKey")}{" "}
        {canConfigure
          ? rich(t("wishlist.tmdb.register"), {
              link: (
                <a href="#/settings" className="underline hover:text-amber-200">
                  {t("wishlist.tmdb.link")}
                </a>
              ),
            })
          : t("wishlist.tmdb.askAdmin")}{" "}
        {t("wishlist.tmdb.rest")}
      </p>
    </div>
  );
}

function ErrorBanner({ message, onRetry, busy = false }: { message: string; onRetry: () => void; busy?: boolean }) {
  const t = useT();
  return (
    <div className="flex flex-wrap items-center gap-3 rounded-lg border border-red-500/30 bg-red-500/10 px-4 py-2 text-sm text-red-400">
      <span>{message}</span>
      <button
        type="button"
        onClick={onRetry}
        disabled={busy}
        className="rounded-full border border-red-500/30 px-3 py-1 text-xs transition hover:bg-red-500/10 disabled:opacity-40"
      >
        {t("wishlist.retry")}
      </button>
    </div>
  );
}

// Skeletons with the footprint of the real cards — no "jump" in the transition (Explore).
function SkeletonItemCard() {
  return (
    <li className="flex gap-4 rounded-2xl border border-slate-800 bg-slate-900/60 p-4">
      <div className="h-[112px] w-[80px] shrink-0 animate-pulse rounded-lg bg-slate-800/70" />
      <div className="flex min-w-0 flex-1 flex-col gap-2">
        <div className="h-5 w-1/3 animate-pulse rounded bg-slate-800/70" />
        <div className="flex gap-2">
          <div className="h-6 w-20 animate-pulse rounded-full bg-slate-800/70" />
          <div className="h-6 w-16 animate-pulse rounded-full bg-slate-800/70" />
        </div>
        <div className="h-4 w-2/3 animate-pulse rounded bg-slate-800/70" />
        <div className="mt-auto flex gap-2 pt-1">
          <div className="h-6 w-24 animate-pulse rounded-full bg-slate-800/70" />
          <div className="h-6 w-40 animate-pulse rounded-full bg-slate-800/70" />
          <div className="h-6 w-16 animate-pulse rounded-full bg-slate-800/70" />
        </div>
      </div>
    </li>
  );
}

function SkeletonMovieCard() {
  return (
    <li className="overflow-hidden rounded-2xl border border-slate-800 bg-slate-900/60">
      <div className="aspect-[2/3] w-full animate-pulse bg-slate-800/70" />
      <div className="flex flex-col gap-1 p-3">
        <div className="h-5 w-3/4 animate-pulse rounded bg-slate-800/70" />
        <div className="h-4 w-1/2 animate-pulse rounded bg-slate-800/70" />
        <div className="h-10 w-full animate-pulse rounded bg-slate-800/70" />
        <div className="mt-auto flex flex-col gap-1.5 pt-2">
          <div className="h-7 w-full animate-pulse rounded-full bg-slate-800/70" />
          <div className="h-7 w-full animate-pulse rounded-full bg-slate-800/70" />
        </div>
      </div>
    </li>
  );
}

const EMPTY_CARD = "rounded-2xl border border-slate-800 bg-slate-900/60 px-4 py-10 text-center text-sm text-slate-500";

const ACTION_BTN =
  "rounded-full border border-slate-700 px-3 py-1 text-xs text-slate-300 transition hover:bg-slate-800 disabled:opacity-40";

/**
 * WishlistItemCard: one row of the list — small poster on the left, sheet on the right (title+year,
 * status badge, criteria chips, last check) and the actions. The gate is per button
 * (docs/11 - Portal.md §13.1): without wishlist:write the data stays, the controls go.
 * `highlightWatch` is the Watched tab, where the notice is what stands out.
 */
export function WishlistItemCard({
  item,
  canWrite,
  busy,
  now,
  highlightWatch = false,
  onEdit,
  onToggleWatch,
  onCancel,
  onReactivate,
  onSearchAgain,
  onRemove,
}: {
  item: WishlistItem;
  canWrite: boolean;
  busy: boolean;
  now: number;
  highlightWatch?: boolean;
  onEdit: () => void;
  onToggleWatch: (v: boolean) => void;
  onCancel: () => void;
  onReactivate: () => void;
  onSearchAgain: () => void;
  onRemove: () => void;
}) {
  const t = useT();
  const grabbed = item.status === "GRABBED";
  const cancelled = item.status === "CANCELLED";
  // A poster that fails to load falls to the same "no poster" mark; keeping the failed URL (not a
  // boolean) lets the image come back if the URL changes.
  const [failedPoster, setFailedPoster] = useState("");
  // A WATCHING item is always watched (the server forces watch=true); turning its notice off means
  // cancelling it — the parent handles that with a confirmation, not with a toggle that doesn't stick.
  const watchLock = cancelled ? t("wishlist.card.watchLocked") : undefined;
  return (
    <li
      className={
        "flex gap-4 overflow-hidden rounded-2xl border bg-slate-900/60 p-4 transition hover:border-slate-700 " +
        (highlightWatch && item.watch_releases
          ? "border-blue-500/20"
          : grabbed
            ? "border-emerald-500/20"
            : "border-slate-800")
      }
    >
      <div className="h-[112px] w-[80px] shrink-0 overflow-hidden rounded-lg bg-slate-950 ring-1 ring-slate-800">
        {item.poster_url && failedPoster !== item.poster_url ? (
          <img
            src={item.poster_url}
            alt=""
            loading="lazy"
            className="h-full w-full object-cover"
            onError={() => setFailedPoster(item.poster_url ?? "")}
          />
        ) : (
          <div className="flex h-full w-full items-center justify-center text-slate-600">
            <span className="text-3xl" aria-hidden>
              🎬
            </span>
          </div>
        )}
      </div>

      <div className="flex min-w-0 flex-1 flex-col gap-2">
        <div className="flex items-start justify-between gap-3">
          <div className="min-w-0">
            <div className="flex items-center gap-2">
              <h3 className="truncate text-base font-semibold text-white" title={item.title}>
                {item.title}
              </h3>
              {(item.year ?? 0) > 0 && <span className="shrink-0 text-sm text-slate-500">{item.year}</span>}
            </div>
            {item.original_title && item.original_title !== item.title && (
              <div className="truncate text-xs text-slate-500" title={item.original_title}>
                {item.original_title}
              </div>
            )}
          </div>
          <span
            className={
              "inline-flex shrink-0 rounded-full px-2.5 py-1 text-xs font-medium ring-1 ring-inset " +
              statusTone(item.status)
            }
          >
            {statusLabel(t, item.status)}
          </span>
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          {criteriaChips(t, item.criteria).map((c) => (
            <Chip key={c}>{c}</Chip>
          ))}
        </div>

        {highlightWatch && item.watch_releases && (
          <div className="text-xs font-medium text-blue-400">🔔 {t("wishlist.card.watching")}</div>
        )}

        {grabbed && (
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-slate-500">
            <span className="min-w-0 flex-1 truncate font-mono text-slate-300" title={item.grabbed_release_name}>
              {item.grabbed_release_name}
            </span>
            {!!item.grabbed_size_bytes && (
              <span className="font-medium text-slate-300">{fmtBytes(item.grabbed_size_bytes)}</span>
            )}
            {item.torrent_id && (
              <a href={`#/torrents/${item.torrent_id}`} className="shrink-0 text-emerald-400 hover:underline">
                {t("wishlist.card.viewTorrent")} ↗
              </a>
            )}
          </div>
        )}

        <p className="text-xs text-slate-500">{lastCheckText(t, item, now)}</p>

        {canWrite && (
          <div className="mt-auto flex flex-wrap items-center gap-2 pt-1">
            <button type="button" onClick={onEdit} disabled={busy} className={ACTION_BTN}>
              {t("wishlist.card.edit")}
            </button>
            <WatchSwitch on={item.watch_releases} busy={busy} locked={watchLock} lockReason={watchLock} onChange={onToggleWatch} />
            {cancelled ? (
              <button type="button" onClick={onReactivate} disabled={busy} className={ACTION_BTN}>
                {t("wishlist.card.reactivate")}
              </button>
            ) : (
              <button type="button" onClick={onCancel} disabled={busy} className={ACTION_BTN}>
                {t("wishlist.card.cancel")}
              </button>
            )}
            {grabbed && (
              <button type="button" onClick={onSearchAgain} disabled={busy} className={ACTION_BTN}>
                {t("wishlist.card.searchAgain")}
              </button>
            )}
            <button type="button" onClick={onRemove} disabled={busy} className={ACTION_BTN + " hover:text-red-400"}>
              {t("wishlist.card.remove")}
            </button>
            {busy && <Spinner />}
          </div>
        )}
      </div>
    </li>
  );
}

/**
 * WishlistMovieCard: the vertical card of the TMDB grid (Upcoming / Search) — fixed 2:3 poster with
 * object-cover, title, year and release date. `entry` is the list item for this movie (crossed with
 * the page state, not only the snapshot that came with the query): when listed, the status badge
 * replaces the buttons.
 */
export function WishlistMovieCard({
  movie,
  entry,
  canWrite,
  busy,
  onAdd,
  onAddWithCriteria,
}: {
  movie: WishlistMovie;
  entry: { status: WishlistStatus; watch_releases: boolean } | null;
  canWrite: boolean;
  busy: boolean;
  onAdd: () => void;
  onAddWithCriteria: () => void;
}) {
  const t = useT();
  const release = fmtReleaseDate(movie.release_date);
  const [failedPoster, setFailedPoster] = useState("");
  const meta = [movie.year > 0 ? String(movie.year) : "", release].filter(Boolean).join(" · ");
  return (
    <li className="flex flex-col overflow-hidden rounded-2xl border border-slate-800 bg-slate-900/60 transition hover:border-slate-700">
      <div className="aspect-[2/3] w-full overflow-hidden bg-slate-950 ring-1 ring-inset ring-slate-800">
        {movie.poster_url && failedPoster !== movie.poster_url ? (
          <img
            src={movie.poster_url}
            alt=""
            loading="lazy"
            className="h-full w-full object-cover"
            onError={() => setFailedPoster(movie.poster_url)}
          />
        ) : (
          <div className="flex h-full w-full flex-col items-center justify-center gap-1 text-slate-600">
            <span className="text-5xl" aria-hidden>
              🎬
            </span>
            <span className="text-[11px] uppercase tracking-widest">{t("wishlist.movie.noPoster")}</span>
          </div>
        )}
      </div>
      <div className="flex min-w-0 flex-1 flex-col gap-1 p-3">
        <h3 className="truncate text-sm font-semibold text-white" title={movie.title}>
          {movie.title}
        </h3>
        <div className="truncate text-xs text-slate-500" title={meta}>
          {meta}
        </div>
        {movie.overview && (
          <p
            className="text-xs leading-relaxed text-slate-400 [display:-webkit-box] [-webkit-box-orient:vertical] [-webkit-line-clamp:2] overflow-hidden"
            title={movie.overview}
          >
            {movie.overview}
          </p>
        )}
        <div className="mt-auto pt-2">
          {entry ? (
            <span
              className={
                "inline-flex rounded-full px-2.5 py-1 text-xs font-medium ring-1 ring-inset " + statusTone(entry.status)
              }
            >
              {statusLabel(t, entry.status)}
            </span>
          ) : (
            canWrite && (
              <div className="flex flex-col gap-1.5">
                <button
                  type="button"
                  onClick={onAdd}
                  disabled={busy}
                  className="w-full rounded-full bg-emerald-600 px-3 py-1.5 text-xs font-semibold text-[#fff] transition hover:bg-emerald-500 disabled:opacity-40"
                >
                  {busy ? (
                    <span className="inline-flex items-center justify-center gap-1.5">
                      <Spinner /> {t("wishlist.movie.add")}
                    </span>
                  ) : (
                    t("wishlist.movie.add")
                  )}
                </button>
                <button
                  type="button"
                  onClick={onAddWithCriteria}
                  disabled={busy}
                  className="w-full rounded-full border border-slate-700 px-3 py-1.5 text-xs text-slate-300 transition hover:bg-slate-800 disabled:opacity-40"
                >
                  {t("wishlist.movie.addWithCriteria")}
                </button>
              </div>
            )
          )}
        </div>
      </div>
    </li>
  );
}

// MovieFeed: the state of one TMDB grid (Upcoming and Search have one each). `loaded` tells "not
// queried yet" from "queried and came back empty" — the empty one teaches the next step; the
// unqueried one does not pretend there are no movies.
type MovieFeed = {
  movies: WishlistMovie[];
  page: number;
  totalPages: number;
  loading: boolean;
  error: string;
  tmdbOff: boolean;
  loaded: boolean;
};
const EMPTY_FEED: MovieFeed = { movies: [], page: 1, totalPages: 1, loading: false, error: "", tmdbOff: false, loaded: false };

function dedupMovies(arr: WishlistMovie[]): WishlistMovie[] {
  const seen = new Set<number>();
  return arr.filter((m) => (seen.has(m.tmdb_id) ? false : (seen.add(m.tmdb_id), true)));
}

// MovieFeedView: the grid + the states it can't do without (skeleton, empty, error with "Try
// again", TMDB without a key). Shared by the Upcoming and Search tabs.
function MovieFeedView({
  feed,
  canWrite,
  canConfigure,
  busyIds,
  entryOf,
  emptyText,
  onAdd,
  onAddWithCriteria,
  onRetry,
  onLoadMore,
}: {
  feed: MovieFeed;
  canWrite: boolean;
  canConfigure: boolean;
  busyIds: Set<string>;
  entryOf: (m: WishlistMovie) => { status: WishlistStatus; watch_releases: boolean } | null;
  emptyText: string;
  onAdd: (m: WishlistMovie) => void;
  onAddWithCriteria: (m: WishlistMovie) => void;
  onRetry: () => void;
  onLoadMore: () => void;
}) {
  const t = useT();
  if (feed.tmdbOff) return <TmdbDisabledNotice canConfigure={canConfigure} />;
  return (
    <>
      {feed.error && <ErrorBanner message={feed.error} onRetry={onRetry} busy={feed.loading} />}
      <ul className="grid grid-cols-2 gap-3 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-5 xl:grid-cols-6">
        {feed.movies.map((m) => (
          <WishlistMovieCard
            key={m.tmdb_id}
            movie={m}
            entry={entryOf(m)}
            canWrite={canWrite}
            busy={busyIds.has(`tmdb-${m.tmdb_id}`)}
            onAdd={() => onAdd(m)}
            onAddWithCriteria={() => onAddWithCriteria(m)}
          />
        ))}
        {feed.loading && feed.movies.length === 0 && [0, 1, 2, 3, 4, 5].map((i) => <SkeletonMovieCard key={i} />)}
        {feed.loaded && !feed.loading && !feed.error && feed.movies.length === 0 && (
          <li className="col-span-full rounded-2xl border border-slate-800 bg-slate-900/60 px-4 py-10 text-center text-sm text-slate-500">
            {emptyText}
          </li>
        )}
      </ul>
      {feed.page < feed.totalPages && (
        <div className="flex items-center gap-3">
          <button
            type="button"
            onClick={onLoadMore}
            disabled={feed.loading}
            className="rounded-full border border-slate-700 px-4 py-2 text-sm text-slate-300 transition hover:bg-slate-800 disabled:opacity-40"
          >
            {feed.loading ? t("common.loading") : t("wishlist.movie.loadMore")}
          </button>
        </div>
      )}
    </>
  );
}

type DialogState =
  | { mode: "add"; movie: WishlistMovie }
  | { mode: "edit"; item: WishlistItem }
  | { mode: "default"; initial: WishlistCriteria };

export function Wishlist({ can, onLogout }: { can: (perm: string) => boolean; onLogout: () => void }) {
  const t = useT();
  const route = useRoute();
  const tab = tabFromRoute(route);
  const canWrite = can("wishlist:write");

  const [items, setItems] = useState<WishlistItem[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [trackers, setTrackers] = useState<Tracker[]>([]);
  const [trackersFailed, setTrackersFailed] = useState(false);
  // busyIds is a SET: two overlapping actions on different items must not release the buttons of
  // the one still in flight (a single string did that).
  const [busyIds, setBusyIds] = useState<Set<string>>(new Set());
  const markBusy = (id: string, on: boolean) =>
    setBusyIds((prev) => {
      const next = new Set(prev);
      if (on) next.add(id);
      else next.delete(id);
      return next;
    });
  const [filter, setFilter] = useState<"" | WishlistStatus>("");
  const [dialog, setDialog] = useState<DialogState | null>(null);
  // itemsReady: the local list has resolved once — from then on it is the authority on "is this
  // movie listed?", not the snapshot that came with the TMDB query.
  const [itemsReady, setItemsReady] = useState(false);

  const [kind, setKind] = useState<"upcoming" | "now-playing">("upcoming");
  const [disc, setDisc] = useState<MovieFeed>(EMPTY_FEED);
  const [search, setSearch] = useState<MovieFeed>(EMPTY_FEED);
  const [q, setQ] = useState("");
  const [year, setYear] = useState("");
  const [activeQuery, setActiveQuery] = useState<{ q: string; year: number } | null>(null);

  // itemsSeq: the number of the latest list request (same pattern as feedSeq/supersede). The answer
  // of a superseded request is dropped — without that, a late reload overwrote the list a newer one
  // had already brought.
  const itemsSeq = useRef(0);
  const loadItems = useCallback(async () => {
    const mine = ++itemsSeq.current;
    setLoading(true);
    setError("");
    try {
      const list = await getWishlist();
      if (itemsSeq.current !== mine) return;
      setItems(list);
      setItemsReady(true);
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        onLogout();
        return;
      }
      if (itemsSeq.current !== mine) return;
      setError(err instanceof ApiError ? err.message : tr("wishlist.error.load"));
    } finally {
      if (itemsSeq.current === mine) setLoading(false);
    }
  }, [onLogout]);

  useEffect(() => {
    loadItems();
  }, [loadItems]);

  // Trackers for the criteria editor: best-effort — nothing breaks without the list (listing
  // trackers is another permission). If listing FAILS, the editor says so and keeps the ids already
  // chosen instead of dropping them.
  useEffect(() => {
    getTrackers()
      .then((ts) => setTrackers(ts.filter((x) => x.source && x.has_api_token)))
      .catch(() => setTrackersFailed(true));
  }, []);

  // feedSeq: the number of the latest request of each grid (keyed by its setter). The answer of a
  // superseded request is dropped: without that, in the search, the slow answer of an old term
  // arrived later and overwrote the grid of the new one; same when switching fast between Upcoming
  // and Now playing.
  const feedSeq = useRef(new Map<Dispatch<SetStateAction<MovieFeed>>, number>());
  const supersede = useCallback((set: Dispatch<SetStateAction<MovieFeed>>) => {
    const next = (feedSeq.current.get(set) ?? 0) + 1;
    feedSeq.current.set(set, next);
    return next;
  }, []);

  // loadFeed: one page of a TMDB grid. append accumulates (Load more); the 503 tmdb_disabled becomes
  // the notice of where to configure it, not a generic error.
  const loadFeed = useCallback(
    async (
      set: Dispatch<SetStateAction<MovieFeed>>,
      fetcher: (page: number) => Promise<WishlistPage>,
      page: number,
      append: boolean,
    ) => {
      // A new load supersedes the previous ones; "Load more" belongs to the current load and is
      // dropped if a new one starts in between.
      const mine = append ? (feedSeq.current.get(set) ?? 0) : supersede(set);
      const stale = () => (feedSeq.current.get(set) ?? 0) !== mine;
      set((f) => ({ ...f, loading: true, error: "", tmdbOff: false }));
      try {
        const res = await fetcher(page);
        if (stale()) return;
        set((f) => ({
          movies: append ? dedupMovies([...f.movies, ...res.movies]) : res.movies,
          page: res.page,
          totalPages: res.total_pages,
          loading: false,
          error: "",
          tmdbOff: false,
          loaded: true,
        }));
      } catch (err) {
        if (err instanceof ApiError && err.status === 401) {
          onLogout();
          return;
        }
        if (stale()) return;
        if (err instanceof ApiError && err.status === 503 && err.code === "tmdb_disabled") {
          set((f) => ({ ...f, loading: false, tmdbOff: true, loaded: true }));
          return;
        }
        set((f) => ({
          ...f,
          loading: false,
          loaded: true,
          error: err instanceof ApiError ? err.message : tr("wishlist.error.tmdb"),
        }));
      }
    },
    [onLogout, supersede],
  );

  // Upcoming: (re)loads on entering the tab and on switching Upcoming/Now playing.
  useEffect(() => {
    if (tab !== "upcoming") return;
    setDisc(EMPTY_FEED);
    loadFeed(setDisc, (p) => (kind === "upcoming" ? getWishlistUpcoming(p) : getWishlistNowPlaying(p)), 1, false);
  }, [tab, kind, loadFeed]);

  // Search: runs when typing stops (~400 ms) and on Enter. An empty term does not query
  // (loaded:true shows the sentence that teaches the next step). Enter has already set the query;
  // the debounce keeps the SAME identity when nothing changed, so as not to query twice.
  useEffect(() => {
    if (tab !== "search") return;
    const term = q.trim();
    if (!term) {
      setActiveQuery(null);
      supersede(setSearch); // a search still in flight must not refill the emptied grid
      setSearch({ ...EMPTY_FEED, loaded: true });
      return;
    }
    // An invalid year runs no search: the message stays next to the field until fixed.
    if (yearError(tr, year, new Date().getFullYear())) return;
    const y = Number(year) || 0;
    const id = setTimeout(
      () => setActiveQuery((prev) => (prev && prev.q === term && prev.year === y ? prev : { q: term, year: y })),
      400,
    );
    return () => clearTimeout(id);
  }, [q, year, tab, supersede]);

  useEffect(() => {
    if (!activeQuery) return;
    setSearch(EMPTY_FEED);
    loadFeed(setSearch, (p) => searchWishlistMovies(activeQuery.q, activeQuery.year || undefined, p), 1, false);
  }, [activeQuery, loadFeed]);

  function submitSearch() {
    const term = q.trim();
    if (!term) return;
    if (yearError(tr, year, new Date().getFullYear())) return;
    setActiveQuery({ q: term, year: Number(year) || 0 });
  }

  // retryFeed: after a failed "Load more", retry the next page accumulating — starting over from
  // page 1 would throw away what is already on screen.
  function retryFeed(
    set: Dispatch<SetStateAction<MovieFeed>>,
    fetcher: (page: number) => Promise<WishlistPage>,
    feed: MovieFeed,
  ) {
    if (feed.movies.length > 0) loadFeed(set, fetcher, feed.page + 1, true);
    else loadFeed(set, fetcher, 1, false);
  }

  // upsertItem: an edit replaces in place; an addition (or the reactivation of a cancelled one,
  // which returns the SAME id) goes on top. It keeps the list and the grid badges in sync.
  const upsertItem = (it: WishlistItem) =>
    setItems((prev) => (prev.some((x) => x.id === it.id) ? prev.map((x) => (x.id === it.id ? it : x)) : [it, ...prev]));

  // mutate: an item edit with a toast and the SAVED item back — the server normalises the
  // status/watching pair, and the screen shows what really stayed.
  async function mutate(id: string, run: () => Promise<WishlistItem>, okMsg: string) {
    markBusy(id, true);
    try {
      upsertItem(await run());
      toast(okMsg);
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        onLogout();
        return;
      }
      toast(err instanceof ApiError ? err.message : t("wishlist.error.update"), "error");
    } finally {
      markBusy(id, false);
    }
  }

  // addMovie: the single click of "Add" — without criteria the server applies the Cluster default.
  // 409 wishlist_duplicate reloads the list so the badge shows right away.
  async function addMovie(movie: WishlistMovie) {
    markBusy(`tmdb-${movie.tmdb_id}`, true);
    try {
      const it = await addWishlistItem({ tmdb_id: movie.tmdb_id });
      upsertItem(it);
      toast(t("wishlist.toast.added", { title: it.title }));
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        onLogout();
        return;
      }
      if (err instanceof ApiError && err.status === 409 && err.code === "wishlist_duplicate") {
        toast(t("wishlist.toast.duplicate"), "info");
        loadItems();
        return;
      }
      toast(err instanceof ApiError ? err.message : t("wishlist.error.add"), "error");
    } finally {
      markBusy(`tmdb-${movie.tmdb_id}`, false);
    }
  }

  async function removeItem(item: WishlistItem) {
    if (
      !(await askConfirm({
        title: t("wishlist.confirm.removeTitle", { title: item.title }),
        message: t("wishlist.confirm.removeMessage"),
        confirmLabel: t("wishlist.card.remove"),
        tone: "danger",
      }))
    )
      return;
    markBusy(item.id, true);
    try {
      await deleteWishlistItem(item.id);
      setItems((prev) => prev.filter((x) => x.id !== item.id));
      toast(t("wishlist.toast.removed"));
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        onLogout();
        return;
      }
      toast(err instanceof ApiError ? err.message : t("wishlist.error.remove"), "error");
    } finally {
      markBusy(item.id, false);
    }
  }

  async function searchAgain(item: WishlistItem) {
    if (
      !(await askConfirm({
        title: t("wishlist.confirm.searchTitle", { title: item.title }),
        message: t("wishlist.confirm.searchMessage"),
        confirmLabel: t("wishlist.card.searchAgain"),
      }))
    )
      return;
    await mutate(item.id, () => updateWishlistItem(item.id, { status: "WAITING" }), t("wishlist.toast.searching"));
  }

  // stopWatching: turning off the notice of an item that ONLY exists to be watched (WATCHING) means
  // cancelling it — the server forces watch=true in that status, so a toggle would not stick.
  async function stopWatching(item: WishlistItem) {
    if (
      !(await askConfirm({
        title: t("wishlist.confirm.stopTitle", { title: item.title }),
        message: t("wishlist.confirm.stopMessage"),
        confirmLabel: t("wishlist.confirm.stop"),
      }))
    )
      return;
    await mutate(item.id, () => updateWishlistItem(item.id, { status: "CANCELLED" }), t("wishlist.toast.stopped"));
  }

  // cancelItem: cancelling a watched item also turns its notice off — the same effect as turning
  // the switch off, so both paths ask for confirmation (a WATCHING one goes to stopWatching, which
  // is exactly the same question).
  async function cancelItem(item: WishlistItem) {
    if (
      !(await askConfirm({
        title: t("wishlist.confirm.cancelTitle", { title: item.title }),
        message: t(item.watch_releases ? "wishlist.confirm.cancelWatchedMessage" : "wishlist.confirm.cancelMessage"),
        confirmLabel: t("wishlist.confirm.cancelItem"),
        cancelLabel: t("wishlist.confirm.keep"),
      }))
    )
      return;
    await mutate(item.id, () => updateWishlistItem(item.id, { status: "CANCELLED" }), t("wishlist.toast.cancelled"));
  }

  // saveDialog handles what belongs to the PAGE (401 logs out, like the other actions; 409
  // wishlist_duplicate in add mode closes the dialog and reloads the list, like addMovie) and passes
  // the rest on to the dialog: the server's 400 has to show next to the fields, not in a toast that
  // vanishes.
  async function saveDialog(criteria: WishlistCriteria) {
    if (!dialog) return;
    const mode = dialog.mode;
    try {
      if (mode === "default") {
        await updateSetting("wishlist.default_criteria", JSON.stringify(criteria));
        toast(t("wishlist.toast.defaultSaved"));
      } else {
        const it =
          mode === "add"
            ? await addWishlistItem({ tmdb_id: dialog.movie.tmdb_id, criteria })
            : await updateWishlistItem(dialog.item.id, { criteria });
        upsertItem(it);
        toast(mode === "add" ? t("wishlist.toast.added", { title: it.title }) : t("wishlist.toast.saved"));
      }
      setDialog(null);
    } catch (err) {
      const failure = dialogSaveFailure(err, mode);
      if (failure === "logout") {
        onLogout();
        return;
      }
      if (failure === "duplicate") {
        setDialog(null);
        toast(t("wishlist.toast.duplicate"), "info");
        loadItems();
        return;
      }
      throw err;
    }
  }

  async function openDefault() {
    markBusy("default", true);
    try {
      const groups = await getSettings();
      const raw = groups.flatMap((g) => g.items).find((i) => i.key === "wishlist.default_criteria")?.value ?? "";
      setDialog({ mode: "default", initial: parseDefaultCriteria(raw) });
    } catch (err) {
      if (err instanceof ApiError && err.status === 401) {
        onLogout();
        return;
      }
      toast(err instanceof ApiError ? err.message : t("wishlist.error.readDefault"), "error");
    } finally {
      markBusy("default", false);
    }
  }

  const now = Date.now();
  const yearMsg = yearError(t, year, new Date(now).getFullYear());
  const byTmdb = new Map(items.map((it) => [it.tmdb_id, it]));
  const entryOf = (m: WishlistMovie) => {
    const it = byTmdb.get(m.tmdb_id);
    if (it) return { status: it.status, watch_releases: it.watch_releases };
    // With the local list resolved, a movie absent from it is NOT on the wishlist — the query's
    // snapshot has aged (the item may have just been removed).
    return itemsReady ? null : m.wishlist;
  };
  const hasList = items.some((it) => it.status !== "WATCHING");
  const listItems = items.filter((it) => it.status !== "WATCHING" && (!filter || it.status === filter));
  const watched = items.filter((it) => it.watch_releases);

  const cardHandlers = (it: WishlistItem) => ({
    onEdit: () => setDialog({ mode: "edit", item: it }),
    onToggleWatch: (v: boolean) =>
      !v && it.status === "WATCHING"
        ? stopWatching(it)
        : mutate(
            it.id,
            () => updateWishlistItem(it.id, { watch_releases: v }),
            t(v ? "wishlist.toast.watchOn" : "wishlist.toast.watchOff"),
          ),
    onCancel: () => (it.status === "WATCHING" ? stopWatching(it) : cancelItem(it)),
    onReactivate: () =>
      mutate(it.id, () => updateWishlistItem(it.id, { status: "WAITING" }), t("wishlist.toast.reactivated")),
    onSearchAgain: () => searchAgain(it),
    onRemove: () => removeItem(it),
  });

  const discFetcher = (p: number) => (kind === "upcoming" ? getWishlistUpcoming(p) : getWishlistNowPlaying(p));
  const searchFetcher = (p: number) =>
    activeQuery ? searchWishlistMovies(activeQuery.q, activeQuery.year || undefined, p) : searchWishlistMovies("", undefined, p);

  return (
    <>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-lg font-semibold text-white">{t("wishlist.title")}</h1>
          <p className="text-sm text-slate-400">{t("wishlist.subtitle")}</p>
        </div>
        {can("settings:write") && (
          <button
            type="button"
            onClick={openDefault}
            disabled={busyIds.has("default")}
            className="rounded-full border border-slate-700 px-4 py-2 text-sm text-slate-300 transition hover:bg-slate-800 disabled:opacity-40"
          >
            {t("wishlist.defaultCriteria")}
          </button>
        )}
      </div>

      {/* On a narrow screen the four tabs don't fit: the switch scrolls sideways instead of
          overflowing (the extra padding leaves room for the focus ring). */}
      <div className="-mx-1 overflow-x-auto px-1 py-1">
        <PillSwitch
          label={t("wishlist.tabsLabel")}
          options={TABS.map((x) => ({ value: x.value, content: t(x.key) }))}
          value={tab}
          onChange={(x) => navigate(routeForTab(x))}
        />
      </div>

      {tab === "list" && (
        <>
          <div className="flex flex-wrap items-center gap-2">
            {FILTERS.map((f) => (
              <button key={f.value} type="button" onClick={() => setFilter(f.value)} aria-pressed={filter === f.value} className="sg-chip">
                {t(f.key)}
              </button>
            ))}
          </div>
          {error && <ErrorBanner message={error} onRetry={loadItems} busy={loading} />}
          <ul className="grid gap-3">
            {listItems.map((it) => (
              <WishlistItemCard key={it.id} item={it} canWrite={canWrite} busy={busyIds.has(it.id)} now={now} {...cardHandlers(it)} />
            ))}
            {loading && items.length === 0 && [0, 1, 2, 3].map((i) => <SkeletonItemCard key={i} />)}
            {!loading && !error && listItems.length === 0 && (
              <li className={EMPTY_CARD}>
                {!hasList
                  ? rich(t("wishlist.empty.list"), {
                      upcoming: (
                        <button type="button" onClick={() => navigate(routeForTab("upcoming"))} className="text-emerald-400 hover:underline">
                          {t("wishlist.tabs.upcoming")}
                        </button>
                      ),
                      search: (
                        <button type="button" onClick={() => navigate(routeForTab("search"))} className="text-emerald-400 hover:underline">
                          {t("wishlist.tabs.search")}
                        </button>
                      ),
                    })
                  : t("wishlist.empty.filtered")}
              </li>
            )}
          </ul>
        </>
      )}

      {tab === "watched" && (
        <>
          {error && <ErrorBanner message={error} onRetry={loadItems} busy={loading} />}
          <ul className="grid gap-3">
            {watched.map((it) => (
              <WishlistItemCard
                key={it.id}
                item={it}
                canWrite={canWrite}
                busy={busyIds.has(it.id)}
                now={now}
                highlightWatch
                {...cardHandlers(it)}
              />
            ))}
            {loading && items.length === 0 && [0, 1, 2].map((i) => <SkeletonItemCard key={i} />)}
            {!loading && !error && watched.length === 0 && <li className={EMPTY_CARD}>{t("wishlist.empty.watched")}</li>}
          </ul>
        </>
      )}

      {tab === "upcoming" && (
        <>
          <PillSwitch
            label={t("wishlist.movie.kindLabel")}
            value={kind}
            onChange={setKind}
            options={[
              { value: "upcoming", content: t("wishlist.movie.upcoming") },
              { value: "now-playing", content: t("wishlist.movie.nowPlaying") },
            ]}
          />
          <MovieFeedView
            feed={disc}
            canWrite={canWrite}
            canConfigure={can("settings:write")}
            busyIds={busyIds}
            entryOf={entryOf}
            emptyText={t("wishlist.movie.nothing")}
            onAdd={addMovie}
            onAddWithCriteria={(m) => setDialog({ mode: "add", movie: m })}
            onRetry={() => retryFeed(setDisc, discFetcher, disc)}
            onLoadMore={() => loadFeed(setDisc, discFetcher, disc.page + 1, true)}
          />
        </>
      )}

      {tab === "search" && (
        <>
          <div className="rounded-2xl border border-slate-800 bg-slate-900/60 p-3">
            {/* Stacks on a narrow screen; the year error stays by the field and blocks the search. */}
            <div className="flex flex-col gap-2 sm:flex-row sm:items-start">
              <input
                value={q}
                onChange={(e) => setQ(e.target.value)}
                onKeyDown={(e) => e.key === "Enter" && submitSearch()}
                placeholder={t("wishlist.movie.searchPlaceholder")}
                aria-label={t("wishlist.movie.searchLabel")}
                className="sg-field w-full flex-1 text-base"
              />
              <div className="w-full sm:w-36">
                <input
                  value={year}
                  onChange={(e) => setYear(e.target.value)}
                  onKeyDown={(e) => e.key === "Enter" && submitSearch()}
                  placeholder={t("wishlist.movie.yearPlaceholder")}
                  inputMode="numeric"
                  aria-label={t("wishlist.movie.yearLabel")}
                  aria-invalid={yearMsg ? true : undefined}
                  aria-describedby={yearMsg ? "wl-year-err" : undefined}
                  className="sg-field w-full"
                />
                {yearMsg && (
                  <p id="wl-year-err" className="mt-1 text-xs text-red-400">
                    {yearMsg}
                  </p>
                )}
              </div>
            </div>
          </div>
          <MovieFeedView
            feed={search}
            canWrite={canWrite}
            canConfigure={can("settings:write")}
            busyIds={busyIds}
            entryOf={entryOf}
            emptyText={t(activeQuery ? "wishlist.movie.noResults" : "wishlist.movie.typeToSearch")}
            onAdd={addMovie}
            onAddWithCriteria={(m) => setDialog({ mode: "add", movie: m })}
            onRetry={() => retryFeed(setSearch, searchFetcher, search)}
            onLoadMore={() => loadFeed(setSearch, searchFetcher, search.page + 1, true)}
          />
        </>
      )}

      {dialog && (
        <WishlistCriteriaDialog
          title={
            dialog.mode === "add"
              ? t("wishlist.dialog.addTitle", { title: dialog.movie.title })
              : dialog.mode === "edit"
                ? t("wishlist.dialog.editTitle", { title: dialog.item.title })
                : t("wishlist.dialog.defaultTitle")
          }
          initial={dialog.mode === "add" ? {} : dialog.mode === "edit" ? dialog.item.criteria : dialog.initial}
          trackers={trackers}
          trackersFailed={trackersFailed}
          defaultMode={dialog.mode === "default"}
          onSave={saveDialog}
          onCancel={() => setDialog(null)}
        />
      )}
    </>
  );
}
