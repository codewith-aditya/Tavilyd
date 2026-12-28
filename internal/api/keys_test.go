package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/astralabs/tavilyd/internal/config"
	"github.com/astralabs/tavilyd/internal/observability"
	"github.com/astralabs/tavilyd/internal/security"
)

// Tests for the administrative key-management surface (keys.go, router.go).
//
// Everything runs against srv.Router() fed by httptest.ResponseRecorder: no socket,
// no Redis, no search backend. The store sits on an in-memory security.KeyBackend -
// the same seam production uses for Redis - so the real store, the real middleware
// chain and the real error envelope are what gets asserted on.

const (
	// keyAdminSecret is the administrative credential, longer than the documented
	// 16-character minimum: that boundary belongs to the config validator.
	keyAdminSecret = "admin-secret-for-key-tests"
	// keyBootstrapToken stands in for an API_KEY environment key.
	keyBootstrapToken = "env-bootstrap-key"
	// keyPrefix is the documented default every issued key starts with.
	keyPrefix = "tvly-"
	// keyIDLen mirrors the store's documented id length: 16 hex characters.
	keyIDLen = 16
)

// errFakeBackendDown is what the fake backend returns when a test asks it to fail.
var errFakeBackendDown = errors.New("fake key backend is down")

// fakeKeyBackend is security.KeyBackend in memory: a mutex and a map. failLoad and
// failSave make a storage outage deterministic instead of a race against a missing
// container, and Save replaces the whole record exactly like Redis' HSet does.
type fakeKeyBackend struct {
	mu       sync.Mutex
	recs     map[string]security.KeyRecord
	failLoad bool
	failSave bool
	saves    int
}

func newFakeKeyBackend() *fakeKeyBackend {
	return &fakeKeyBackend{recs: map[string]security.KeyRecord{}}
}

func (b *fakeKeyBackend) Save(_ context.Context, rec security.KeyRecord) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failSave {
		return errFakeBackendDown
	}
	b.recs[rec.ID] = rec
	b.saves++
	return nil
}

func (b *fakeKeyBackend) Load(_ context.Context) (map[string]security.KeyRecord, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failLoad {
		return nil, errFakeBackendDown
	}
	return maps.Clone(b.recs), nil
}

func (b *fakeKeyBackend) Delete(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.recs, id)
	return nil
}

