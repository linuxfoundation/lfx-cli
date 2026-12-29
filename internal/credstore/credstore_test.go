// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package credstore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// newTestStore builds a Store rooted at a temporary directory using the
// insecure (plain-file) backend, so tests never touch the real OS
// keychain.
func newTestStore(t *testing.T) Store {
	t.Helper()
	store, err := New(Options{Insecure: true, StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return store
}

func TestNewRejectsUnavailableBackend(t *testing.T) {
	// Not a real keyring.BackendType on any OS, so this must be rejected
	// regardless of which backends this build's OS actually compiles in
	// (see isAvailableBackend, which checks AvailableBackends() rather
	// than the cross-platform systemBackends list).
	_, err := New(Options{Backend: "totally-bogus-backend", StateDir: t.TempDir()})
	if err == nil {
		t.Fatal("New: got nil error, want unavailable-backend error")
	}
}

func TestCredentialsRoundTrip(t *testing.T) {
	store := newTestStore(t)

	if _, err := store.LoadCredentials(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LoadCredentials before save: got err %v, want ErrNotFound", err)
	}

	want := Credentials{
		RefreshToken:      "refresh-token",
		AccessToken:       "access-token",
		AccessTokenExpiry: time.Now().Add(time.Hour).Truncate(time.Second),
	}
	if err := store.SaveCredentials(want); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}

	got, err := store.LoadCredentials()
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	// AccessTokenExpiry round-trips through JSON, which can change its
	// time.Time representation (e.g. Location) without changing the
	// instant it represents, so compare it with Equal rather than as
	// part of a struct-level != comparison.
	if got.RefreshToken != want.RefreshToken || got.AccessToken != want.AccessToken || !got.AccessTokenExpiry.Equal(want.AccessTokenExpiry) {
		t.Fatalf("LoadCredentials = %+v, want %+v", got, want)
	}

	if err := store.DeleteCredentials(); err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if _, err := store.LoadCredentials(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LoadCredentials after delete: got err %v, want ErrNotFound", err)
	}

	// DeleteCredentials is documented as a no-op when nothing is stored.
	if err := store.DeleteCredentials(); err != nil {
		t.Fatalf("DeleteCredentials on empty store: %v", err)
	}
}

func TestDeviceStateRoundTrip(t *testing.T) {
	store := newTestStore(t)

	if _, err := store.LoadDeviceState(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LoadDeviceState before save: got err %v, want ErrNotFound", err)
	}

	want := DeviceState{
		IDPDomain:   "linuxfoundation-dev.auth0.com",
		Environment: "development",
		Insecure:    true,
	}
	if err := store.SaveDeviceState(want); err != nil {
		t.Fatalf("SaveDeviceState: %v", err)
	}

	got, err := store.LoadDeviceState()
	if err != nil {
		t.Fatalf("LoadDeviceState: %v", err)
	}
	if got != want {
		t.Fatalf("LoadDeviceState = %+v, want %+v", got, want)
	}

	if err := store.DeleteDeviceState(); err != nil {
		t.Fatalf("DeleteDeviceState: %v", err)
	}
	if _, err := store.LoadDeviceState(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("LoadDeviceState after delete: got err %v, want ErrNotFound", err)
	}

	// DeleteDeviceState is documented as a no-op when nothing is stored.
	if err := store.DeleteDeviceState(); err != nil {
		t.Fatalf("DeleteDeviceState on empty store: %v", err)
	}
}

// newStateStore builds a store that can persist device state without
// opening the system keychain. Tests that only exercise state-file
// namespacing use this so they never block on a passphrase prompt.
func newStateStore(t *testing.T, dir string, insecure bool, backend string) *store {
	t.Helper()
	if dir == "" {
		dir = t.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	return &store{stateDir: dir, insecure: insecure, backend: backend}
}

func writeLegacyState(t *testing.T, dir string, state DeviceState) {
	t.Helper()
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		t.Fatalf("marshal legacy state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, stateFileName), data, 0o600); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}
}

func TestNamespacedStateFileName(t *testing.T) {
	tests := []struct {
		name     string
		insecure bool
		backend  string
		want     string
	}{
		{name: "default system", want: "state.json"},
		{name: "insecure", insecure: true, want: "state-insecure.json"},
		{name: "pinned pass", backend: "pass", want: "state-pass.json"},
		{name: "pinned secret-service", backend: "secret-service", want: "state-secret-service.json"},
		{name: "insecure ignores unused pin", insecure: true, backend: "pass", want: "state-insecure.json"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := namespacedStateFileName(tc.insecure, tc.backend); got != tc.want {
				t.Errorf("namespacedStateFileName(%v, %q) = %q, want %q", tc.insecure, tc.backend, got, tc.want)
			}
		})
	}
}

func TestDeviceStateRoundTripWritesInsecureNamespace(t *testing.T) {
	dir := t.TempDir()
	store, err := New(Options{Insecure: true, StateDir: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	want := DeviceState{
		IDPDomain:   "linuxfoundation-dev.auth0.com",
		Environment: "development",
		Insecure:    true,
	}
	if err := store.SaveDeviceState(want); err != nil {
		t.Fatalf("SaveDeviceState: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, insecureStateFileName)); err != nil {
		t.Fatalf("expected %s to exist: %v", insecureStateFileName, err)
	}
	if _, err := os.Stat(filepath.Join(dir, stateFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("insecure SaveDeviceState wrote shared %s; stat err = %v", stateFileName, err)
	}
}

func TestSystemAndInsecureDeviceStateCoexist(t *testing.T) {
	dir := t.TempDir()
	system := newStateStore(t, dir, false, "")
	insecure := newStateStore(t, dir, true, "")

	systemState := DeviceState{
		IDPDomain:   "sso.linuxfoundation.org",
		Environment: "production",
	}
	insecureState := DeviceState{
		IDPDomain:   "linuxfoundation-dev.auth0.com",
		Environment: "development",
		Insecure:    true,
	}

	if err := system.SaveDeviceState(systemState); err != nil {
		t.Fatalf("system SaveDeviceState: %v", err)
	}
	if err := insecure.SaveDeviceState(insecureState); err != nil {
		t.Fatalf("insecure SaveDeviceState: %v", err)
	}

	gotSystem, err := system.LoadDeviceState()
	if err != nil {
		t.Fatalf("system LoadDeviceState: %v", err)
	}
	if gotSystem != systemState {
		t.Errorf("system LoadDeviceState = %+v, want %+v", gotSystem, systemState)
	}

	gotInsecure, err := insecure.LoadDeviceState()
	if err != nil {
		t.Fatalf("insecure LoadDeviceState: %v", err)
	}
	if gotInsecure != insecureState {
		t.Errorf("insecure LoadDeviceState = %+v, want %+v", gotInsecure, insecureState)
	}

	if err := insecure.DeleteDeviceState(); err != nil {
		t.Fatalf("insecure DeleteDeviceState: %v", err)
	}
	if _, err := insecure.LoadDeviceState(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("insecure LoadDeviceState after delete: got err %v, want ErrNotFound", err)
	}
	gotSystem, err = system.LoadDeviceState()
	if err != nil {
		t.Fatalf("system LoadDeviceState after insecure delete: %v", err)
	}
	if gotSystem != systemState {
		t.Errorf("system state after insecure delete = %+v, want %+v", gotSystem, systemState)
	}
}

func TestPinnedBackendDeviceStateCoexists(t *testing.T) {
	dir := t.TempDir()
	unpinned := newStateStore(t, dir, false, "")
	pinnedPass := newStateStore(t, dir, false, "pass")
	pinnedSecret := newStateStore(t, dir, false, "secret-service")
	insecure := newStateStore(t, dir, true, "")

	unpinnedState := DeviceState{IDPDomain: "sso.linuxfoundation.org", Environment: "production"}
	passState := DeviceState{IDPDomain: "linuxfoundation-dev.auth0.com", Environment: "development", Backend: "pass"}
	secretState := DeviceState{IDPDomain: "linuxfoundation-staging.auth0.com", Environment: "staging", Backend: "secret-service"}
	insecureState := DeviceState{IDPDomain: "linuxfoundation-dev.auth0.com", Environment: "development", Insecure: true}

	for _, save := range []struct {
		store *store
		state DeviceState
	}{
		{unpinned, unpinnedState},
		{pinnedPass, passState},
		{pinnedSecret, secretState},
		{insecure, insecureState},
	} {
		if err := save.store.SaveDeviceState(save.state); err != nil {
			t.Fatalf("SaveDeviceState(%+v): %v", save.state, err)
		}
	}

	for _, load := range []struct {
		name  string
		store *store
		want  DeviceState
	}{
		{"unpinned", unpinned, unpinnedState},
		{"pass", pinnedPass, passState},
		{"secret-service", pinnedSecret, secretState},
		{"insecure", insecure, insecureState},
	} {
		got, err := load.store.LoadDeviceState()
		if err != nil {
			t.Fatalf("%s LoadDeviceState: %v", load.name, err)
		}
		if got != load.want {
			t.Errorf("%s LoadDeviceState = %+v, want %+v", load.name, got, load.want)
		}
	}

	if err := pinnedPass.DeleteDeviceState(); err != nil {
		t.Fatalf("pass DeleteDeviceState: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state-pass.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state-pass.json still present after delete; stat err = %v", err)
	}
	gotUnpinned, err := unpinned.LoadDeviceState()
	if err != nil {
		t.Fatalf("unpinned LoadDeviceState after pass delete: %v", err)
	}
	if gotUnpinned != unpinnedState {
		t.Errorf("unpinned state after pass delete = %+v, want %+v", gotUnpinned, unpinnedState)
	}

	gotSecret, err := pinnedSecret.LoadDeviceState()
	if err != nil {
		t.Fatalf("secret-service LoadDeviceState after pass delete: %v", err)
	}
	if gotSecret != secretState {
		t.Errorf("secret-service state after pass delete = %+v, want %+v", gotSecret, secretState)
	}
}

func TestLegacyInsecureStateFallback(t *testing.T) {
	dir := t.TempDir()
	insecure := newStateStore(t, dir, true, "")
	system := newStateStore(t, dir, false, "")

	legacy := DeviceState{
		IDPDomain:   "linuxfoundation-dev.auth0.com",
		Environment: "development",
		Insecure:    true,
	}
	writeLegacyState(t, dir, legacy)

	got, err := insecure.LoadDeviceState()
	if err != nil {
		t.Fatalf("insecure LoadDeviceState fallback: %v", err)
	}
	if got != legacy {
		t.Errorf("insecure LoadDeviceState = %+v, want legacy %+v", got, legacy)
	}

	// The leftover shared file belongs to the insecure backend, so the
	// system store still sees it on state.json; callers must treat the
	// Insecure mismatch as untrusted. Load itself does not hide a file
	// that occupies this backend's namespaced path.
	gotSystem, err := system.LoadDeviceState()
	if err != nil {
		t.Fatalf("system LoadDeviceState leftover: %v", err)
	}
	if !gotSystem.Insecure {
		t.Fatalf("system LoadDeviceState = %+v, want leftover insecure legacy state", gotSystem)
	}
}

func TestLegacySystemStateNotAdoptedByInsecure(t *testing.T) {
	dir := t.TempDir()
	insecure := newStateStore(t, dir, true, "")

	writeLegacyState(t, dir, DeviceState{
		IDPDomain:   "sso.linuxfoundation.org",
		Environment: "production",
	})

	if _, err := insecure.LoadDeviceState(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("insecure LoadDeviceState: got err %v, want ErrNotFound (legacy state belongs to the system backend)", err)
	}
}

func TestLegacyPinnedStateFallback(t *testing.T) {
	dir := t.TempDir()
	pinned := newStateStore(t, dir, false, "pass")
	unpinned := newStateStore(t, dir, false, "")

	legacy := DeviceState{
		IDPDomain:   "linuxfoundation-dev.auth0.com",
		Environment: "development",
		Backend:     "pass",
	}
	writeLegacyState(t, dir, legacy)

	got, err := pinned.LoadDeviceState()
	if err != nil {
		t.Fatalf("pinned LoadDeviceState fallback: %v", err)
	}
	if got != legacy {
		t.Errorf("pinned LoadDeviceState = %+v, want %+v", got, legacy)
	}

	// Unpinned system storage uses state.json as its namespaced file, so
	// it still loads the leftover pinned state; callers enforce the pin.
	gotUnpinned, err := unpinned.LoadDeviceState()
	if err != nil {
		t.Fatalf("unpinned LoadDeviceState leftover: %v", err)
	}
	if gotUnpinned != legacy {
		t.Errorf("unpinned LoadDeviceState = %+v, want leftover %+v", gotUnpinned, legacy)
	}
}

func TestPinnedBackendAdoptsUnpinnedLegacyState(t *testing.T) {
	dir := t.TempDir()
	pinned := newStateStore(t, dir, false, "pass")

	legacy := DeviceState{
		IDPDomain:   "sso.linuxfoundation.org",
		Environment: "production",
	}
	writeLegacyState(t, dir, legacy)

	got, err := pinned.LoadDeviceState()
	if err != nil {
		t.Fatalf("pinned LoadDeviceState unpinned fallback: %v", err)
	}
	if got != legacy {
		t.Errorf("pinned LoadDeviceState = %+v, want %+v", got, legacy)
	}

	// Saving pinned state must not delete the unpinned system login's
	// state.json: those credentials may live in a different keyring
	// backend.
	pinnedState := DeviceState{
		IDPDomain:   "linuxfoundation-dev.auth0.com",
		Environment: "development",
		Backend:     "pass",
	}
	if err := pinned.SaveDeviceState(pinnedState); err != nil {
		t.Fatalf("pinned SaveDeviceState: %v", err)
	}
	unpinned := newStateStore(t, dir, false, "")
	gotUnpinned, err := unpinned.LoadDeviceState()
	if err != nil {
		t.Fatalf("unpinned LoadDeviceState after pinned save: %v", err)
	}
	if gotUnpinned != legacy {
		t.Errorf("unpinned state after pinned save = %+v, want %+v", gotUnpinned, legacy)
	}
}

func TestSaveMigratesOwnedLegacyState(t *testing.T) {
	dir := t.TempDir()
	insecure := newStateStore(t, dir, true, "")

	writeLegacyState(t, dir, DeviceState{
		IDPDomain:   "linuxfoundation-dev.auth0.com",
		Environment: "development",
		Insecure:    true,
	})

	updated := DeviceState{
		IDPDomain:   "linuxfoundation-staging.auth0.com",
		Environment: "staging",
		Insecure:    true,
	}
	if err := insecure.SaveDeviceState(updated); err != nil {
		t.Fatalf("SaveDeviceState: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, stateFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned legacy %s still present after namespaced save; stat err = %v", stateFileName, err)
	}
	got, err := insecure.LoadDeviceState()
	if err != nil {
		t.Fatalf("LoadDeviceState: %v", err)
	}
	if got != updated {
		t.Errorf("LoadDeviceState = %+v, want %+v", got, updated)
	}

	system := newStateStore(t, dir, false, "")
	if _, err := system.LoadDeviceState(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("system LoadDeviceState after insecure migrate: got err %v, want ErrNotFound", err)
	}
}

func TestDeleteInsecureStateLeavesSystemState(t *testing.T) {
	dir := t.TempDir()
	system := newStateStore(t, dir, false, "")
	insecure := newStateStore(t, dir, true, "")

	systemState := DeviceState{IDPDomain: "sso.linuxfoundation.org", Environment: "production"}
	if err := system.SaveDeviceState(systemState); err != nil {
		t.Fatalf("system SaveDeviceState: %v", err)
	}
	if err := insecure.SaveDeviceState(DeviceState{
		IDPDomain:   "linuxfoundation-dev.auth0.com",
		Environment: "development",
		Insecure:    true,
	}); err != nil {
		t.Fatalf("insecure SaveDeviceState: %v", err)
	}

	if err := insecure.DeleteDeviceState(); err != nil {
		t.Fatalf("insecure DeleteDeviceState: %v", err)
	}
	got, err := system.LoadDeviceState()
	if err != nil {
		t.Fatalf("system LoadDeviceState: %v", err)
	}
	if got != systemState {
		t.Errorf("system state = %+v, want %+v", got, systemState)
	}
}

func TestNewWiresNamespacedStateFiles(t *testing.T) {
	dir := t.TempDir()
	insecure, err := New(Options{Insecure: true, StateDir: dir})
	if err != nil {
		t.Fatalf("New insecure: %v", err)
	}
	if err := insecure.SaveDeviceState(DeviceState{
		IDPDomain:   "linuxfoundation-dev.auth0.com",
		Environment: "development",
		Insecure:    true,
	}); err != nil {
		t.Fatalf("insecure SaveDeviceState: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, insecureStateFileName)); err != nil {
		t.Fatalf("New(Insecure) did not write %s: %v", insecureStateFileName, err)
	}

	system, err := New(Options{StateDir: dir})
	if err != nil {
		t.Skipf("system keyring unavailable: %v", err)
	}
	systemState := DeviceState{IDPDomain: "sso.linuxfoundation.org", Environment: "production"}
	if err := system.SaveDeviceState(systemState); err != nil {
		t.Fatalf("system SaveDeviceState: %v", err)
	}

	gotInsecure, err := insecure.LoadDeviceState()
	if err != nil {
		t.Fatalf("insecure LoadDeviceState: %v", err)
	}
	if gotInsecure.Environment != "development" {
		t.Errorf("insecure environment = %q, want development", gotInsecure.Environment)
	}
	gotSystem, err := system.LoadDeviceState()
	if err != nil {
		t.Fatalf("system LoadDeviceState: %v", err)
	}
	if gotSystem != systemState {
		t.Errorf("system state = %+v, want %+v", gotSystem, systemState)
	}

	var pinnedName string
	for _, b := range AvailableBackends() {
		pinned, err := New(Options{Backend: b.Name, StateDir: dir})
		if err != nil {
			continue
		}
		pinnedName = b.Name
		pinnedState := DeviceState{
			IDPDomain:   "linuxfoundation-staging.auth0.com",
			Environment: "staging",
			Backend:     b.Name,
		}
		if err := pinned.SaveDeviceState(pinnedState); err != nil {
			t.Fatalf("pinned SaveDeviceState: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "state-"+b.Name+".json")); err != nil {
			t.Fatalf("pinned backend did not write state-%s.json: %v", b.Name, err)
		}
		gotPinned, err := pinned.LoadDeviceState()
		if err != nil {
			t.Fatalf("pinned LoadDeviceState: %v", err)
		}
		if gotPinned != pinnedState {
			t.Errorf("pinned state = %+v, want %+v", gotPinned, pinnedState)
		}
		gotSystem, err = system.LoadDeviceState()
		if err != nil {
			t.Fatalf("system LoadDeviceState after pinned save: %v", err)
		}
		if gotSystem != systemState {
			t.Errorf("system state after pinned save = %+v, want %+v", gotSystem, systemState)
		}
		break
	}
	if pinnedName == "" {
		t.Log("no pinned system backend could be opened; skipped pinned New() wiring check")
	}
}

func TestValidAccessToken(t *testing.T) {
	tests := []struct {
		name  string
		creds Credentials
		want  bool
	}{
		{
			name:  "no access token",
			creds: Credentials{AccessTokenExpiry: time.Now().Add(time.Hour)},
			want:  false,
		},
		{
			name:  "expired",
			creds: Credentials{AccessToken: "tok", AccessTokenExpiry: time.Now().Add(-time.Minute)},
			want:  false,
		},
		{
			name:  "within clock-skew buffer of expiry",
			creds: Credentials{AccessToken: "tok", AccessTokenExpiry: time.Now().Add(10 * time.Second)},
			want:  false,
		},
		{
			name:  "valid",
			creds: Credentials{AccessToken: "tok", AccessTokenExpiry: time.Now().Add(time.Hour)},
			want:  true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.creds.ValidAccessToken(); got != tc.want {
				t.Errorf("ValidAccessToken() = %v, want %v", got, tc.want)
			}
		})
	}
}
