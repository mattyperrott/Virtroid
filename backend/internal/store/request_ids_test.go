package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// IDs from a request that can't be uuids are answered as the "not found"
// they are, without a query: Postgres refuses them against a uuid column,
// and that refusal used to come back to the caller as a 500.
func TestRequestIDsThatAreNotUUIDsNeverReachTheDatabase(t *testing.T) {
	const (
		good = "11111111-1111-1111-1111-111111111111"
		bad  = "not-a-uuid"
	)
	// Forms uuid.Parse accepts that Postgres may not are refused too.
	malformed := []string{bad, "", "{" + good + "}", "11111111111111111111111111111111", "urn:uuid:" + good}
	for _, id := range malformed {
		checks := []struct {
			name string
			call func(st *Store) error
			want error
		}{
			{"device key, account", func(st *Store) error { _, err := st.DevicePublicKey(context.Background(), id, good); return err }, ErrDeviceNotFound},
			{"device key, device", func(st *Store) error { _, err := st.DevicePublicKey(context.Background(), good, id); return err }, ErrDeviceNotFound},
			{"relay key", func(st *Store) error {
				_, err := st.NotificationRelayPublicKey(context.Background(), good, id)
				return err
			}, ErrDeviceNotFound},
			{"capability key", func(st *Store) error {
				_, _, err := st.RuntimeCapabilityPublicKey(context.Background(), id, "capability-id")
				return err
			}, ErrRuntimeCapability},
			{"session runtime, session", func(st *Store) error {
				return st.RequireSessionRuntime(context.Background(), good, good, id, good)
			}, ErrSessionNotFound},
			{"session runtime, runtime", func(st *Store) error {
				return st.RequireSessionRuntime(context.Background(), good, good, good, id)
			}, ErrSessionNotFound},
			{"capability session runtime", func(st *Store) error {
				return st.RequireSessionRuntimeWithCapability(context.Background(), good, "capability-id", id, good)
			}, ErrSessionNotFound},
			{"relay target", func(st *Store) error {
				_, err := st.ResolveSessionRelayTarget(context.Background(), id, "relay-token", "host-1")
				return err
			}, sql.ErrNoRows},
			{"relay route", func(st *Store) error {
				_, err := st.SessionRelayHost(context.Background(), id, "relay-token")
				return err
			}, sql.ErrNoRows},
			{"notification subscription", func(st *Store) error {
				return st.NotificationSubscriptionActive(context.Background(), good, id)
			}, ErrNotificationSubscription},
		}
		for _, check := range checks {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			err = check.call(&Store{db: db})
			if !errors.Is(err, check.want) {
				t.Errorf("%s with %q: err=%v, want %v", check.name, id, err, check.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("%s with %q: %v", check.name, id, err)
			}
			db.Close()
		}
	}
}

func TestGetHostReportsAMissingHostAsErrHostNotFound(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.ExpectQuery("FROM hosts WHERE id").WithArgs("retired-vm").WillReturnError(sql.ErrNoRows)

	if _, err := (&Store{db: db}).GetHost(context.Background(), "retired-vm"); !errors.Is(err, ErrHostNotFound) {
		t.Fatalf("GetHost of a missing host: err=%v, want %v", err, ErrHostNotFound)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The relay token is spent only where the runtime's node is the one asking.
func TestResolveSessionRelayTargetIsBoundToTheAskingNode(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	sessionID := "33333333-3333-3333-3333-333333333333"
	mock.ExpectQuery(`r\.host_id = \$3`).
		WithArgs(sessionID, hashRelayToken("relay-token"), "other-node").
		WillReturnError(sql.ErrNoRows)

	if _, err := (&Store{db: db}).ResolveSessionRelayTarget(context.Background(), sessionID, "relay-token", "other-node"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("err=%v, want no rows", err)
	}
	if _, err := (&Store{db: db}).ResolveSessionRelayTarget(context.Background(), sessionID, "relay-token", ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("no node: err=%v, want no rows", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
