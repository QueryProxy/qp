package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAPIErrorCarriesRetryAfterAndFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization = %q", got)
		}

		if got := r.Header.Get("User-Agent"); got != "qp/test" {
			t.Errorf("User-Agent = %q", got)
		}

		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"slow down","errors":{"reason":["too long"]}}`))
	}))
	defer srv.Close()

	c, err := New(srv.URL, "tok", "qp/test", srv.Client())
	if err != nil {
		t.Fatal(err)
	}

	_, err = c.Get(context.Background(), 1)

	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v", err)
	}

	if apiErr.StatusCode != 429 || apiErr.RetryAfter != 7*time.Second || !apiErr.Transient() {
		t.Fatalf("apiErr = %+v", apiErr)
	}

	if !strings.Contains(apiErr.Error(), "reason: too long") {
		t.Fatalf("message = %q", apiErr.Error())
	}
}

func TestNonJSONErrorBodyFallsBackToStatusText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("<html>bad gateway</html>"))
	}))
	defer srv.Close()

	c, _ := New(srv.URL, "tok", "qp/test", srv.Client())

	_, err := c.ListConnections(context.Background())

	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Message != "Bad Gateway" || !apiErr.Transient() {
		t.Fatalf("err = %v", err)
	}
}

func TestClientErrorsDoNotCountAsTransient(t *testing.T) {
	for _, code := range []int{400, 401, 403, 404, 409, 422} {
		if (&APIError{StatusCode: code}).Transient() {
			t.Errorf("%d reported as transient", code)
		}
	}
}
