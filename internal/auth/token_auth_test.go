package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeLookup struct {
	found   bool
	userID  int64
	touched bool
	err     error
}

func (f *fakeLookup) FindActiveByHash(_ context.Context, _ string) (int64, int64, string, string, error) {
	if f.err != nil {
		return 0, 0, "", "", f.err
	}
	if !f.found {
		return 0, 0, "", "", nil
	}
	return 7, f.userID, "alice", "developer", nil
}

func (f *fakeLookup) TouchLastUsed(_ context.Context, _ int64, _ time.Duration) error {
	f.touched = true
	return nil
}

func TestTokenAuthenticator_RejectsMalformedWithoutLookup(t *testing.T) {
	lk := &fakeLookup{found: true, userID: 1}
	a := &TokenAuthenticator{Lookup: lk}
	if _, _, _, err := a.Authenticate(context.Background(), "not-a-token"); !errors.Is(err, ErrInvalidAccessToken) {
		t.Fatalf("err = %v, want ErrInvalidAccessToken", err)
	}
	if lk.touched {
		t.Error("malformed token should not reach the store")
	}
}

func TestTokenAuthenticator_NotFound(t *testing.T) {
	a := &TokenAuthenticator{Lookup: &fakeLookup{found: false}}
	raw, _, _, _ := GenerateAccessToken()
	if _, _, _, err := a.Authenticate(context.Background(), raw); !errors.Is(err, ErrInvalidAccessToken) {
		t.Fatalf("err = %v, want ErrInvalidAccessToken", err)
	}
}

func TestTokenAuthenticator_StoreErrorIsNotAuthError(t *testing.T) {
	boom := errors.New("db down")
	a := &TokenAuthenticator{Lookup: &fakeLookup{err: boom}}
	raw, _, _, _ := GenerateAccessToken()
	_, _, _, err := a.Authenticate(context.Background(), raw)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the store error (must not be masked as 401)", err)
	}
}

func TestTokenAuthenticator_Success(t *testing.T) {
	lk := &fakeLookup{found: true, userID: 42}
	a := &TokenAuthenticator{Lookup: lk}
	raw, _, _, _ := GenerateAccessToken()
	uid, name, role, err := a.Authenticate(context.Background(), raw)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if uid != 42 || name != "alice" || role != "developer" {
		t.Errorf("identity = %d/%q/%q", uid, name, role)
	}
	if !lk.touched {
		t.Error("last_used_at was not touched")
	}
}
