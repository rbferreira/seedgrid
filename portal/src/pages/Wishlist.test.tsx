import { beforeEach, describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import { TmdbDisabledNotice, WishlistItemCard, WishlistMovieCard } from "./Wishlist";
import { GB } from "../lib/wishlist";
import type { WishlistItem, WishlistMovie } from "../api";
import { setLang } from "../i18n";

// The Wishlist page (ADR-049) in the style of Dashboard.test: the components it mounts, with the
// data already resolved. The gate is per button (docs/11 - Portal.md §13.1) — without
// wishlist:write the data stays in sight and only the controls go; and TMDB without a key is a
// notice with the way to the setting, not a generic error.

beforeEach(() => setLang("en"));

const NOW = new Date("2026-11-30T12:00:00Z").getTime();

const item = (over: Partial<WishlistItem> = {}): WishlistItem => ({
  id: "w1",
  media_type: "movie",
  tmdb_id: 157336,
  title: "Interstellar",
  original_title: "Interstellar (original)",
  year: 2014,
  status: "WAITING",
  watch_releases: false,
  criteria: { min_resolution: "1080p", max_resolution: "2160p", max_size_bytes: 20 * GB, audio: "dubbed" },
  created_at: "2026-11-01T00:00:00Z",
  updated_at: "2026-11-01T00:00:00Z",
  ...over,
});

const handlers = {
  onEdit: () => {},
  onToggleWatch: () => {},
  onCancel: () => {},
  onReactivate: () => {},
  onSearchAgain: () => {},
  onRemove: () => {},
};

const renderCard = (it: WishlistItem, canWrite: boolean, highlightWatch = false) =>
  renderToStaticMarkup(
    <WishlistItemCard item={it} canWrite={canWrite} busy={false} now={NOW} highlightWatch={highlightWatch} {...handlers} />,
  );

describe("WishlistItemCard shows the item", () => {
  it("title, year, status badge, criteria chips and last check", () => {
    const html = renderCard(item(), true);
    expect(html).toContain("Interstellar");
    expect(html).toContain("2014");
    expect(html).toContain("Waiting");
    expect(html).toContain("1080p–2160p");
    expect(html).toContain("up to 20 GB");
    expect(html).toContain("Dubbed in Brazilian Portuguese");
    expect(html).toContain("Not checked yet");
  });

  it("the last-check line carries when and why", () => {
    const html = renderCard(
      item({
        last_checked_at: "2026-11-30T11:47:30Z",
        last_result: "no_match",
        last_reason: "no_match",
        last_params: { total: 3, counts: { size: 3 } },
      }),
      false,
    );
    expect(html).toContain("Checked 12 min ago — 3 releases in the catalog, none matches: 3 with size out of range");
  });

  it("with wishlist:write the actions show", () => {
    const html = renderCard(item(), true);
    expect(html).toContain("Edit criteria");
    expect(html).toContain(">Cancel<");
    expect(html).toContain(">Remove<");
    expect(html).toContain('role="switch"');
    expect(html).toContain("Tell me about other releases");
  });

  it("without wishlist:write there is no button, but the data stays", () => {
    const html = renderCard(item(), false);
    expect(html).not.toContain("<button");
    expect(html).toContain("Interstellar");
    expect(html).toContain("Waiting");
    expect(html).toContain("1080p–2160p");
    expect(html).toContain("Not checked yet");
  });

  it("Downloaded shows the release, the size, the torrent link and Search again", () => {
    const html = renderCard(
      item({
        status: "GRABBED",
        torrent_id: "t1",
        grabbed_release_name: "Interstellar.2014.2160p.UHD.BluRay.x265-GRP",
        grabbed_size_bytes: 20 * GB,
      }),
      true,
    );
    expect(html).toContain("Downloaded");
    expect(html).toContain("Interstellar.2014.2160p.UHD.BluRay.x265-GRP");
    expect(html).toContain("20.00 GB");
    expect(html).toContain('href="#/torrents/t1"');
    expect(html).toContain("Search again");
  });

  it("Cancelled swaps Cancel for Reactivate and locks the notice", () => {
    const html = renderCard(item({ status: "CANCELLED" }), true);
    expect(html).toContain(">Reactivate<");
    expect(html).not.toContain(">Cancel<");
    // disabled="" is the ATTRIBUTE; the className has "disabled:" and must not count as locked.
    expect(html).toMatch(/role="switch"[^>]*disabled=""/);
  });

  it("the notice switch has a visible focus ring and the PillSwitch track", () => {
    const html = renderCard(item(), true);
    expect(html).toContain("focus-visible:ring-2");
    expect(html).toContain("border-slate-700 bg-slate-950"); // track off
  });

  it("every button of the card is type=button", () => {
    const html = renderCard(item(), true);
    const buttons = html.match(/<button[^>]*>/g) ?? [];
    expect(buttons.length).toBeGreaterThan(0);
    for (const b of buttons) expect(b).toContain('type="button"');
  });

  it("Watched highlights the notice and the switch can be turned off", () => {
    const watching = renderCard(item({ status: "WATCHING", watch_releases: true }), true, true);
    expect(watching).toContain("Telling you about new releases");
    expect(watching).not.toMatch(/role="switch"[^>]*disabled=""/);
    // a watched WAITING item, on the Watched tab, can also be turned off
    const waiting = renderCard(item({ watch_releases: true }), true, true);
    expect(waiting).toContain("Telling you about new releases");
    expect(waiting).not.toMatch(/role="switch"[^>]*disabled=""/);
  });
});

describe("WishlistMovieCard, the TMDB grid", () => {
  const movie: WishlistMovie = {
    tmdb_id: 1,
    title: "New Film",
    original_title: "New Movie",
    year: 2026,
    release_date: "2026-05-01",
    overview: "A short synopsis.",
    poster_url: "https://img.example/p.jpg",
    wishlist: null,
  };
  const renderMovie = (entry: { status: "WAITING"; watch_releases: boolean } | null, canWrite: boolean) =>
    renderToStaticMarkup(
      <WishlistMovieCard movie={movie} entry={entry} canWrite={canWrite} busy={false} onAdd={() => {}} onAddWithCriteria={() => {}} />,
    );

  it("not listed: poster, title, year, date and the two add buttons", () => {
    const html = renderMovie(null, true);
    expect(html).toContain("New Film");
    expect(html).toContain("2026");
    expect(html).toContain("5/1/2026");
    expect(html).toContain('src="https://img.example/p.jpg"');
    expect(html).toContain("object-cover");
    expect(html).toContain(">Add<");
    expect(html).toContain("Add with criteria…");
  });

  it("listed: the status badge replaces the buttons", () => {
    const html = renderMovie({ status: "WAITING", watch_releases: false }, true);
    expect(html).toContain("Waiting");
    expect(html).not.toContain(">Add<");
    expect(html).not.toContain("Add with criteria");
  });

  it("without wishlist:write and not listed there is no button", () => {
    const html = renderMovie(null, false);
    expect(html).not.toContain("<button");
    expect(html).toContain("New Film");
  });

  it("busy, the Add button keeps its text next to the indicator", () => {
    const html = renderToStaticMarkup(
      <WishlistMovieCard movie={movie} entry={null} canWrite busy onAdd={() => {}} onAddWithCriteria={() => {}} />,
    );
    expect(html).toContain('role="status"'); // the Spinner
    expect(html).toContain("Add");
    expect(html).toMatch(/<button[^>]*disabled=""/);
  });

  it("the truncated year/date line has a title with the whole text", () => {
    expect(renderMovie(null, true)).toContain('title="2026 · 5/1/2026"');
  });

  it("without a poster URL shows the No poster mark", () => {
    const html = renderToStaticMarkup(
      <WishlistMovieCard movie={{ ...movie, poster_url: "" }} entry={null} canWrite={false} busy={false} onAdd={() => {}} onAddWithCriteria={() => {}} />,
    );
    expect(html).toContain("No poster");
    expect(html).not.toContain("<img");
  });

  it("every button of the card is type=button", () => {
    const html = renderMovie(null, true);
    const buttons = html.match(/<button[^>]*>/g) ?? [];
    expect(buttons.length).toBeGreaterThan(0);
    for (const b of buttons) expect(b).toContain('type="button"');
  });
});

describe("TmdbDisabledNotice, TMDB without a key", () => {
  it("whoever configures gets the way to Settings", () => {
    const html = renderToStaticMarkup(<TmdbDisabledNotice canConfigure />);
    expect(html).toContain("TMDB is not configured");
    expect(html).toContain("Settings › Integrations");
    expect(html).toContain('href="#/settings"');
    expect(html).toContain("My list and Watched keep working");
  });

  it("who cannot configure asks an administrator, without a link to a page that does not open", () => {
    const html = renderToStaticMarkup(<TmdbDisabledNotice canConfigure={false} />);
    expect(html).toContain("Ask an administrator");
    expect(html).not.toContain('href="#/settings"');
  });
});