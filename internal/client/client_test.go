package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const protectedPath = "/external/client/api/v1/tenants"

type protectedResult struct {
	Foo string `json:"foo"`
}

func newMockServer(t *testing.T, refreshTokenCalls *int32, protectedHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(tokenEndpoint, func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(refreshTokenCalls, 1)
		w.Header().Set("Content-Type", "application/json")
		writeTokenResponse(w, fmt.Sprintf("access-token-%d", n))
	})
	mux.HandleFunc(protectedPath, protectedHandler)
	return httptest.NewServer(mux)
}

func TestClient_401RetrySucceedsAfterForcedRefresh(t *testing.T) {
	var refreshCalls, protectedCalls int32
	srv := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&protectedCalls, 1)
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(envelope{
			Success:   true,
			Data:      json.RawMessage(`{"foo":"bar"}`),
			RequestID: "req-123",
		})
	})
	defer srv.Close()

	c := NewClient(srv.URL, Credentials{RefreshToken: "refresh-secret"}, WithHTTPClient(srv.Client()), withRetryBaseDelay(time.Millisecond))

	var out protectedResult
	if err := c.Do(context.Background(), http.MethodGet, protectedPath, nil, &out); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if out.Foo != "bar" {
		t.Fatalf("got %+v, want Foo=bar", out)
	}
	if got := atomic.LoadInt32(&refreshCalls); got != 2 {
		t.Fatalf("expected 2 refresh calls (initial + forced), got %d", got)
	}
	if got := atomic.LoadInt32(&protectedCalls); got != 2 {
		t.Fatalf("expected 2 protected-endpoint calls (401 then success), got %d", got)
	}
}

func TestClient_401RetryStillFails(t *testing.T) {
	var refreshCalls int32
	srv := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	defer srv.Close()

	c := NewClient(srv.URL, Credentials{RefreshToken: "refresh-secret"}, WithHTTPClient(srv.Client()), withRetryBaseDelay(time.Millisecond))

	err := c.Do(context.Background(), http.MethodGet, protectedPath, nil, nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() != AuthFailedMessage {
		t.Fatalf("got %q, want the exact required auth-failed message", err.Error())
	}
	if got := atomic.LoadInt32(&refreshCalls); got != 2 {
		t.Fatalf("expected exactly 2 refresh calls (initial + one forced retry, no more), got %d", got)
	}
}

// TestClient_401CloudAccountValidationFailureSurfacesRealMessage guards
// against masking a business-logic 401 ("the cloud account could not be
// validated", per the Public Tenant API doc) behind AuthError's fixed
// expired-refresh-token message, even though both share HTTP 401 and
// error.code UNAUTHORIZED.
func TestClient_401CloudAccountValidationFailureSurfacesRealMessage(t *testing.T) {
	var refreshCalls int32
	const wantMessage = "Authentication failed: the cloud account could not be validated."
	srv := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(envelope{
			Success:   false,
			Error:     &envelopeError{Code: "UNAUTHORIZED", Message: wantMessage},
			RequestID: "req-cloud-validation",
		})
	})
	defer srv.Close()

	c := NewClient(srv.URL, Credentials{RefreshToken: "refresh-secret"}, WithHTTPClient(srv.Client()), withRetryBaseDelay(time.Millisecond))

	err := c.Do(context.Background(), http.MethodPost, protectedPath, nil, nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() == AuthFailedMessage {
		t.Fatalf("got the generic AuthError message, want the real API message %q", wantMessage)
	}
	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("got error of type %T, want *APIError", err)
	}
	if apiErr.Message != wantMessage {
		t.Fatalf("got message %q, want %q", apiErr.Message, wantMessage)
	}
	if apiErr.Code != "UNAUTHORIZED" {
		t.Fatalf("got code %q, want UNAUTHORIZED", apiErr.Code)
	}
	if apiErr.RequestID != "req-cloud-validation" {
		t.Fatalf("got requestId %q, want req-cloud-validation", apiErr.RequestID)
	}
}

