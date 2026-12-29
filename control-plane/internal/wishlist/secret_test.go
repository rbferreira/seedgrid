package wishlist_test

import (
	"strings"
	"testing"

	"github.com/rbferreira/seedgrid/control-plane/internal/wishlist"
)

// pkInPath has the real format of the UNIT3D passkey: 32 alphanumeric characters that go in
// the download path, not in the query.
const pkInPath = "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6" // nolint:gosec // G101: test fixture

// On UNIT3D the passkey goes in the download PATH: without cutting that segment it would
// escape whole into last_detail and the log when the message carries only the path (tracker
// denial, response body) instead of the full URL, which the URL cut would already erase.
func TestRedact_PasskeyInDownloadPath(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"bare path", "/torrents/download/42." + pkInPath, "/torrents/download/42.…"},
		{"full url", "https://t.example/torrents/download/42." + pkInPath, "…"},
		{
			"path inside a sentence",
			"the tracker refused the download and redirected to /torrents/download/42." + pkInPath + " (status 200)",
			"the tracker refused the download and redirected to /torrents/download/42.… (status 200)",
		},
		{"short form of another site", "/download/7." + pkInPath, "/download/7.…"},
		{"short suffix is not a secret", "/download/42.key", "/download/42.key"},
		{"query still redacted", "api_token=TOK-123 passkey=PK-456", "api_token=… passkey=…"},
		{"url with query and path", "https://t.example/torrents/download/42." + pkInPath + "?passkey=PK-456", "…"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := wishlist.RedactForTest(c.in)
			if got != c.want {
				t.Errorf("redactText(%q) = %q, want %q", c.in, got, c.want)
			}
			if strings.Contains(got, pkInPath) {
				t.Errorf("passkey LEAKED: %q", got)
			}
		})
	}
}
