package httpapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"virtroid/backend/internal/config"
	"virtroid/backend/internal/store"
)

type apiErrorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func decodeAPIError(t *testing.T, resp *httptest.ResponseRecorder) apiErrorBody {
	t.Helper()
	var body apiErrorBody
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", resp.Body.String(), err)
	}
	return body
}

// A runtime whose node is gone (its VM retired) is a conflict the phone can
// act on, not a server error.
func TestRuntimeWhoseNodeIsGoneIsAConflict(t *testing.T) {
	for name, write := range map[string]func(http.ResponseWriter){
		"runtime mutation": func(w http.ResponseWriter) { writeRuntimeMutationError(w, store.ErrHostNotFound) },
		"host lookup":      func(w http.ResponseWriter) { writeHostLookupError(w, "lookup_failed", store.ErrHostNotFound) },
	} {
		resp := httptest.NewRecorder()
		write(resp)
		if body := decodeAPIError(t, resp); resp.Code != http.StatusConflict || body.Code != runtimeNodeUnavailableCode {
			t.Errorf("%s: %d %+v, want 409 %s", name, resp.Code, body, runtimeNodeUnavailableCode)
		}
	}
	resp := httptest.NewRecorder()
	writeHostLookupError(resp, "lookup_failed", errors.New("pq: connection reset"))
	if body := decodeAPIError(t, resp); resp.Code != http.StatusInternalServerError || body.Error != "internal server error" {
		t.Fatalf("other host lookup failure: %d %+v", resp.Code, body)
	}
}

// What a seal challenge failed on can name the VM's address or carry a
// database error; the phone gets neither.
func TestSealAttestationFailureKeepsItsCauseOutOfTheResponse(t *testing.T) {
	resp := httptest.NewRecorder()
	writeSealAttestationError(resp, "runtime", "host", fmt.Errorf("the VM did not answer the seal challenge: %w",
		errors.New(`Post "https://[2001:db8::77]:8443/api/v1/internal/blob-seal/attest": dial tcp [2001:db8::77]:8443: connect: connection refused`)))
	body := decodeAPIError(t, resp)
	if resp.Code != http.StatusBadGateway || body.Code != "blob_key_lease_seal_attestation_failed" || strings.Contains(resp.Body.String(), "2001:db8") {
		t.Fatalf("unanswered challenge: %d %s", resp.Code, resp.Body.String())
	}
	resp = httptest.NewRecorder()
	writeSealAttestationError(resp, "runtime", "host", errSealNonceInvalid)
	if body := decodeAPIError(t, resp); resp.Code != http.StatusBadRequest || body.Code != "blob_key_lease_seal_nonce_invalid" {
		t.Fatalf("bad nonce: %d %+v", resp.Code, body)
	}
}