// TestClient_401OnFinalRetryAttemptStillRetriesWithFreshToken guards against
// a bug where the 5xx-backoff budget and the one sanctioned 401-forced-refresh
// retry shared a single bounded attempt counter: 3 straight 500s followed by
// a first-time 401 on the 4th (last) attempt would force-refresh the token
// but then exit the loop before retrying with it, surfacing a generic
// "exhausted retries" error instead of actually succeeding.
func TestClient_401OnFinalRetryAttemptStillRetriesWithFreshToken(t *testing.T) {
	var refreshCalls, protectedCalls int32
	srv := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&protectedCalls, 1)
		switch {
		case n <= 3:
			w.WriteHeader(http.StatusInternalServerError)
		case n == 4:
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(envelope{Success: true, Data: json.RawMessage(`{"foo":"bar"}`)})
		}
	})
	defer srv.Close()

	c := NewClient(srv.URL, Credentials{RefreshToken: "refresh-secret"}, WithHTTPClient(srv.Client()), withRetryBaseDelay(time.Millisecond))

	var out protectedResult
	if err := c.Do(context.Background(), http.MethodGet, protectedPath, nil, &out); err != nil {
		t.Fatalf("Do: %v (expected the 401-forced-refresh retry to succeed, not be dropped)", err)
	}
	if out.Foo != "bar" {
		t.Fatalf("got %+v, want Foo=bar", out)
	}
	if got := atomic.LoadInt32(&protectedCalls); got != 5 {
		t.Fatalf("expected 5 protected-endpoint calls (3x 500, 1x 401, 1x success), got %d", got)
	}
}

func TestClient_RetriesOn5xxNotOn4xx(t *testing.T) {
	var refreshCalls, protectedCalls int32
	srv := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&protectedCalls, 1)
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(envelope{Success: true, Data: json.RawMessage(`{"foo":"bar"}`)})
	})
	defer srv.Close()

	c := NewClient(srv.URL, Credentials{RefreshToken: "refresh-secret"}, WithHTTPClient(srv.Client()), withRetryBaseDelay(time.Millisecond))
	var out protectedResult
	if err := c.Do(context.Background(), http.MethodGet, protectedPath, nil, &out); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if out.Foo != "bar" {
		t.Fatalf("got %+v, want Foo=bar", out)
	}

	// A plain 400 must never be retried.
	protectedCalls = 0
	srv2 := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&protectedCalls, 1)
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(envelope{Success: false, Error: &envelopeError{Code: "INVALID_REQUEST", Message: "bad field"}})
	})
	defer srv2.Close()
	c2 := NewClient(srv2.URL, Credentials{RefreshToken: "refresh-secret"}, WithHTTPClient(srv2.Client()), withRetryBaseDelay(time.Millisecond))
	err := c2.Do(context.Background(), http.MethodGet, protectedPath, nil, nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("got %T, want *APIError", err)
	}
	if apiErr.Code != "INVALID_REQUEST" {
		t.Fatalf("got code %q, want INVALID_REQUEST", apiErr.Code)
	}
	if got := atomic.LoadInt32(&protectedCalls); got != 1 {
		t.Fatalf("expected exactly 1 call for a 4xx (no retry), got %d", got)
	}
}

// TestNoSecretLeaksInDebugLog guards the "never logged, including
// TF_LOG=DEBUG" requirement: it captures everything passed to DebugLog
// across a full refresh + API-call cycle and asserts neither the refresh
// token nor the issued access token ever appears in it.
func TestNoSecretLeaksInDebugLog(t *testing.T) {
	const refreshSecret = "super-secret-refresh-token-value"
	var refreshCalls int32
	srv := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(envelope{Success: true, Data: json.RawMessage(`{"foo":"bar"}`), RequestID: "req-999"})
	})
	defer srv.Close()

	c := NewClient(srv.URL, Credentials{RefreshToken: refreshSecret}, WithHTTPClient(srv.Client()), withRetryBaseDelay(time.Millisecond))

	var captured strings.Builder
	c.DebugLog = func(_ context.Context, msg string, fields map[string]any) {
		captured.WriteString(msg)
		for k, v := range fields {
			fmt.Fprintf(&captured, " %s=%v", k, v)
		}
		captured.WriteString("\n")
	}

	var out protectedResult
	if err := c.Do(context.Background(), http.MethodGet, protectedPath, nil, &out); err != nil {
		t.Fatalf("Do: %v", err)
	}

	logOutput := captured.String()
	if logOutput == "" {
		t.Fatal("expected DebugLog to be called at least once")
	}
	if strings.Contains(logOutput, refreshSecret) {
		t.Fatalf("refresh token leaked into debug log: %s", logOutput)
	}
	if !strings.Contains(logOutput, "requestId=req-999") {
		t.Fatalf("expected requestId to be logged for support escalation, got: %s", logOutput)
	}

	// The issued access token must not leak either, whatever its value was.
	c.tokens.mu.Lock()
	issuedAccessToken := c.tokens.accessToken
	c.tokens.mu.Unlock()
	if issuedAccessToken == "" {
		t.Fatal("expected an access token to have been issued")
	}
	if strings.Contains(logOutput, issuedAccessToken) {
		t.Fatalf("access token leaked into debug log: %s", logOutput)
	}
}