// awaitSaves blocks until the backend has accepted at least n writes. The store
// records LastSeen from a background goroutine, so a test that revokes right after
// an authenticated call would race that write: the late LastSeen record still says
// Revoked=false and replaces the revocation. Waiting removes the race, no sleeping.
func (b *fakeKeyBackend) awaitSaves(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		b.mu.Lock()
		got := b.saves
		b.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("backend saw %d saves, want at least %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// keyServerOpts describes one system under test; zero values are the defaults.
type keyServerOpts struct {
	backend       *fakeKeyBackend  // shared when a test needs a second replica
	cacheTTL      time.Duration    // the documented worst-case revocation window
	maxKeys       int              // store cap, revoked records included
	bootstrapKeys []string         // API_KEY environment keys; nil disables them
	limiter       security.Limiter // token bucket; nil means "not limited at all"
	metrics       *observability.Metrics
}

// keyServer is the system under test plus the pieces a test asserts on.
type keyServer struct {
	srv     *Server
	handler http.Handler
	store   *security.KeyStore
	backend *fakeKeyBackend
}

func newKeyServer(t *testing.T, o keyServerOpts) *keyServer {
	t.Helper()
	backend := cmp.Or(o.backend, newFakeKeyBackend())
	store := security.NewKeyStore(backend, security.Config{
		Prefix:   keyPrefix,
		CacheTTL: cmp.Or(o.cacheTTL, 20*time.Millisecond),
		MaxKeys:  cmp.Or(o.maxKeys, 500),
	}, keyLog)
	srv := NewServer(Deps{
		Config:  keyTestCfg,
		Log:     keyLog,
		Metrics: o.metrics,
		// NewAuthenticator(nil) is the "no API_KEY configured" authenticator:
		// Enabled() is false, so only managed keys can authenticate.
		Auth:      security.NewAuthenticator(o.bootstrapKeys),
		AdminAuth: security.NewAuthenticator([]string{keyAdminSecret}),
		KeyStore:  store,
		Limiter:   o.limiter,
	})
	return &keyServer{srv: srv, handler: srv.Router(), store: store, backend: backend}
}

// do sends one request through the full router chain.
func (k *keyServer) do(t *testing.T, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	return serveKeyRequest(t, k.handler, method, path, body, token)
}

// createKey issues a key through POST /keys and insists that it worked, so a
// failure points at the first test that noticed instead of at a later assertion.
func (k *keyServer) createKey(t *testing.T, label string) createKeyResponse {
	t.Helper()
	rec := k.do(t, http.MethodPost, "/keys", `{"label":"`+label+`"}`, keyAdminSecret)
	requireKeyStatus(t, rec, http.StatusCreated)
	var out createKeyResponse
	decodeKeyBody(t, rec, &out)
	if out.ID == "" || out.Key == "" {
		t.Fatalf("POST /keys returned an incomplete record: %s", rec.Body.String())
	}
	return out
}

// authenticateWith runs Server.authenticate exactly as the handlers do: the token
// arrives in the Authorization header of an otherwise ordinary request.
func (k *keyServer) authenticateWith(token string) error {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return k.srv.authenticate(req, "")
}

// serveKeyRequest builds a request, runs it through h and returns the recorder.
// Content-Type is set only when there is a body, matching what a client does.
func serveKeyRequest(t *testing.T, h http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// keyLog keeps test output readable while staying non-nil: the access-log
// middleware dereferences the logger on every request.
var keyLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// keyTestCfg is the service configuration these tests share, loaded from an empty
// environment. ADMIN_KEY is deliberately absent: config.LoadFrom cross-checks it
// against REDIS_URL and this file has no Redis, so the admin authenticator is
// injected into Deps directly - which is what main.go does with cfg.AdminKey.
var keyTestCfg = func() *config.Config {
	cfg, err := config.LoadFrom(func(string) string { return "" })
	if err != nil {
		panic("key tests: config.LoadFrom: " + err.Error())
	}
	return cfg
}()

// keyErrorBody mirrors errors.go: the envelope is {"detail":{"error":...}}.
type keyErrorBody struct {
	Detail struct {
		Error     string `json:"error"`
		RequestID string `json:"request_id,omitempty"`
	} `json:"detail"`
}

// keyListResponse mirrors what HandleListKeys writes.
type keyListResponse struct {
	Keys  []keyView `json:"keys"`
	Count int       `json:"count"`
}

func decodeKeyBody(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
}

func decodeKeyError(t *testing.T, rec *httptest.ResponseRecorder) keyErrorBody {
	t.Helper()
	var body keyErrorBody
	decodeKeyBody(t, rec, &body)
	return body
}

func requireKeyStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, want, rec.Body.String())
	}
}

// requireKeyError asserts both halves of a failed call: the status and the message
// the standard envelope carries.
func requireKeyError(t *testing.T, rec *httptest.ResponseRecorder, status int, msg string) {
	t.Helper()
	requireKeyStatus(t, rec, status)
	if got := decodeKeyError(t, rec).Detail.Error; got != msg {
		t.Fatalf("error = %q, want %q", got, msg)
	}
}

