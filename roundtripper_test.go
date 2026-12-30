// Copyright IBM Corp. 2015, 2025
// SPDX-License-Identifier: MPL-2.0

package retryablehttp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRoundTripper_implements(t *testing.T) {
	// Compile-time proof of interface satisfaction.
	var _ http.RoundTripper = &RoundTripper{}
}

type roundTripBody struct {
	io.Reader
	readErr error
	closes  int
}

func (b *roundTripBody) Read(p []byte) (int, error) {
	if b.closes != 0 {
		return 0, errors.New("read after close")
	}
	if b.readErr != nil {
		return 0, b.readErr
	}
	return b.Reader.Read(p)
}

func (b *roundTripBody) Close() error {
	b.closes++
	return nil
}

func TestRoundTripper_ClosesRequestBody(t *testing.T) {
	for _, seekable := range []bool{false, true} {
		name := "reader"
		if seekable {
			name = "readseeker"
		}
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name     string
				statuses []int
				cancel   bool
				readErr  bool
			}{
				{name: "success", statuses: []int{200}},
				{name: "retry", statuses: []int{500, 200}},
				{name: "exhausted", statuses: []int{500, 500}},
				{name: "canceled", cancel: true},
				{name: "read_error", readErr: true},
			} {
				if seekable && tc.readErr {
					continue // ReadSeekers are not read during FromRequest.
				}
				t.Run(tc.name, func(t *testing.T) {
					var attempts int32
					ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						i := int(atomic.AddInt32(&attempts, 1)) - 1
						data, err := io.ReadAll(r.Body)
						if err != nil || string(data) != "payload" {
							t.Errorf("request body = %q, %v; want payload, nil", data, err)
						}
						if i >= len(tc.statuses) {
							t.Errorf("unexpected request %d", i+1)
							w.WriteHeader(500)
							return
						}
						w.WriteHeader(tc.statuses[i])
					}))
					defer ts.Close()

					reader := strings.NewReader("payload")
					tracked := &roundTripBody{Reader: reader}
					if tc.readErr {
						tracked.readErr = errors.New("body read failed")
					}
					var body io.ReadCloser = tracked
					if seekable {
						body = struct {
							io.ReadCloser
							io.Seeker
						}{tracked, reader}
					}

					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					if tc.cancel {
						cancel()
					}
					req, err := http.NewRequestWithContext(ctx, "POST", ts.URL, body)
					if err != nil {
						t.Fatal(err)
					}
					client := NewClient()
					client.Logger = nil
					client.RetryMax = 1
					client.RetryWaitMin = 0
					client.RetryWaitMax = 0
					client.RequestLogHook = func(_ Logger, _ *http.Request, _ int) {
						if tracked.closes != 0 {
							t.Error("original body closed before attempts finished")
						}
					}
					resp, err := client.StandardClient().Do(req)
					if resp != nil {
						resp.Body.Close()
					}
					wantErr := tc.cancel || tc.readErr || tc.name == "exhausted"
					if (err != nil) != wantErr {
						t.Errorf("error = %v, want error: %v", err, wantErr)
					}
					if tc.readErr && !errors.Is(err, tracked.readErr) {
						t.Errorf("error = %v, want %v", err, tracked.readErr)
					}
					if tc.cancel && !errors.Is(err, context.Canceled) {
						t.Errorf("error = %v, want context.Canceled", err)
					}
					if tracked.closes != 1 {
						t.Errorf("body closed %d times, want 1", tracked.closes)
					}
					if got := int(atomic.LoadInt32(&attempts)); got != len(tc.statuses) {
						t.Errorf("requests = %d, want %d", got, len(tc.statuses))
					}
				})
			}
		})
	}
}

func TestRoundTripper_init(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer ts.Close()

	// Start with a new empty RoundTripper.
	rt := &RoundTripper{}

	// RoundTrip once.
	req, _ := http.NewRequest("GET", ts.URL, nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatal(err)
	}

	// Check that the Client was initialized.
	if rt.Client == nil {
		t.Fatal("expected rt.Client to be initialized")
	}

	// Save the Client for later comparison.
	initialClient := rt.Client

	// RoundTrip again.
	req, _ = http.NewRequest("GET", ts.URL, nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatal(err)
	}

	// Check that the underlying Client is unchanged.
	if rt.Client != initialClient {
		t.Fatalf("expected %v, got %v", initialClient, rt.Client)
	}
}

func TestRoundTripper_RoundTrip(t *testing.T) {
	var reqCount int32 = 0

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqNo := atomic.AddInt32(&reqCount, 1)
		if reqNo < 3 {
			w.WriteHeader(404)
		} else {
			w.WriteHeader(200)
			if _, err := w.Write([]byte("success!")); err != nil {
				t.Fatalf("failed to write: %v", err)
			}
		}
	}))
	defer ts.Close()

	// Make a client with some custom settings to verify they are used.
	retryClient := NewClient()
	retryClient.CheckRetry = func(_ context.Context, resp *http.Response, _ error) (bool, error) {
		return resp.StatusCode == 404, nil
	}

	// Get the standard client and execute the request.
	client := retryClient.StandardClient()
	resp, err := client.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	// Check the response to ensure the client behaved as expected.
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if v, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	} else if string(v) != "success!" {
		t.Fatalf("expected %q, got %q", "success!", v)
	}
}

func TestRoundTripper_TransportFailureErrorHandling(t *testing.T) {
	// Make a client with some custom settings to verify they are used.
	retryClient := NewClient()
	retryClient.CheckRetry = func(_ context.Context, resp *http.Response, err error) (bool, error) {
		if err != nil {
			return true, err
		}

		return false, nil
	}

	retryClient.ErrorHandler = PassthroughErrorHandler

	expectedError := &url.Error{
		Op:  "Get",
		URL: "http://999.999.999.999:999/",
		Err: &net.OpError{
			Op:  "dial",
			Net: "tcp",
			Err: &net.DNSError{
				Name:       "999.999.999.999",
				Err:        "no such host",
				IsNotFound: true,
			},
		},
	}

	// Get the standard client and execute the request.
	client := retryClient.StandardClient()
	_, err := client.Get("http://999.999.999.999:999/")

	// assert expectations
	if !reflect.DeepEqual(expectedError, normalizeError(err)) {
		t.Fatalf("expected %q, got %q", expectedError, err)
	}
}

func normalizeError(err error) error {
	var dnsError *net.DNSError

	if errors.As(err, &dnsError) {
		// this field is populated with the DNS server on on CI, but not locally
		dnsError.Server = ""
	}

	return err
}