// TestClient_DoRespectsContextCancellationWhileWaitingForSemaphore proves the
// semaphore-acquisition fix: with the single concurrency slot held by
// another in-flight call, a second Do() whose context is already cancelled
// must return promptly with ctx.Err() instead of blocking until the first
// call releases the slot.
func TestClient_DoRespectsContextCancellationWhileWaitingForSemaphore(t *testing.T) {
	var refreshCalls int32
	holdFirstCall := make(chan struct{})
	firstCallStarted := make(chan struct{})
	srv := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
		close(firstCallStarted)
		<-holdFirstCall
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(envelope{Success: true, Data: json.RawMessage(`{"foo":"bar"}`)})
	})
	defer srv.Close()

	c := NewClient(srv.URL, Credentials{RefreshToken: "refresh-secret"}, WithHTTPClient(srv.Client()), withRetryBaseDelay(time.Millisecond), WithMaxParallelRequests(1))

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- c.Do(context.Background(), http.MethodGet, protectedPath, nil, nil)
	}()

	<-firstCallStarted // the one semaphore slot is now held

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	err := c.Do(cancelledCtx, http.MethodGet, protectedPath, nil, nil)
	close(holdFirstCall)
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if err != context.Canceled {
		t.Fatalf("got %v, want context.Canceled", err)
	}

	if err := <-firstDone; err != nil {
		t.Fatalf("first Do call: %v", err)
	}
}

// The refresh endpoint (and the temporary buffer endpoints) document a flat
// error body; its code must be recognized instead of falling back to UNKNOWN.
func TestParseErrorBody_FlatShape(t *testing.T) {
	err := parseErrorBody(http.StatusBadRequest, []byte(`{"code":"INVALID_REQUEST","message":"refreshToken is required","details":null}`))
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "INVALID_REQUEST" || apiErr.Message != "refreshToken is required" || apiErr.Details != "" {
		t.Fatalf("got %+v, want INVALID_REQUEST with no details", err)
	}

	err = parseErrorBody(http.StatusConflict, []byte(`{"code":"CONFLICT","message":"busy","details":{"id":"x-1"}}`))
	if !errors.As(err, &apiErr) || !strings.Contains(apiErr.Error(), "x-1") {
		t.Fatalf("got %v, want details shown in the error", err)
	}
}

// A body without the envelope's "success" key is decoded directly; an
// enveloped body still decodes its "data".
func TestDecodeEnvelope_BareAndWrapped(t *testing.T) {
	var out struct {
		ID string `json:"id"`
	}
	if err := decodeEnvelope([]byte(`{"id":"bare"}`), &out); err != nil || out.ID != "bare" {
		t.Fatalf("bare: got %+v, %v", out, err)
	}
	out.ID = ""
	if err := decodeEnvelope([]byte(`{"success":true,"data":{"id":"wrapped"},"error":null,"requestId":"r"}`), &out); err != nil || out.ID != "wrapped" {
		t.Fatalf("wrapped: got %+v, %v", out, err)
	}
}