// TestKeySurfaceIsAdminOnly covers both ways the administrative surface refuses to
// serve: without ADMIN_KEY the routes do not exist at all (404, so a scanner learns
// nothing), and with ADMIN_KEY they answer 401 to a missing or wrong credential.
func TestKeySurfaceIsAdminOnly(t *testing.T) {
	// No KeyStore and no AdminAuth; the logger is still supplied because the
	// access-log middleware runs before the handler.
	disabled := NewServer(Deps{Config: keyTestCfg, Log: keyLog}).Router()
	enabled := newKeyServer(t, keyServerOpts{})

	unmounted := []struct{ name, method, path, body string }{
		{"create", http.MethodPost, "/keys", `{"label":"acme"}`},
		{"list", http.MethodGet, "/keys", ""},
		{"revoke", http.MethodDelete, "/keys/0123456789abcdef", ""},
	}
	for _, tc := range unmounted {
		t.Run("disabled/"+tc.name, func(t *testing.T) {
			// A correct admin secret is presented on purpose: the 404 has to come
			// from an unmounted route, not from a rejected credential.
			rec := serveKeyRequest(t, disabled, tc.method, tc.path, tc.body, keyAdminSecret)
			requireKeyError(t, rec, http.StatusNotFound, "Not found")
		})
	}

	rejected := []struct{ name, method, path, body, token string }{
		{"create without credential", http.MethodPost, "/keys", `{"label":"acme"}`, ""},
		{"create with wrong secret", http.MethodPost, "/keys", `{"label":"acme"}`, "not-the-admin-secret"},
		{"list without credential", http.MethodGet, "/keys", "", ""},
		{"list with wrong secret", http.MethodGet, "/keys", "", "admin-secret-for-key-testz"},
		{"revoke without credential", http.MethodDelete, "/keys/0123456789abcdef", "", ""},
		{"revoke with wrong secret", http.MethodDelete, "/keys/0123456789abcdef", "", keyBootstrapToken},
	}
	for _, tc := range rejected {
		t.Run("enabled/"+tc.name, func(t *testing.T) {
			rec := enabled.do(t, tc.method, tc.path, tc.body, tc.token)
			requireKeyError(t, rec, http.StatusUnauthorized, ErrUnauthorized.Message)
			if strings.Contains(rec.Body.String(), keyPrefix) {
				t.Fatalf("rejected admin call leaked a key: %s", rec.Body.String())
			}
		})
	}
}

// TestKeyCreateAndListNeverLeakSecret covers POST /keys and GET /keys together: the
// leak assertion is only meaningful for a key that was really issued, and the store
// keeps a fingerprint, so the list can show the id and nothing replayable.
func TestKeyCreateAndListNeverLeakSecret(t *testing.T) {
	env := newKeyServer(t, keyServerOpts{})

	created := env.do(t, http.MethodPost, "/keys", `{"label":"acme-prod","credit_limit":25}`, keyAdminSecret)
	requireKeyStatus(t, created, http.StatusCreated)
	var body createKeyResponse
	decodeKeyBody(t, created, &body)

	if !strings.HasPrefix(body.Key, keyPrefix) {
		t.Fatalf("issued key %q does not start with %q", body.Key, keyPrefix)
	}
	if got, want := body.ID, security.Fingerprint(body.Key); got != want {
		t.Fatalf("id = %q, want the fingerprint of the key %q", got, want)
	}
	if len(body.ID) != keyIDLen || strings.Trim(body.ID, "0123456789abcdef") != "" {
		t.Fatalf("id = %q, want %d hex characters", body.ID, keyIDLen)
	}
	if body.Label != "acme-prod" {
		t.Fatalf("label = %q, want acme-prod", body.Label)
	}
	// The note is the only thing between a customer and a key they think they can
	// look up later, so it has to say the value is gone.
	if !strings.Contains(strings.ToLower(body.Note), "cannot be shown again") {
		t.Fatalf("note = %q, want it to say the key cannot be shown again", body.Note)
	}

	listed := env.do(t, http.MethodGet, "/keys", "", keyAdminSecret)
	requireKeyStatus(t, listed, http.StatusOK)
	var list keyListResponse
	decodeKeyBody(t, listed, &list)
	if list.Count != 1 || len(list.Keys) != 1 || list.Keys[0].ID != body.ID {
		t.Fatalf("list = %+v, want count 1 and id %q", list, body.ID)
	}
	if list.Keys[0].Revoked {
		t.Fatal("a freshly issued key is listed as revoked")
	}

	raw := listed.Body.String()
	if strings.Contains(raw, body.Key) {
		t.Fatalf("GET /keys leaked the plaintext key: %s", raw)
	}
	// The part after the prefix is the secret's entropy: it must not be in the body
	// either, even without the "tvly-" marker in front of it.
	if secret := strings.TrimPrefix(body.Key, keyPrefix); strings.Contains(raw, secret) {
		t.Fatalf("GET /keys leaked the key secret without its prefix: %s", raw)
	}
}

