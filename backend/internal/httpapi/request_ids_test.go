package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"virtroid/backend/internal/config"
	"virtroid/backend/internal/store"
)

// uuidRouteSamples is a request to every route whose path names a row by
// uuid, with that wildcard left as "{bad}".
var uuidRouteSamples = []struct {
	method, path, code string
}{
	{http.MethodDelete, "/api/v1/me/devices/{bad}", "device_not_found"},
	{http.MethodGet, "/api/v1/me/runtimes/{bad}", "runtime_not_found"},
	{http.MethodGet, "/api/v1/me/runtimes/{bad}/state", "runtime_not_found"},
	{http.MethodPost, "/api/v1/me/runtimes/{bad}/capability", "runtime_not_found"},
	{http.MethodPatch, "/api/v1/me/runtimes/{bad}", "runtime_not_found"},
	{http.MethodDelete, "/api/v1/me/runtimes/{bad}", "runtime_not_found"},
	{http.MethodGet, "/api/v1/me/runtimes/{bad}/apps", "runtime_not_found"},
	{http.MethodPut, "/api/v1/me/runtimes/{bad}/apps", "runtime_not_found"},
	{http.MethodPost, "/api/v1/me/runtimes/{bad}/delete", "runtime_not_found"},
	{http.MethodPost, "/api/v1/me/runtimes/{bad}/blob-key-lease", "runtime_not_found"},
	{http.MethodPost, "/api/v1/me/runtimes/{bad}/start", "runtime_not_found"},
	{http.MethodPost, "/api/v1/me/runtimes/{bad}/stop", "runtime_not_found"},
	{http.MethodPost, "/api/v1/me/runtimes/{bad}/wipe", "runtime_not_found"},
	{http.MethodPost, "/api/v1/me/runtimes/{bad}/session", "runtime_not_found"},
	{http.MethodPost, "/api/v1/me/runtimes/{bad}/files", "runtime_not_found"},
	{http.MethodPost, "/api/v1/me/runtimes/{bad}/photos", "runtime_not_found"},
	{http.MethodPost, "/api/v1/me/runtimes/{bad}/videos", "runtime_not_found"},
	{http.MethodGet, "/api/v1/me/runtimes/{bad}/logs", "runtime_not_found"},
	{http.MethodGet, "/api/v1/me/sessions/{bad}", "session_not_found"},
	{http.MethodPost, "/api/v1/me/sessions/{bad}/relay-token", "session_not_found"},
	{http.MethodPost, "/api/v1/me/sessions/{bad}/heartbeat", "session_not_found"},
	{http.MethodPost, "/api/v1/me/sessions/{bad}/end", "session_not_found"},
	{http.MethodPost, "/api/v1/me/sessions/{bad}/close", "session_not_found"},
	{http.MethodGet, "/api/v1/internal/sessions/{bad}/relay", "session_not_found"},
	{http.MethodGet, "/api/v1/internal/sessions/{bad}/relay-route", "session_not_found"},
	{http.MethodGet, "/api/v1/internal/runtimes/{bad}/blob-key", "runtime_not_found"},
	{http.MethodGet, "/api/v1/internal/runtimes/{bad}/sia-credentials", "runtime_not_found"},
	{http.MethodPost, "/api/v1/internal/runtimes/{bad}/status", "runtime_not_found"},
	{http.MethodPost, "/api/v1/internal/runtimes/{bad}/logs", "runtime_not_found"},
	{http.MethodPut, "/api/v1/internal/runtimes/{bad}/notification-agent", "runtime_not_found"},
	{http.MethodPost, "/api/v1/runtime-notifications/{bad}", "runtime_not_found"},
}

// A path ID that can't be a uuid is answered 404 before anything looks it
// up. The store here is nil, so reaching it at all would be a 500.
func TestMalformedPathIDsAreNotFoundBeforeTheStore(t *testing.T) {
	handler := New(config.ServerConfig{AppEnv: "production"}, nil)
	for _, bad := range []string{"not-a-uuid", "1", "11111111111111111111111111111111", "%7B11111111-1111-1111-1111-111111111111%7D"} {
		for _, sample := range uuidRouteSamples {
			target := strings.Replace(sample.path, "{bad}", bad, 1)
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, httptest.NewRequest(sample.method, target, strings.NewReader("{}")))
			var body struct {
				Code string `json:"code"`
			}
			_ = json.Unmarshal(resp.Body.Bytes(), &body)
			if resp.Code != http.StatusNotFound || body.Code != sample.code {
				t.Errorf("%s %s = %d %s, want 404 %s", sample.method, target, resp.Code, strings.TrimSpace(resp.Body.String()), sample.code)
			}
		}
	}
}