// Each API gets the Authorization form it documents: the raw token on the
// Public Tenant API, Bearer elsewhere. X-Authtype goes on both.
func TestClient_AuthorizationForm(t *testing.T) {
	got := map[string][2]string{}
	mux := http.NewServeMux()
	mux.HandleFunc(tokenEndpoint, func(w http.ResponseWriter, r *http.Request) {
		writeTokenResponse(w, "access-token-1")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		got[r.URL.Path] = [2]string{r.Header.Get("Authorization"), r.Header.Get("X-Authtype")}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(envelope{Success: true, Data: json.RawMessage(`{}`)})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewClient(srv.URL, Credentials{ClientID: "svc-1", ClientSecret: "s"}, WithHTTPClient(srv.Client()), withRetryBaseDelay(time.Millisecond))
	for path, want := range map[string]string{
		legacyTenantsPath:        "access-token-1",
		legacyTenantsDeboardPath: "access-token-1",
		tenantsPath:              "Bearer access-token-1",
		tenantsAWSUpdatePath:     "Bearer access-token-1",
		serviceAccountsPath:      "Bearer access-token-1",
	} {
		if err := c.Do(context.Background(), http.MethodGet, path, nil, nil); err != nil {
			t.Fatalf("Do %s: %v", path, err)
		}
		if got[path] != [2]string{want, "lucidity_access_token"} {
			t.Errorf("%s: got Authorization %q, X-Authtype %q; want %q and lucidity_access_token", path, got[path][0], got[path][1], want)
		}
	}
}

// Login worked but the API still answers 401: for a service account that
// means it has no role on any tenant, not that the credentials are wrong.
func TestClient_401AfterLoginForServiceAccount(t *testing.T) {
	var refreshCalls int32
	srv := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"success":false,"error":{"code":"UNAUTHORIZED","message":"Unauthorized"},"requestId":"req-9"}`))
	})
	defer srv.Close()

	c := NewClient(srv.URL, Credentials{ClientID: "svc-1", ClientSecret: "s"}, WithHTTPClient(srv.Client()), withRetryBaseDelay(time.Millisecond))
	err := c.Do(context.Background(), http.MethodGet, protectedPath, nil, nil)
	var authErr AuthError
	if !errors.As(err, &authErr) || !authErr.ServiceAccount {
		t.Fatalf("got %v, want an AuthError for a service account", err)
	}
	for _, want := range []string{"401", "accepted the service account credentials", "role", "requestId=req-9"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message missing %q: %s", want, err)
		}
	}
	if strings.Contains(err.Error(), "secret") {
		t.Errorf("message must not blame the secret: %s", err)
	}
}

// A 2xx answer that says success:false is a failure. Treating it as success
// would decode an empty payload into the caller's struct.
func TestClient_SuccessFalseOn2xxIsAnError(t *testing.T) {
	var refreshCalls int32
	srv := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
		writeEnvelope(w, http.StatusOK, false, nil, &envelopeError{Code: "CONFLICT", Message: "not applied"}, "req-9")
	})
	defer srv.Close()
	c := NewClient(srv.URL, Credentials{RefreshToken: "x"}, WithHTTPClient(srv.Client()))

	for name, out := range map[string]any{"with a result": &protectedResult{}, "result discarded": nil} {
		t.Run(name, func(t *testing.T) {
			err := c.Do(context.Background(), http.MethodGet, protectedPath, nil, out)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.Code != "CONFLICT" || apiErr.Message != "not applied" || apiErr.RequestID != "req-9" {
				t.Fatalf("got %v, want an APIError with code, message and requestId", err)
			}
			if IsOutcomeUnknown(context.Background(), err) {
				t.Fatal("success:false is a definite failure")
			}
		})
	}
}

// failureIn2xx never quotes the body, which can hold a secret, and still
// catches a failure whose error is missing or in an unexpected form.
func TestFailureIn2xx(t *testing.T) {
	for _, body := range []string{`{"success":false,"data":{"clientSecret":"s3cret"},"requestId":"r"}`, `{"success":false,"error":"s3cret","requestId":"r"}`} {
		err := failureIn2xx(http.StatusOK, []byte(body))
		if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "requestId=r") {
			t.Errorf("%s: got %v", body, err)
		}
	}
	for _, body := range []string{``, `{"id":"bare"}`, `[1]`, `{"success":true}`, `{"success":null}`} {
		if err := failureIn2xx(http.StatusOK, []byte(body)); err != nil {
			t.Errorf("%q: got %v, want nil", body, err)
		}
	}
}

// 429 is retried for calls that are safe to repeat, never for a POST: the
// caller must decide whether an invite, onboard or credential is sent again.
func TestClient_429RetriedExceptPOST(t *testing.T) {
	for method, wantCalls := range map[string]int32{
		http.MethodGet: 3, http.MethodPut: 3, http.MethodPatch: 3, http.MethodDelete: 3, http.MethodPost: 1,
	} {
		t.Run(method, func(t *testing.T) {
			var refreshCalls, calls int32
			srv := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
				if atomic.AddInt32(&calls, 1) < 3 {
					writeEnvelope(w, http.StatusTooManyRequests, false, nil, &envelopeError{Code: "RATE_LIMITED", Message: "slow down"}, "r")
					return
				}
				writeEnvelope(w, http.StatusOK, true, map[string]any{"foo": "bar"}, nil, "r")
			})
			defer srv.Close()
			c := NewClient(srv.URL, Credentials{RefreshToken: "x"}, WithHTTPClient(srv.Client()), withRetryBaseDelay(time.Millisecond))
			err := c.Do(context.Background(), method, protectedPath, nil, nil)
			var apiErr *APIError
			if method == http.MethodPost && (!errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusTooManyRequests) {
				t.Fatalf("got %v, want the 429", err)
			}
			if method != http.MethodPost && err != nil {
				t.Fatalf("Do: %v", err)
			}
			if got := atomic.LoadInt32(&calls); got != wantCalls {
				t.Fatalf("got %d calls, want %d", got, wantCalls)
			}
		})
	}
}

func TestClient_429GivesUpWithTheAPIError(t *testing.T) {
	var refreshCalls, calls int32
	srv := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		writeEnvelope(w, http.StatusTooManyRequests, false, nil, &envelopeError{Code: "RATE_LIMITED", Message: "slow down"}, "req-7")
	})
	defer srv.Close()
	c := NewClient(srv.URL, Credentials{RefreshToken: "x"}, WithHTTPClient(srv.Client()), withRetryBaseDelay(time.Millisecond))
	err := c.Do(context.Background(), http.MethodGet, protectedPath, nil, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.RequestID != "req-7" || atomic.LoadInt32(&calls) != maxRetryAttempts {
		t.Fatalf("got %v after %d calls", err, calls)
	}
}

// The wait a 429 asks for stops at once when Terraform is interrupted.
func TestClient_429WaitRespectsCancellation(t *testing.T) {
	var refreshCalls int32
	srv := newMockServer(t, &refreshCalls, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	defer srv.Close()
	c := NewClient(srv.URL, Credentials{RefreshToken: "x"}, WithHTTPClient(srv.Client()))
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := c.Do(ctx, http.MethodGet, protectedPath, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("waited out Retry-After despite the cancelled context")
	}
}

func TestRetryAfterDelay(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	const fallback = 7 * time.Second
	for header, want := range map[string]time.Duration{
		"":                              fallback,
		"soon":                          fallback,
		"-5":                            fallback,
		"0":                             fallback,
		"5":                             5 * time.Second,
		"3600":                          maxRetryAfter,
		"99999999999999":                maxRetryAfter,
		"Wed, 30 Dec 2026 12:00:20 GMT": 20 * time.Second,
		"Wed, 30 Dec 2026 13:00:00 GMT": maxRetryAfter,
		"Wed, 30 Dec 2026 11:00:00 GMT": fallback,
	} {
		if got := retryAfterDelay(header, now, fallback); got != want {
			t.Errorf("Retry-After %q: got %s, want %s", header, got, want)
		}
	}
}

// Every request, the token exchange included, carries the User-Agent.
func TestClient_UserAgent(t *testing.T) {
	got := map[string]string{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		got[r.URL.Path] = r.Header.Get("User-Agent")
		if r.URL.Path == tokenEndpoint {
			writeTokenResponse(w, "access-token-1")
			return
		}
		writeEnvelope(w, http.StatusOK, true, map[string]any{}, nil, "r")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	const ua = "terraform-provider-lucidity/1.2.3 Terraform/1.9.0"
	c := NewClient(srv.URL, Credentials{RefreshToken: "x"}, WithHTTPClient(srv.Client()), WithUserAgent(ua))
	if err := c.Do(context.Background(), http.MethodGet, protectedPath, nil, nil); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if got[tokenEndpoint] != ua || got[protectedPath] != ua {
		t.Fatalf("got %v, want %q on both calls", got, ua)
	}
}