// TestKeyCreateRejectsInvalidBodies covers the validation the handler owns before
// it touches the store.
func TestKeyCreateRejectsInvalidBodies(t *testing.T) {
	env := newKeyServer(t, keyServerOpts{})

	cases := []struct {
		name, body, wantErr string
		want                int
	}{
		{"missing label", `{"credit_limit":5}`, "label is required", http.StatusBadRequest},
		{"blank label", `{"label":"   "}`, "label is required", http.StatusBadRequest},
		{"label too long", `{"label":"` + strings.Repeat("a", 65) + `"}`, "at most 64 characters", http.StatusBadRequest},
		{"negative credit limit", `{"label":"acme","credit_limit":-1}`, "credit_limit must be >= 0", http.StatusBadRequest},
		// decodeJSON answers 422, not 400: a body that is not JSON is reported as
		// unprocessable rather than as a bad argument. The test asserts what the
		// code does; the status is spelled out so a change has to be deliberate.
		{"malformed json", `{"label":`, "Invalid JSON body", http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.do(t, http.MethodPost, "/keys", tc.body, keyAdminSecret)
			requireKeyStatus(t, rec, tc.want)
			if got := decodeKeyError(t, rec).Detail.Error; !strings.Contains(got, tc.wantErr) {
				t.Fatalf("error = %q, want it to contain %q", got, tc.wantErr)
			}
		})
	}
}

// TestKeyRevokeInvalidatesImmediately covers DELETE /keys/{id}: the key stops
// authenticating at once on this replica, an unknown id is a 404 and the route
// stays admin-only.
func TestKeyRevokeInvalidatesImmediately(t *testing.T) {
	env := newKeyServer(t, keyServerOpts{})
	issued := env.createKey(t, "laptop")

	// Sanity: the key works before it is revoked, otherwise the assertion after the
	// DELETE would prove nothing. That call also queues a LastSeen write, so wait
	// for it: a late one carries Revoked=false and would undo the revocation below.
	if err := env.authenticateWith(issued.Key); err != nil {
		t.Fatalf("fresh key rejected: %v", err)
	}
	env.backend.awaitSaves(t, 2)

	rec := env.do(t, http.MethodDelete, "/keys/"+issued.ID, "", keyAdminSecret)
	requireKeyStatus(t, rec, http.StatusOK)
	var revoked struct {
		ID      string `json:"id"`
		Revoked bool   `json:"revoked"`
	}
	decodeKeyBody(t, rec, &revoked)
	if revoked.ID != issued.ID || !revoked.Revoked {
		t.Fatalf("revoke response = %+v, want id %q and revoked true", revoked, issued.ID)
	}

	// The credential is dead: the store path and a real route agree.
	if err := env.authenticateWith(issued.Key); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked key authenticate error = %v, want ErrUnauthorized", err)
	}
	requireKeyStatus(t, env.do(t, http.MethodPost, "/search", `{"query":"x"}`, issued.Key), http.StatusUnauthorized)

	requireKeyError(t, env.do(t, http.MethodDelete, "/keys/0123456789abcdef", "", keyAdminSecret),
		http.StatusNotFound, "API key not found")
	requireKeyStatus(t, env.do(t, http.MethodDelete, "/keys/"+issued.ID, "", ""), http.StatusUnauthorized)
}

