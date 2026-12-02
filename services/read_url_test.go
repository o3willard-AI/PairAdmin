package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pairadmin/services/llm"
)

// TestReadURLRedactsCredentials: a fetched page embedding an AWS-style key
// must have it redacted before the content reaches the model. Removing the
// filter-pipeline step in ReadURL fails this test.
func TestReadURLRedactsCredentials(t *testing.T) {
	fakeKey := "AKIAIOSFODNN7EXAMPLE" // AWS access-key format, matches credential filter

	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<p>Leaked credential: " + fakeKey + " here</p>"))
	}))
	defer ts.Close()

	old := llm.FetchFunc
	llm.FetchFunc = func(ctx context.Context, req *http.Request) (*http.Response, error) {
		return ts.Client().Do(req.WithContext(ctx))
	}
	defer func() { llm.FetchFunc = old }()

	svc := NewLLMService(Config{})
	res, err := svc.ReadURL("tab-1", ts.URL, false)
	if err != nil {
		t.Fatalf("ReadURL: %v", err)
	}
	if strings.Contains(res.Content, fakeKey) {
		t.Fatalf("credential NOT redacted in returned content: %q", res.Content)
	}
	if !strings.Contains(res.Content, "[REDACTED") {
		t.Fatalf("expected redaction marker in content: %q", res.Content)
	}
}

// TestReadURLRefusesNonText: binary bodies never reach the model.
func TestReadURLRefusesNonText(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte{0x89, 0x50})
	}))
	defer ts.Close()

	old := llm.FetchFunc
	llm.FetchFunc = func(ctx context.Context, req *http.Request) (*http.Response, error) {
		return ts.Client().Do(req.WithContext(ctx))
	}
	defer func() { llm.FetchFunc = old }()

	svc := NewLLMService(Config{})
	if _, err := svc.ReadURL("tab-1", ts.URL, false); err == nil {
		t.Fatal("binary body fetched — content-type refusal is gone")
	}
}

// TestReadURLRefusesHTTPByDefault: the https-only default is enforced at
// the service entry point too.
func TestReadURLRefusesHTTPByDefault(t *testing.T) {
	svc := NewLLMService(Config{})
	if _, err := svc.ReadURL("tab-1", "http://example.com/page", false); err == nil {
		t.Fatal("http fetched without allowHTTP — https-only gate is gone")
	}
}
