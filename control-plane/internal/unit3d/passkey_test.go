package unit3d

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// passkeyInPath has the real UNIT3D format: 32 alphanumeric characters that go in the download
// path ITSELF (/torrents/download/<id>.<passkey>), not in the query.
const passkeyInPath = "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6" // nolint:gosec // G101: test fixture

// The passkey of the download path is redacted with or without a host in front; the short
// suffix that is no secret stays intact, so the error still says what happened.
func TestRedactPasskey_RedactsTheDownloadPath(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"bare path", "/torrents/download/42." + passkeyInPath, "/torrents/download/42.…"},
		{"full url", "https://t.example/torrents/download/42." + passkeyInPath, "https://t.example/torrents/download/42.…"},
		{"path inside a sentence", "redirected to /torrents/download/42." + passkeyInPath + " (status 200)", "redirected to /torrents/download/42.… (status 200)"},
		{"short form of another site", "/download/7." + passkeyInPath, "/download/7.…"},
		{"short suffix is not a secret", "/download/42.key", "/download/42.key"},
		{"login page", "/login", "/login"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := redactPasskey(c.in); got != c.want {
				t.Errorf("redactPasskey(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// The tracker's error page echoes the requested link: the body excerpt that goes to the log
// also has to come out without the passkey, even when the 40 byte cut falls in the middle of
// it.
func TestDescribesBody_DoesNotLeakTheLinkPasskey(t *testing.T) {
	body := []byte("error /torrents/download/42." + passkeyInPath)
	got := describesBody(body)
	if strings.Contains(got, passkeyInPath[:10]) {
		t.Errorf("passkey LEAKED in the body summary: %s", got)
	}
	if !strings.Contains(got, "/torrents/download/42.…") {
		t.Errorf("summary = %s, want the path with the passkey redacted", got)
	}
	if !strings.Contains(got, "bytes") {
		t.Errorf("summary = %s, want to keep the size of what arrived", got)
	}
}

// A refusal ending on the download path with the passkey: DeniedError keeps only the path,
// already redacted at the source, and Error() does not expose the passkey to the log or the
// Portal.
func TestDownloadFromLink_DeniedErrorWithPasskeyInPath(t *testing.T) {
	var tokenRequests atomic.Int32
	var base string
	target := "/torrents/download/42." + passkeyInPath
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_token") != "" {
			tokenRequests.Add(1)
		}
		if r.URL.Path == target {
			_, _ = w.Write([]byte("<html>login page</html>"))
			return
		}
		http.Redirect(w, r, base+target, http.StatusFound)
	}))
	defer srv.Close()
	base = srv.URL

	_, err := DownloadFromLink(context.Background(), base+"/download/42."+passkeyInPath, "tok")
	var denied *DeniedError
	if !errors.As(err, &denied) {
		t.Fatalf("err = %v, want *DeniedError", err)
	}
	if denied.FinalPath != "/torrents/download/42.…" {
		t.Errorf("FinalPath = %q, want the path with the passkey redacted", denied.FinalPath)
	}
	if strings.Contains(err.Error(), passkeyInPath) {
		t.Errorf("passkey LEAKED in the error: %v", err)
	}
	if tokenRequests.Load() != 0 {
		t.Errorf("requests with api_token = %d, want 0 (a refusal does not become a second attempt)", tokenRequests.Load())
	}
}