// TestKeyAuthenticateDecisionTable pins the credential rules of Server.authenticate:
// bootstrap keys and managed keys are valid, nothing else is - including the admin
// secret, which must not be spendable as a customer key - and a server with neither
// authenticator nor store stays open because it cannot tell callers apart.
func TestKeyAuthenticateDecisionTable(t *testing.T) {
	// Bootstrap key configured next to a key store: the migration case.
	managed := newKeyServer(t, keyServerOpts{bootstrapKeys: []string{keyBootstrapToken}})
	issued := managed.createKey(t, "langchain-test")
	// Nothing configured at all: authentication is disabled by construction.
	open := NewServer(Deps{Config: keyTestCfg, Log: keyLog, Auth: security.NewAuthenticator(nil)})

	cases := []struct {
		name    string
		srv     *Server
		token   string
		bodyKey string
		wantErr bool
	}{
		{name: "environment bootstrap key", srv: managed.srv, token: keyBootstrapToken},
		{name: "issued managed key", srv: managed.srv, token: issued.Key},
		{name: "unknown token", srv: managed.srv, token: "tvly-nope", wantErr: true},
		{name: "empty token", srv: managed.srv, wantErr: true},
		{name: "admin secret is not a customer key", srv: managed.srv, token: keyAdminSecret, wantErr: true},
		{name: "legacy body api_key", srv: managed.srv, bodyKey: keyBootstrapToken},
		{name: "legacy body api_key wrong", srv: managed.srv, bodyKey: "nope", wantErr: true},
		{name: "no auth and no store is open", srv: open, token: "literally-anything"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			err := tc.srv.authenticate(req, tc.bodyKey)
			if tc.wantErr {
				if !errors.Is(err, ErrUnauthorized) {
					t.Fatalf("error = %v, want ErrUnauthorized", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("error = %v, want nil", err)
			}
		})
	}
}

// TestKeyStoreCapReturnsConflict covers the full store: the third key cannot be
// issued, the answer is 409 (retrying will not help) and the existing keys stay.
func TestKeyStoreCapReturnsConflict(t *testing.T) {
	env := newKeyServer(t, keyServerOpts{maxKeys: 2})
	first := env.createKey(t, "one")
	second := env.createKey(t, "two")

	requireKeyError(t, env.do(t, http.MethodPost, "/keys", `{"label":"three"}`, keyAdminSecret),
		http.StatusConflict, "API key limit reached: revoke an unused key first")

	list := env.do(t, http.MethodGet, "/keys", "", keyAdminSecret)
	requireKeyStatus(t, list, http.StatusOK)
	var out keyListResponse
	decodeKeyBody(t, list, &out)
	seen := map[string]bool{}
	for _, view := range out.Keys {
		seen[view.ID] = true
	}
	if out.Count != 2 || !seen[first.ID] || !seen[second.ID] {
		t.Fatalf("listed %+v, want the two issued keys %q and %q", out, first.ID, second.ID)
	}
}

// TestKeyStoreOutageIsRetryable covers a dead backend: issuing reports 503 so the
// operator retries instead of seeing a 500, and the same request succeeds once
// storage is back - no restart, no lost configuration.
func TestKeyStoreOutageIsRetryable(t *testing.T) {
	backend := newFakeKeyBackend()
	backend.failLoad = true // no concurrent reader until the request below
	env := newKeyServer(t, keyServerOpts{backend: backend})

	requireKeyError(t, env.do(t, http.MethodPost, "/keys", `{"label":"acme"}`, keyAdminSecret),
		http.StatusServiceUnavailable, "API key store unavailable")

	backend.mu.Lock()
	backend.failLoad = false
	backend.mu.Unlock()

	up := env.do(t, http.MethodPost, "/keys", `{"label":"acme"}`, keyAdminSecret)
	requireKeyStatus(t, up, http.StatusCreated)
	var issued createKeyResponse
	decodeKeyBody(t, up, &issued)
	// A key minted right after an outage has to be usable right away.
	if err := env.authenticateWith(issued.Key); err != nil {
		t.Fatalf("key issued after recovery is rejected: %v", err)
	}
}

// TestKeyRevocationLatencyWindow documents the one timing contract of the store: a
// revocation performed on *another replica* reaches this process only when its
// snapshot expires, so a revoked key keeps working for up to CacheTTL. The replica
// is a second security.KeyStore over the same fake backend, because revoking through
// this process's own store updates its snapshot in place and proves nothing.
func TestKeyRevocationLatencyWindow(t *testing.T) {
	const ttl = 20 * time.Millisecond

	backend := newFakeKeyBackend()
	env := newKeyServer(t, keyServerOpts{backend: backend, cacheTTL: ttl})

	token, rec, err := env.store.Create(context.Background(), "doomed", 0)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// One authenticated call first: it also makes the store write LastSeen from a
	// background goroutine, and awaiting that write keeps it from overwriting the
	// revocation below with a record that still says Revoked=false.
	if err := env.authenticateWith(token); err != nil {
		t.Fatalf("fresh key rejected: %v", err)
	}
	backend.awaitSaves(t, 2)
	// Age the snapshot past its TTL and let this call reload it, so the window being
	// asserted below starts here instead of whenever the create happened.
	time.Sleep(2 * ttl)
	if err := env.authenticateWith(token); err != nil {
		t.Fatalf("live key rejected after a snapshot reload: %v", err)
	}

	// Another replica, sharing storage, revokes the key. It loads the record at
	// construction, so the revocation applies to a key it can actually see.
	replica := security.NewKeyStore(backend, security.Config{Prefix: keyPrefix, CacheTTL: ttl, MaxKeys: 500}, keyLog)
	revoked, err := replica.Revoke(context.Background(), rec.ID)
	if err != nil {
		t.Fatalf("revoke on the other replica: %v", err)
	}
	if !revoked.Revoked {
		t.Fatalf("replica returned a live record after revoking: %+v", revoked)
	}

	// Documented worst-case revocation window: this process trusts its snapshot for
	// up to CacheTTL, so the key is still accepted for a moment after the revocation
	// above. Losing that window would be a correctness bug, not a flake.
	if err := env.authenticateWith(token); err != nil {
		t.Fatalf("key was rejected before its %v snapshot expired: %v", ttl, err)
	}

	// Three TTLs later the snapshot has certainly been reloaded from storage, so the
	// revocation is visible here too.
	time.Sleep(3 * ttl)
	if err := env.authenticateWith(token); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("error after the cache window = %v, want ErrUnauthorized", err)
	}
}

