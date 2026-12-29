-- +goose Up
-- ADR-049 (wishlist): the two permissions of the wishlist, in the resource:action format of
-- ADR-035. Idempotent (ON CONFLICT DO NOTHING): safe to run on existing installs.
INSERT INTO permissions (resource, action, description) VALUES
    ('wishlist', 'read',  'View the wishlist and the release listings'),
    ('wishlist', 'write', 'Add, edit and remove wishlist items')
ON CONFLICT (resource, action) DO NOTHING;

-- The wishlist belongs to the Cluster (like the trackers): everyone sees the same list, Viewer included.
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM roles r, permissions p
WHERE r.name IN ('Publisher', 'Downloader', 'Viewer')
  AND p.resource = 'wishlist' AND p.action = 'read'
ON CONFLICT DO NOTHING;

-- Feeding the list is a content action: who publishes and who downloads for their own use.
-- The Administrator is covered by the wildcard (*:*), without an explicit link.
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM roles r, permissions p
WHERE r.name IN ('Publisher', 'Downloader')
  AND p.resource = 'wishlist' AND p.action = 'write'
ON CONFLICT DO NOTHING;

-- +goose Down
DELETE FROM role_permissions rp
 USING permissions p
 WHERE rp.permission_id = p.id AND p.resource = 'wishlist';

DELETE FROM permissions WHERE resource = 'wishlist';
