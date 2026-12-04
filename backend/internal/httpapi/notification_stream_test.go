package httpapi

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"virtroid/backend/internal/config"
	"virtroid/backend/internal/store"
)

// openNotificationStream opens a notification stream over a real connection,
// signed as req is, and reports on the returned channel when the server ends it.
func openNotificationStream(t *testing.T, server *httptest.Server, signed *http.Request) (<-chan struct{}, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, signed.Method, server.URL+signed.URL.RequestURI(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = signed.Header.Clone()
	resp, err := server.Client().Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open stream: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("open stream: %d", resp.StatusCode)
	}
	reader := bufio.NewReader(resp.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != ": connected\n" {
		cancel()
		t.Fatalf("stream opened with %q err=%v", line, err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		defer resp.Body.Close()
		for {
			if _, err := reader.ReadString('\n'); err != nil {
				return
			}
		}
	}()
	return ended, cancel
}

// A notification stream lasts only as long as what opened it would still be
// accepted.
func TestNotificationStreamEndsWhenItsCredentialDoesPostgresIntegration(t *testing.T) {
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

	handler := New(config.ServerConfig{AppEnv: "production"}, st)
	server := httptest.NewServer(handler)
	defer server.Close()
	serve := func(req *http.Request) int {
		t.Helper()
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		return resp.Code
	}

	phone := newTestDevice(t)
	if _, err := st.BootstrapAccountWithIdentity(ctx, phone.accountID, phone.deviceID, "CI phone", phone.publicKey(t), store.CreateRuntimeInput{}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	defer func() { _ = st.DeleteAccount(context.Background(), phone.accountID) }()
	tablet := newTestDevice(t)
	tablet.accountID = phone.accountID
	if _, err := db.ExecContext(ctx,
		`INSERT INTO devices (id, account_id, name, public_key) VALUES ($1, $2, 'CI tablet', $3)`,
		tablet.deviceID, tablet.accountID, tablet.publicKey(t)); err != nil {
		t.Fatalf("add second device: %v", err)
	}

	encodedKey := func(encoding *base64.Encoding) (*ecdsa.PrivateKey, string) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		return key, encoding.EncodeToString(der)
	}
	subscribe := func(d testDevice, relayPublicKey string) {
		t.Helper()
		_, pushKey := encodedKey(base64.RawURLEncoding)
		body, _ := json.Marshal(map[string]string{
			"device_id":             d.deviceID,
			"encryption_public_key": pushKey,
			"relay_public_key":      relayPublicKey,
		})
		if code := serve(d.request(t, http.MethodPut, "/api/v1/me/notification-subscription", body)); code != http.StatusOK {
			t.Fatalf("subscribe %s: %d", d.deviceID, code)
		}
	}
	const streamPath = "/api/v1/me/notification-stream"
	waitEnded := func(what string, ended <-chan struct{}) {
		t.Helper()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the stream is still open", what)
		}
	}
	stillOpen := func(what string, ended <-chan struct{}) {
		t.Helper()
		select {
		case <-ended:
			t.Fatalf("%s: the stream ended", what)
		case <-time.After(500 * time.Millisecond):
		}
	}

	// The phone's relay key replaced: its relay stream ends, its own stays.
	relayKey, relayPublic := encodedKey(base64.StdEncoding)
	subscribe(phone, relayPublic)
	relayEnded, stopRelay := openNotificationStream(t, server, relayRequest(t, phone, relayKey, relaySignatureContext, http.MethodGet, streamPath, nil))
	defer stopRelay()
	phoneEnded, stopPhone := openNotificationStream(t, server, phone.request(t, http.MethodGet, streamPath, nil))
	defer stopPhone()
	stillOpen("before anything changed", relayEnded)
	_, newRelayPublic := encodedKey(base64.StdEncoding)
	subscribe(phone, newRelayPublic)
	waitEnded("relay key replaced", relayEnded)
	stillOpen("the device key's stream, after the relay key was replaced", phoneEnded)

	// The tablet revoked from the phone: its stream ends.
	subscribe(tablet, "")
	tabletEnded, stopTablet := openNotificationStream(t, server, tablet.request(t, http.MethodGet, streamPath, nil))
	defer stopTablet()
	if code := serve(phone.request(t, http.MethodDelete, "/api/v1/me/devices/"+tablet.deviceID, nil)); code != http.StatusAccepted {
		t.Fatalf("revoke tablet: %d", code)
	}
	waitEnded("device revoked", tabletEnded)
	stillOpen("the phone's stream, after the tablet was revoked", phoneEnded)

	// The phone unsubscribed: its stream ends.
	if code := serve(phone.request(t, http.MethodDelete, "/api/v1/me/notification-subscription", nil)); code != http.StatusOK {
		t.Fatalf("unsubscribe: %d", code)
	}
	waitEnded("subscription removed", phoneEnded)

	// The account deleted: the phone's stream, open again, ends.
	subscribe(phone, "")
	phoneEnded, stopPhone = openNotificationStream(t, server, phone.request(t, http.MethodGet, streamPath, nil))
	defer stopPhone()
	if code := serve(phone.request(t, http.MethodDelete, "/api/v1/me", nil)); code != http.StatusAccepted {
		t.Fatalf("delete account: %d", code)
	}
	waitEnded("account deleted", phoneEnded)

	// What opened a stream no longer opens one.
	if code := serve(tablet.request(t, http.MethodGet, streamPath, nil)); code != http.StatusNotFound {
		t.Fatalf("revoked tablet reopening its stream: %d, want 404", code)
	}
}
