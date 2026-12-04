package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"virtroid/backend/internal/callbackauth"
)

// The headers /test/viewer/sign returns are ones the node accepts for a
// viewer prepare with that body, and for nothing else.
func TestViewerPrepareSignatureIsTheControlPlanes(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parseECKey(base64.StdEncoding.EncodeToString(der))
	if err != nil {
		t.Fatal(err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	public := base64.StdEncoding.EncodeToString(publicDER)

	s := &standIn{runtimeID: "rt", callbackKey: parsed, status: map[string]any{}}
	body := `{"runtime_id":"rt","max_size":1280}`
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/test/viewer/sign", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("sign: %d %s", rec.Code, rec.Body)
	}
	headers := http.Header{}
	scanner := bufio.NewScanner(rec.Body)
	for scanner.Scan() {
		name, value, ok := strings.Cut(scanner.Text(), ": ")
		if !ok {
			t.Fatalf("not a header line: %q", scanner.Text())
		}
		headers.Set(name, value)
	}
	verify := func(path, signedBody string) error {
		return callbackauth.Verify(public, http.MethodPost, path,
			headers.Get(callbackauth.HeaderTimestamp), headers.Get(callbackauth.HeaderNonce),
			callbackauth.BodyHash([]byte(signedBody)), headers.Get(callbackauth.HeaderSignature))
	}
	if headers.Get(callbackauth.HeaderBodySHA256) != callbackauth.BodyHash([]byte(body)) {
		t.Fatal("the body hash is not the body's")
	}
	if err := verify(viewerPreparePath, body); err != nil {
		t.Fatalf("the node would refuse the prepare: %v", err)
	}
	if verify("/api/v1/internal/blob-key/verify", body) == nil || verify(viewerPreparePath, body+" ") == nil {
		t.Fatal("the signature covers another path or body")
	}

	// Without a callback key there is nothing to sign with.
	rec = httptest.NewRecorder()
	(&standIn{status: map[string]any{}}).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/test/viewer/sign", strings.NewReader(body)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("without -callback-key: %d, want 404", rec.Code)
	}
}