// What Postgres says stays in the log: a refused bootstrap or app selection
// gets a fixed message and a code, and the blob-key lease of a runtime whose
// node is gone gets a conflict.
func TestClientErrorsCarryNoDatabaseTextPostgresIntegration(t *testing.T) {
	databaseURL := os.Getenv("VIRTROID_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("VIRTROID_TEST_DATABASE_URL is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	st, err := store.New(ctx, databaseURL)
	if err != nil {
		t.Fatalf("open PostgreSQL: %v", err)
	}
	defer st.Close()
	if err := st.EnsureSchema(ctx); err != nil {
		t.Fatalf("ensure schema: %v", err)
	}
	handler := New(config.ServerConfig{
		AppEnv:                      "development",
		BootstrapEnabled:            true,
		BootstrapRateLimitPerMinute: 10,
	}, st)
	serve := func(req *http.Request) (*httptest.ResponseRecorder, apiErrorBody) {
		t.Helper()
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		var body apiErrorBody
		_ = json.Unmarshal(resp.Body.Bytes(), &body)
		for _, leak := range []string{"SQLSTATE", "duplicate key", "pkey", "violates", "pq:", "pgx", "ERROR:"} {
			if strings.Contains(resp.Body.String(), leak) {
				t.Errorf("%s %s answered with database text: %s", req.Method, req.URL.Path, resp.Body.String())
			}
		}
		return resp, body
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	device := testDevice{accountID: uuid.NewString(), deviceID: uuid.NewString(), key: key}
	defer func() { _ = st.DeleteAccount(context.Background(), device.accountID) }()
	bootstrap := func(accountID, deviceID, name string) (*httptest.ResponseRecorder, apiErrorBody) {
		body := []byte(fmt.Sprintf(`{"account_id":%q,"device_id":%q,"device_name":%q,"public_key":%q}`,
			accountID, deviceID, name, device.publicKey(t)))
		return serve(newSignedBootstrapRequest(t, body, accountID, deviceID, key))
	}

	if resp, body := bootstrap(device.accountID, device.deviceID, "CI device"); resp.Code != http.StatusCreated {
		t.Fatalf("bootstrap = %d %+v", resp.Code, body)
	}
	// A retry of the same bootstrap, say after a lost response.
	if resp, body := bootstrap(device.accountID, device.deviceID, "CI device"); resp.Code != http.StatusConflict || body.Code != "bootstrap_identity_exists" {
		t.Errorf("repeated bootstrap = %d %+v, want 409 bootstrap_identity_exists", resp.Code, body)
	}
	if resp, body := bootstrap(uuid.NewString(), uuid.NewString(), " "); resp.Code != http.StatusBadRequest || body.Code != "bootstrap_invalid" {
		t.Errorf("nameless bootstrap = %d %+v, want 400 bootstrap_invalid", resp.Code, body)
	}

	// A failure that isn't the request's, here a request given up on, is the
	// server's, and says nothing of why.
	gone, giveUp := context.WithCancel(ctx)
	giveUp()
	abandoned := uuid.NewString()
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, newSignedBootstrapRequest(t,
		[]byte(fmt.Sprintf(`{"account_id":%q,"device_id":%q,"device_name":"CI","public_key":%q}`, abandoned, abandoned, device.publicKey(t))),
		abandoned, abandoned, key).WithContext(gone))
	if body := decodeAPIError(t, resp); resp.Code != http.StatusInternalServerError || body.Error != "internal server error" {
		t.Errorf("bootstrap that failed in the database = %d %+v, want 500 internal server error", resp.Code, body)
	}

	selection, _ := json.Marshal(map[string]any{"package_names": []string{"org.virtroid.ci.missing"}})
	if resp, body := serve(device.request(t, http.MethodPut, "/api/v1/me/apps/selections", selection)); resp.Code != http.StatusBadRequest || body.Code != "app_selection_invalid" {
		t.Errorf("unknown app selection = %d %+v, want 400 app_selection_invalid", resp.Code, body)
	}

	// A running runtime whose node's row is gone.
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runtime, err := st.CreateRuntime(ctx, device.accountID, store.CreateRuntimeInput{Name: "CI retired node"})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE runtimes SET host_id = $2, desired_state = 'running', status = 'running', connection_status = 'online' WHERE id = $1`,
		runtime.ID, "ci-retired-"+uuid.NewString()); err != nil {
		t.Fatalf("run runtime: %v", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	if err := st.RegisterDeviceBlobKeyVerifier(ctx, device.accountID, device.deviceID, verifier); err != nil {
		t.Fatalf("register verifier: %v", err)
	}
	lease, _ := json.Marshal(map[string]string{"operation": "session", "blob_key_verifier": verifier})
	if resp, body := serve(device.request(t, http.MethodPost, "/api/v1/me/runtimes/"+runtime.ID+"/blob-key-lease", lease)); resp.Code != http.StatusConflict || body.Code != runtimeNodeUnavailableCode {
		t.Errorf("lease on a retired node = %d %+v, want 409 %s", resp.Code, body, runtimeNodeUnavailableCode)
	}
}
