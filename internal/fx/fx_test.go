package fx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchFromURL(t *testing.T) {
	t.Run("valid rate rounded to 2 decimals", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"rates":{"MYR":4.326}}`))
		}))
		defer srv.Close()

		got := fetchFromURL(context.Background(), srv.Client(), srv.URL)
		if got != 4.33 {
			t.Fatalf("got %.2f, want 4.33", got)
		}
	})

	t.Run("out of range falls back to default", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"rates":{"MYR":99.0}}`))
		}))
		defer srv.Close()

		got := fetchFromURL(context.Background(), srv.Client(), srv.URL)
		if got != defaultUSDToMYR {
			t.Fatalf("got %.2f, want %.2f", got, defaultUSDToMYR)
		}
	})

	t.Run("non-200 falls back to default", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		got := fetchFromURL(context.Background(), srv.Client(), srv.URL)
		if got != defaultUSDToMYR {
			t.Fatalf("got %.2f, want %.2f", got, defaultUSDToMYR)
		}
	})
}

func TestFetchFromURLWithStatus(t *testing.T) {
	t.Run("live rate sets fallback false", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"rates":{"MYR":4.326}}`))
		}))
		defer srv.Close()

		rate, fallback := fetchFromURLWithStatus(context.Background(), srv.Client(), srv.URL)
		if rate != 4.33 || fallback {
			t.Fatalf("got (%.2f, %v), want (4.33, false)", rate, fallback)
		}
	})

	t.Run("http error sets fallback true", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		rate, fallback := fetchFromURLWithStatus(context.Background(), srv.Client(), srv.URL)
		if rate != defaultUSDToMYR || !fallback {
			t.Fatalf("got (%.2f, %v), want (%.2f, true)", rate, fallback, defaultUSDToMYR)
		}
	})

	t.Run("network error sets fallback true", func(t *testing.T) {
		rate, fallback := fetchFromURLWithStatus(context.Background(), &http.Client{}, "http://127.0.0.1:1/unreachable")
		if rate != defaultUSDToMYR || !fallback {
			t.Fatalf("got (%.2f, %v), want (%.2f, true)", rate, fallback, defaultUSDToMYR)
		}
	})
}