// TestKeyUsageMiddlewareNeverBillsUnknownCredential covers the billing contract:
// usage is only recorded for an identity the middleware chain verified.
//
// UsageMiddleware(nil, true) has no store to write to, so it cannot bill anything
// here; what is asserted is the context contract its billing branch reads. With an
// empty credential the context carries no key at all, so the enforced branch returns
// instead of inventing an "anonymous" bucket. APIKeyFromContext still reports
// "anonymous" because that helper is a label for logs, not an identity anyone can be
// charged for - which is why the billing code reads the raw context value instead.
func TestKeyUsageMiddlewareNeverBillsUnknownCredential(t *testing.T) {
	store := security.NewKeyStore(newFakeKeyBackend(), security.Config{
		Prefix: keyPrefix, CacheTTL: 20 * time.Millisecond, MaxKeys: 500,
	}, keyLog)

	var (
		handlerCtx context.Context
		ctxKey     string
		present    bool
	)
	h := Chain(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handlerCtx = r.Context()
			v, ok := handlerCtx.Value(ctxAPIKey).(string)
			ctxKey, present = v, ok
			w.WriteHeader(http.StatusOK)
		}),
		APIKeyContextMiddleware(nil, store),
		UsageMiddleware(nil, true),
	)

	anonymous := serveKeyRequest(t, h, http.MethodPost, "/search", `{"query":"x"}`, "")
	requireKeyStatus(t, anonymous, http.StatusOK)
	if present {
		t.Fatalf("anonymous request was given the key identity %q; billing would charge it", ctxKey)
	}
	if got := APIKeyFromContext(handlerCtx); got != "anonymous" {
		t.Fatalf("APIKeyFromContext = %q, want anonymous", got)
	}
}

// TestKeyCreateIsNeverReplayed covers the one route whose response carries a
// secret. The idempotency middleware is the innermost wrapper, so a replay answers
// before the handler's adminAuthorized check ever runs: caching a 201 here would
// hand a working key to anyone who guessed the idempotency key, for the whole
// IDEMPOTENCY_TTL.
func TestKeyCreateIsNeverReplayed(t *testing.T) {
	store := newMemStore()
	issued := `{"id":"0123456789abcdef","key":"tvly-deadbeef"}`
	handler := &countingHandler{status: http.StatusCreated, payload: issued}
	wrapped := newTestIdem(store).Middleware(handler)

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/keys", strings.NewReader(`{"label":"acme"}`))
		req.Header.Set(idempotencyHeader, "issue-1234")
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("call %d: status = %d, want 201", i+1, rec.Code)
		}
	}
	if handler.calls != 2 {
		t.Fatalf("handler ran %d times, want 2: an admin response must never be replayed", handler.calls)
	}
	if store.sets != 0 {
		t.Fatalf("stored %d admin responses, want 0: the plaintext key must never reach the cache", store.sets)
	}

	// The guarantee itself is untouched: an ordinary metered route still executes
	// once and replays afterwards, which is the behaviour customers rely on.
	ordinary := &countingHandler{}
	guarded := newTestIdem(store).Middleware(ordinary)
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/search", strings.NewReader(`{"query":"q"}`))
		req.Header.Set(idempotencyHeader, "search-1234")
		guarded.ServeHTTP(httptest.NewRecorder(), req)
	}
	if ordinary.calls != 1 {
		t.Fatalf("ordinary route executed %d times, want 1: the replay guard must not disable idempotency", ordinary.calls)
	}
}
