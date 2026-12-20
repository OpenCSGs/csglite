package config

import (
	"context"
	"errors"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"
)

func sampleOAuthSession() *OAuthSession {
	return &OAuthSession{
		ID:                 "grant-1",
		ServerURL:          "https://opencsg-stg.com/",
		Issuer:             "https://opencsg-stg.com",
		ClientID:           DefaultOAuthClientID,
		TokenEndpoint:      "https://opencsg-stg.com/api/v1/oauth/token",
		RevocationEndpoint: "https://opencsg-stg.com/api/v1/oauth/revoke",
		AccessToken:        "at-1",
		RefreshToken:       "csg_rt_1",
		ExpiresAt:          time.Now().UTC().Add(30 * time.Minute).Truncate(time.Second),
		Scope:              "*",
		UserUUID:           "user-uuid-1",
		Username:           "alice",
	}
}

func TestOAuthStoreSaveLoadDelete(t *testing.T) {
	dir := t.TempDir()
	store := NewOAuthStore(dir)
	ctx := context.Background()

	got, err := store.Load()
	if err != nil || got != nil {
		t.Fatalf("empty Load() = (%+v, %v), want (nil, nil)", got, err)
	}

	want := sampleOAuthSession()
	prev, err := store.Save(ctx, want)
	if err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	if prev != nil {
		t.Fatalf("expected nil previous session, got %+v", prev)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(store.Path())
		if err != nil {
			t.Fatalf("Stat() error = %v", err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("session file mode = %o, want 0600", mode)
		}
	}

	got, err = store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got == nil || !got.Valid() {
		t.Fatalf("loaded session invalid: %+v", got)
	}
	if got.ServerURL != "https://opencsg-stg.com" || !got.MatchesServer("https://opencsg-stg.com/") {
		t.Fatalf("ServerURL normalization failed: %q", got.ServerURL)
	}
	if got.AccessToken != want.AccessToken || got.RefreshToken != want.RefreshToken || got.UserUUID != want.UserUUID {
		t.Fatalf("loaded session mismatch: got %+v", got)
	}

	deletedPrev, err := store.Delete(ctx)
	if err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if deletedPrev == nil || deletedPrev.RefreshToken != want.RefreshToken {
		t.Fatalf("Delete() previous = %+v, want %q", deletedPrev, want.RefreshToken)
	}
	after, err := store.Load()
	if err != nil || after != nil {
		t.Fatalf("Load() after Delete = (%+v, %v), want (nil, nil)", after, err)
	}
}

func TestOAuthStoreReplaceCAS(t *testing.T) {
	store := NewOAuthStore(t.TempDir())
	ctx := context.Background()

	initial := sampleOAuthSession()
	if _, err := store.Save(ctx, initial); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	rotated := initial.Clone()
	rotated.AccessToken = "at-2"
	rotated.RefreshToken = "csg_rt_2"

	if _, err := store.Replace(ctx, initial, rotated); err != nil {
		t.Fatalf("Replace(matching) error = %v", err)
	}

	// Re-using the stale expected snapshot must fail with ErrOAuthSessionChanged.
	staleNext := initial.Clone()
	staleNext.AccessToken = "at-stale"
	staleNext.RefreshToken = "csg_rt_stale"
	if _, err := store.Replace(ctx, initial, staleNext); !errors.Is(err, ErrOAuthSessionChanged) {
		t.Fatalf("Replace(stale) error = %v, want ErrOAuthSessionChanged", err)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if loaded.RefreshToken != "csg_rt_2" {
		t.Fatalf("RefreshToken = %q, want csg_rt_2", loaded.RefreshToken)
	}
}

func TestOAuthStoreConcurrentLockSerialization(t *testing.T) {
	store := NewOAuthStore(t.TempDir())
	ctx := context.Background()

	var (
		mu       sync.Mutex
		inFlight int
		maxSeen  int
		wg       sync.WaitGroup
	)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lock, err := store.LockRefresh(ctx)
			if err != nil {
				t.Errorf("LockRefresh() error = %v", err)
				return
			}
			mu.Lock()
			inFlight++
			if inFlight > maxSeen {
				maxSeen = inFlight
			}
			mu.Unlock()

			time.Sleep(15 * time.Millisecond)

			mu.Lock()
			inFlight--
			mu.Unlock()
			_ = lock.Close()
		}()
	}
	wg.Wait()
	if maxSeen != 1 {
		t.Fatalf("LockRefresh allowed %d concurrent holders, want 1", maxSeen)
	}
}

func TestEffectiveOAuthClientID(t *testing.T) {
	t.Setenv(EnvOAuthClientID, "")
	if got := EffectiveOAuthClientID(); got != DefaultOAuthClientID {
		t.Fatalf("default client_id = %q, want %q", got, DefaultOAuthClientID)
	}
	t.Setenv(EnvOAuthClientID, "custom-client")
	if got := EffectiveOAuthClientID(); got != "custom-client" {
		t.Fatalf("env client_id = %q, want custom-client", got)
	}
}
