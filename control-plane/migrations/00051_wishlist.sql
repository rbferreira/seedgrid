-- +goose Up
-- Wishlist (ADR-049): the Cluster waits for a movie and downloads it when a matching release
-- shows up. `wishlist_items` is the Cluster's list — one movie per TMDB id, with the criteria
-- and the state of each item; `wishlist_releases` keeps the releases already seen for each item
-- and `wishlist_baselines` marks, PER TRACKER, that the existing catalog was already recorded
-- as known — together they allow announcing only the NEW ones when monitoring is on, without
-- dumping the catalog of a tracker that came in later.
CREATE TABLE wishlist_items (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    media_type           TEXT NOT NULL DEFAULT 'movie', -- only 'movie' in this version; the column exists so series can come in without redoing the table
    tmdb_id              INTEGER NOT NULL,
    title                TEXT NOT NULL,
    original_title       TEXT,
    year                 INTEGER,
    poster_url           TEXT,
    release_date         DATE,
    status               TEXT NOT NULL DEFAULT 'WAITING', -- WAITING | GRABBED | WATCHING | CANCELLED
    watch_releases       BOOLEAN NOT NULL DEFAULT false, -- "tell me about other releases": keeps checking and announces a new release
    criteria             JSONB NOT NULL DEFAULT '{}'::jsonb,
    torrent_id           UUID REFERENCES torrents(id) ON DELETE SET NULL, -- the downloaded torrent, when GRABBED
    grabbed_tracker_id   UUID REFERENCES trackers(id) ON DELETE SET NULL,
    grabbed_release_id   TEXT,
    grabbed_release_name TEXT,
    grabbed_size_bytes   BIGINT,
    grabbed_at           TIMESTAMPTZ,
    last_checked_at      TIMESTAMPTZ,
    last_result          TEXT, -- short code of the last check
    last_detail          TEXT, -- English sentence for the operator: why it did not download
    last_reason          TEXT,                            -- reason code the Portal phrases (ADR-041)
    last_params          JSONB,                           -- the params of the reason code
    created_by           UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at           TIMESTAMPTZ,
    CONSTRAINT ck_wishlist_media_type CHECK (media_type IN ('movie')),
    CONSTRAINT ck_wishlist_status CHECK (status IN ('WAITING', 'GRABBED', 'WATCHING', 'CANCELLED')),
    -- The status/monitoring pair is coherent in the database: cancelled does not monitor;
    -- WATCHING exists precisely to monitor.
    CONSTRAINT ck_wishlist_cancelled_not_watched CHECK (status <> 'CANCELLED' OR NOT watch_releases),
    CONSTRAINT ck_wishlist_watching_is_watched CHECK (status <> 'WATCHING' OR watch_releases)
);
CREATE UNIQUE INDEX uk_wishlist_items_media ON wishlist_items (media_type, tmdb_id) WHERE deleted_at IS NULL;
-- What the Worker checks: who is waiting for a download and who is monitored.
CREATE INDEX ix_wishlist_items_check ON wishlist_items (last_checked_at NULLS FIRST)
    WHERE (status = 'WAITING' OR watch_releases) AND deleted_at IS NULL;
-- "Did this torrent come from the wishlist?" — the lookup by torrent_id does not scan the list.
CREATE INDEX ix_wishlist_items_torrent ON wishlist_items (torrent_id) WHERE torrent_id IS NOT NULL;

-- Releases already seen for each item: what allows announcing only the NEW ones (ADR-049).
CREATE TABLE wishlist_releases (
    item_id       UUID NOT NULL REFERENCES wishlist_items(id) ON DELETE CASCADE,
    tracker_id    UUID NOT NULL REFERENCES trackers(id) ON DELETE CASCADE, -- without the tracker there is no catalog: its history goes with it
    release_id    TEXT NOT NULL, -- release id on the tracker
    name          TEXT NOT NULL,
    size_bytes    BIGINT,
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    notified_at   TIMESTAMPTZ, -- NULL = recorded as known without a notice (baseline)
    PRIMARY KEY (item_id, tracker_id, release_id)
);
-- The CASCADE when a tracker is deleted finds its rows without scanning the table.
CREATE INDEX ix_wishlist_releases_tracker ON wishlist_releases (tracker_id);

-- Baseline per tracker: marks that the releases of that tracker were already recorded as
-- known for the item. Without the row, the next check records the existing releases WITHOUT
-- announcing; only after it does a new release produce a notice (ADR-049).
CREATE TABLE wishlist_baselines (
    item_id      UUID NOT NULL REFERENCES wishlist_items(id) ON DELETE CASCADE,
    tracker_id   UUID NOT NULL REFERENCES trackers(id) ON DELETE CASCADE,
    baselined_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (item_id, tracker_id)
);

-- +goose Down
DROP TABLE IF EXISTS wishlist_baselines;
DROP TABLE IF EXISTS wishlist_releases;
DROP TABLE IF EXISTS wishlist_items;
