package httpapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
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

// A node that isn't the session's can't spend the session's relay token: it
// is refused, and the token still works for the node hosting the runtime.
func TestRelayTokenIsSpentOnlyByTheSessionsNodePostgresIntegration(t *testing.T) {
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
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	device := newTestDevice(t)
	if _, err := st.BootstrapAccountWithIdentity(ctx, device.accountID, device.deviceID, "CI device", device.publicKey(t), store.CreateRuntimeInput{}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	defer func() { _ = st.DeleteAccount(context.Background(), device.accountID) }()
	runtime, err := st.CreateRuntime(ctx, device.accountID, store.CreateRuntimeInput{Name: "CI relay"})
	if err != nil {
		t.Fatalf("create runtime: %v", err)
	}

	type node struct {
		id  string
		key provisionerTestKey
	}
	operatorID := "ci-relay-operator-" + uuid.NewString()[:8]
	nodes := make([]node, 2)
	for i := range nodes {
		nodes[i] = node{id: "ci-relay-" + uuid.NewString(), key: newProvisionerTestKey(t)}
		if _, err := st.ApproveNode(ctx, store.ApproveNodeInput{
			NodeID: nodes[i].id, OperatorID: operatorID, OperatorName: "CI relay operator", PublicKey: nodes[i].key.public,
			Actor: "ci", Reason: "fixture",
		}); err != nil {
			t.Fatalf("approve node: %v", err)
		}
		if _, err := db.ExecContext(ctx,
			`INSERT INTO hosts (id, name, advertise_addr, public_key) VALUES ($1, 'CI relay', '127.0.0.1', $2)`, nodes[i].id, nodes[i].key.public,
		); err != nil {
			t.Fatalf("insert host: %v", err)
		}
	}
	hosting, other := nodes[0], nodes[1]
	defer func() {
		_, _ = db.Exec(`UPDATE runtimes SET host_id = NULL WHERE id = $1`, runtime.ID)
		for _, n := range nodes {
			_, _ = db.Exec(`DELETE FROM node_request_nonces WHERE node_id = $1`, n.id)
			_, _ = db.Exec(`DELETE FROM hosts WHERE id = $1`, n.id)
			_, _ = db.Exec(`DELETE FROM node_registry_audit WHERE node_id = $1`, n.id)
			_, _ = db.Exec(`DELETE FROM approved_nodes WHERE node_id = $1`, n.id)
		}
		_, _ = db.Exec(`DELETE FROM operator_registry_audit WHERE operator_id = $1`, operatorID)
		_, _ = db.Exec(`DELETE FROM node_operators WHERE id = $1`, operatorID)
	}()
	if _, err := db.ExecContext(ctx,
		`UPDATE runtimes SET host_id = $2, desired_state = 'running', status = 'running',
		        connection_status = 'online',
		        viewer_port = (SELECT COALESCE(MAX(viewer_port), 40000) + 1 FROM runtimes)
		  WHERE id = $1`, runtime.ID, hosting.id); err != nil {
		t.Fatalf("run runtime: %v", err)
	}
	const relayToken = "ci-relay-token"
	digest := sha256.Sum256([]byte("virtroid-relay-token-v1:" + relayToken))
	sessionID := uuid.NewString()
	if _, err := db.ExecContext(ctx,
		`INSERT INTO sessions (id, runtime_id, device_id, status, relay_token, last_client_heartbeat_at, expires_at)
		 VALUES ($1, $2, $3, 'pending', $4, NOW(), NOW() + INTERVAL '2 minutes')`,
		sessionID, runtime.ID, device.deviceID, base64.RawURLEncoding.EncodeToString(digest[:])); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	handler := New(config.ServerConfig{AppEnv: "production"}, st)
	resolve := func(n node) (int, string) {
		t.Helper()
		req := signedTestRequest(t, n.key, n.id, http.MethodGet, "/api/v1/internal/sessions/"+sessionID+"/relay", nil)
		req.Header.Set("X-Virtroid-Relay-Token", relayToken)
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		return resp.Code, strings.TrimSpace(resp.Body.String())
	}

	if code, body := resolve(other); code != http.StatusForbidden {
		t.Fatalf("relay token from another node = %d %s, want 403", code, body)
	}
	var consumed sql.NullTime
	var status string
	if err := db.QueryRowContext(ctx, `SELECT relay_token_consumed_at, status FROM sessions WHERE id = $1`, sessionID).Scan(&consumed, &status); err != nil {
		t.Fatal(err)
	}
	if consumed.Valid || status != "pending" {
		t.Fatalf("after another node's attempt: consumed=%v status=%s, want the token unspent and the session pending", consumed.Valid, status)
	}

	code, body := resolve(hosting)
	if code != http.StatusOK {
		t.Fatalf("relay token from the hosting node = %d %s, want 200", code, body)
	}
	var target store.SessionRelayTarget
	if err := json.Unmarshal([]byte(body), &target); err != nil || target.SessionID != sessionID || target.HostID != hosting.id {
		t.Fatalf("relay target = %s err=%v", body, err)
	}
	if code, body := resolve(hosting); code != http.StatusNotFound {
		t.Fatalf("spent relay token = %d %s, want 404", code, body)
	}
}