// Every route with a path wildcard either checks it as a uuid or is keyed by
// text: a new route can't quietly skip the check.
func TestEveryWildcardRouteIsUUIDCheckedOrTextKeyed(t *testing.T) {
	source, err := os.ReadFile("api.go")
	if err != nil {
		t.Fatal(err)
	}
	textKeyed := map[string]string{
		"GET /api/v1/internal/hosts/{id}/assignments":       "hosts.id is the node's own name",
		"POST /api/v1/internal/provisioner/vms/{id}/report": "provisioned_vms.id is text",
		"POST /api/v1/me/notification-deliveries/{id}/ack":  "the handler checks the uuid itself (400)",
	}
	unchecked := regexp.MustCompile(`mux\.HandleFunc\("([^"]*\{[^"]*)"`)
	for _, match := range unchecked.FindAllStringSubmatch(string(source), -1) {
		if _, ok := textKeyed[match[1]]; !ok {
			t.Errorf("route %q has a path wildcard but isn't registered with uuidRoute", match[1])
		}
	}
	checked := regexp.MustCompile(`uuidRoute\("([^"]*)"`)
	registered := map[string]bool{}
	for _, match := range checked.FindAllStringSubmatch(string(source), -1) {
		registered[match[1]] = true
	}
	for _, sample := range uuidRouteSamples {
		pattern := sample.method + " " + strings.Replace(sample.path, "{bad}", map[bool]string{true: "{device_id}", false: "{id}"}[strings.Contains(sample.path, "/devices/")], 1)
		if !registered[pattern] {
			t.Errorf("sample %q is not a uuidRoute pattern", pattern)
		}
	}
	if len(registered) != len(uuidRouteSamples) {
		t.Errorf("%d uuid routes, %d samples: every uuid route needs a sample", len(registered), len(uuidRouteSamples))
	}
}

// IDs in headers, queries and bodies are checked where they're looked up.
func TestMalformedRequestIDsPostgresIntegration(t *testing.T) {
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
	handler := New(config.ServerConfig{AppEnv: "production"}, st)
	serve := func(req *http.Request) (int, string) {
		t.Helper()
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		return resp.Code, strings.TrimSpace(resp.Body.String())
	}

	device := newTestDevice(t)
	if _, err := st.BootstrapAccountWithIdentity(ctx, device.accountID, device.deviceID, "CI device", device.publicKey(t), store.CreateRuntimeInput{}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	defer func() { _ = st.DeleteAccount(context.Background(), device.accountID) }()

	// Signed-request identity headers: an unknown device, as any other is.
	for _, forged := range []testDevice{
		{accountID: "not-a-uuid", deviceID: device.deviceID, key: device.key},
		{accountID: device.accountID, deviceID: "not-a-uuid", key: device.key},
	} {
		if code, body := serve(forged.request(t, http.MethodGet, "/api/v1/me/runtimes", nil)); code != http.StatusNotFound {
			t.Errorf("device request from %s/%s = %d %s, want 404", forged.accountID, forged.deviceID, code, body)
		}
		if code, body := serve(relayRequest(t, forged, forged.key, relaySignatureContext, http.MethodGet, "/api/v1/me/notification-stream", nil)); code != http.StatusNotFound {
			t.Errorf("relay request from %s/%s = %d %s, want 404", forged.accountID, forged.deviceID, code, body)
		}
	}

	// A capability request names its runtime in the query.
	capability := httptest.NewRequest(http.MethodGet, "/api/v1/me/sessions/"+uuid.NewString()+"?runtime_id=not-a-uuid", nil)
	for name, value := range map[string]string{
		"X-Virtroid-Capability-ID":          "capability-id",
		"X-Virtroid-Capability-Timestamp":   strconv.FormatInt(time.Now().Unix(), 10),
		"X-Virtroid-Capability-Nonce":       "nonce",
		"X-Virtroid-Capability-Body-SHA256": "hash",
		"X-Virtroid-Capability-Signature":   "signature",
	} {
		capability.Header.Set(name, value)
	}
	if code, body := serve(capability); code != http.StatusUnauthorized {
		t.Errorf("capability request for a malformed runtime = %d %s, want 401", code, body)
	}

	// A session's end names its runtime in the body.
	end, _ := json.Marshal(map[string]any{"blob_key_envelope": map[string]string{"runtime_id": "not-a-uuid"}})
	if code, body := serve(device.request(t, http.MethodPost, "/api/v1/me/sessions/"+uuid.NewString()+"/end", end)); code != http.StatusConflict {
		t.Errorf("session end for a malformed runtime = %d %s, want 409", code, body)
	}
}
