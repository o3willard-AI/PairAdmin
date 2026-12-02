package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"pairadmin/services/llm/policy"
)

// serveTLS starts an httptest TLS server and routes FetchFunc through its
// client so ReadURL talks real HTTPS without a live network.
func serveTLS(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	ts := httptest.NewTLSServer(h)
	old := FetchFunc
	FetchFunc = func(ctx context.Context, req *http.Request) (*http.Response, error) {
		return ts.Client().Do(req.WithContext(ctx))
	}
	t.Cleanup(func() { FetchFunc = old; ts.Close() })
	return ts
}

// TestReadURL_HTTPSOnlyGate: http is refused by default, accepted with the
// flag (marked insecure), and non-web schemes are always refused. Removing
// the gate fails this test.
func TestReadURL_HTTPSOnlyGate(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("hello"))
	}))
	defer ts.Close()

	if _, err := ReadURL(context.Background(), ts.URL, false, nil); err == nil {
		t.Fatal("http URL accepted without allowHTTP — https-only gate is gone")
	}
	res, err := ReadURL(context.Background(), ts.URL, true, nil)
	if err != nil {
		t.Fatalf("http with allowHTTP=true refused: %v", err)
	}
	if !res.Insecure {
		t.Fatal("http fetch did not mark result Insecure")
	}
	for _, bad := range []string{"file:///etc/passwd", "ftp://host/x", "javascript:alert(1)", "not a url", ""} {
		if _, _, err := ValidateURL(bad, true); err == nil {
			t.Fatalf("ValidateURL(%q) accepted — scheme gate is gone", bad)
		}
	}
}

// TestReadURL_SizeCapMarking: over-cap bodies are truncated to the tail and
// marked with byte totals — never silently dropped. Removing the cap or the
// marker fails this test.
func TestReadURL_SizeCapMarking(t *testing.T) {
	big := strings.Repeat("x", MaxBodyBytes+100*1024)
	ts := serveTLS(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(big))
	})
	res, err := ReadURL(context.Background(), ts.URL, false, nil)
	if err != nil {
		t.Fatalf("ReadURL: %v", err)
	}
	if !res.Truncated {
		t.Fatalf("over-cap body not marked Truncated (FetchedBytes=%d)", res.FetchedBytes)
	}
	if res.FetchedBytes <= MaxBodyBytes {
		t.Fatalf("FetchedBytes=%d does not exceed cap %d", res.FetchedBytes, MaxBodyBytes)
	}
	note := "[read_url: content truncated"
	if !strings.Contains(res.Content, note) {
		t.Fatalf("truncation marker missing; content starts: %.80q", res.Content)
	}
	// Totals must be in the marker (no silent drop).
	if !strings.Contains(res.Content, "fetched]") {
		t.Fatalf("truncation marker lacks totals: %.120q", res.Content)
	}
	// Content stays bounded despite unbounded body.
	if len(res.Content) > MaxBodyBytes+len(note)+200 {
		t.Fatalf("Content length %d exceeds cap + marker", len(res.Content))
	}
}

// TestReadURL_RefusesBinary: application/octet-stream and other non-text
// bodies are refused before any text reaches the model.
func TestReadURL_RefusesBinary(t *testing.T) {
	for _, ct := range []string{"application/octet-stream", "image/png", "application/zip"} {
		ts := serveTLS(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ct)
			_, _ = w.Write([]byte{0x89, 0x50, 0x4E, 0x47})
		})
		if _, err := ReadURL(context.Background(), ts.URL, false, nil); err == nil {
			t.Fatalf("body with content-type %q fetched — binary refusal is gone", ct)
		}
	}
}

// TestReadURL_RedirectCap: more than MaxRedirects redirects is an error.
func TestReadURL_RedirectCap(t *testing.T) {
	var ts *httptest.Server
	ts = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, ts.URL+"/loop", http.StatusFound)
	}))
	t.Cleanup(ts.Close)

	client := httpClientFor()
	client.Transport = ts.Client().Transport // trust the test cert
	_, err := client.Get(ts.URL + "/loop")
	if err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("redirect cap not enforced; err=%v", err)
	}
}

// TestReadURL_TextExtraction: script/style bodies are dropped; tags become
// text. Nothing fetched is executed.
func TestReadURL_TextExtraction(t *testing.T) {
	ts := serveTLS(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head><style>body{color:red}</style>
			<script>alert("xss")</script></head>
			<body><h1>Title</h1><p>Hello &amp; welcome &#8212; docs.</p></body></html>`))
	})
	res, err := ReadURL(context.Background(), ts.URL, false, nil)
	if err != nil {
		t.Fatalf("ReadURL: %v", err)
	}
	if strings.Contains(res.Content, "alert") || strings.Contains(res.Content, "color:red") {
		t.Fatalf("script/style content leaked into output: %q", res.Content)
	}
	if !strings.Contains(res.Content, "Title") || !strings.Contains(res.Content, "Hello & welcome") {
		t.Fatalf("expected text missing: %q", res.Content)
	}
	if strings.Contains(res.Content, "<h1>") {
		t.Fatalf("markup leaked into output: %q", res.Content)
	}
}

// TestCheckEgress: an egress allowlist blocks URLs the policy would block
// for an LLM call; no policy permits everything (OSS default).
func TestCheckEgress(t *testing.T) {
	bundle := &policy.PolicyBundle{
		SchemaVersion: policy.CurrentSchemaVersion,
		Version:       "test",
		Egress:        &policy.EgressPolicy{Mode: "allowlist", BaseURLs: []string{"https://docs.example.com"}},
	}
	allowed, blocked := "https://docs.example.com/guide", "https://evil.example.com/x"
	if _, err := ReadURL(context.Background(), blocked, false, bundle); err == nil {
		t.Fatal("egress-blocked URL fetched — egress gate is gone")
	}
	ts := serveTLS(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
	// Point at the test server but gate on a bundle that allows its origin.
	bundle2 := &policy.PolicyBundle{
		SchemaVersion: policy.CurrentSchemaVersion,
		Egress:        &policy.EgressPolicy{Mode: "allowlist", BaseURLs: []string{ts.URL}},
	}
	if _, err := ReadURL(context.Background(), ts.URL, false, bundle2); err != nil {
		t.Fatalf("egress-allowed URL refused: %v", err)
	}
	_ = allowed
	// Nil bundle: OSS default is permit (LocalBundle never sets Egress).
	if _, err := ReadURL(context.Background(), ts.URL, false, nil); err != nil {
		t.Fatalf("nil bundle refused a URL: %v", err)
	}
	if !EgressAllowed(nil, mustParse(t, allowed)) {
		t.Fatal("EgressAllowed(nil) = false")
	}
	if EgressAllowed(bundle, mustParse(t, blocked)) {
		t.Fatal("EgressAllowed(blocked) = true")
	}
}

func mustParse(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return u
}
