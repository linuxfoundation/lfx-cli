// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package commands implements the lfx CLI subcommands.
package commands

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-cli/internal/credstore"
	"github.com/urfave/cli/v3"
	"golang.org/x/oauth2"
)

// insecureStorageFlagName is the auth command group's flag controlling
// whether credentials bypass the system keychain in favor of a plain,
// unencrypted file.
const insecureStorageFlagName = "insecure-storage"

// backendFlagName is the auth command group's flag pinning
// credential storage to a single system keyring backend (see
// `lfx auth backends`), instead of letting keyring.Open silently pick
// whichever backend currently opens. Mutually exclusive with
// --insecure-storage; credStoreFromCommand rejects passing both.
const backendFlagName = "backend"

// Flag names shared by the login command.
const (
	webFlagName       = "web"
	withTokenFlagName = "with-token"
	envFlagName       = "env"
)

// CredentialStoreFlags are the --insecure-storage and --backend flags
// used by credStoreFromCommand. They are registered on the root `lfx`
// command in cmd/lfx/main.go (rather than per-subcommand) so they're
// inherited via cmd.Bool/cmd.String without redeclaration wherever
// they're needed -- both the auth-specific commands and API/method calls.
var CredentialStoreFlags = []cli.Flag{
	&cli.BoolFlag{
		Name:  insecureStorageFlagName,
		Usage: "Store & retrieve credentials in a plain (unencrypted) file instead of the system backend",
	},
	&cli.StringFlag{
		Name:  backendFlagName,
		Usage: "Pin credential storage to a specific system backend (see 'lfx auth backends'); mutually exclusive with --insecure-storage",
	},
}

// scopes requested during the device code flow. offline_access is required
// to receive a refresh token; the rest identify the user for `auth status`.
var loginScopes = []string{"openid", "profile", "email", "offline_access"}

// NewAuthCommand builds the `lfx auth` command group with its subcommands.
//
// --insecure-storage and --backend (registered on the root `lfx` command;
// see CredentialStoreFlags) control credential storage for all
// subcommands here. --insecure-storage controls whether credentials
// bypass the system backend in favor of credstore's plain (unencrypted)
// file fallback, e.g. for headless/CI use. --backend pins credential
// storage to a single system backend rather than letting keyring.Open
// silently pick whichever one currently opens; see
// credstore.DeviceState.Backend for why that matters once a login has
// pinned one.
func NewAuthCommand() *cli.Command {
	return &cli.Command{
		Name:  "auth",
		Usage: "Manage authentication with the LFX platform",
		Commands: []*cli.Command{
			newAuthLoginCommand(),
			newAuthTokenCommand(),
			newAuthStatusCommand(),
			newAuthLogoutCommand(),
			newAuthBackendsCommand(),
			newAuthEnvironmentsCommand(),
		},
	}
}

// credStoreFromCommand builds a credstore.Store using the group-level
// --insecure-storage and --backend flags, however deep in the
// `auth` subcommand tree cmd is.
func credStoreFromCommand(cmd *cli.Command) (credstore.Store, error) {
	insecure := cmd.Bool(insecureStorageFlagName)
	backend := cmd.String(backendFlagName)
	if insecure && backend != "" {
		return nil, fmt.Errorf("--%s cannot be combined with --%s", backendFlagName, insecureStorageFlagName)
	}
	return credstore.New(credstore.Options{Insecure: insecure, Backend: backend})
}

func newAuthLoginCommand() *cli.Command {
	return &cli.Command{
		Name:  "login",
		Usage: "Log in to the LFX platform via the Auth0 Device Code flow",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    webFlagName,
				Aliases: []string{"w"},
				Usage:   "Automatically open the verification URL in the default browser",
			},
			&cli.BoolFlag{
				Name:  withTokenFlagName,
				Usage: "Read a refresh token from stdin instead of performing the interactive Device Code flow",
			},
			&cli.StringFlag{
				Name:  envFlagName,
				Usage: "Target environment; see 'lfx auth environments' for accepted values",
				Value: string(envProduction),
			},
		},
		Action: runAuthLogin,
	}
}

func runAuthLogin(ctx context.Context, cmd *cli.Command) error {
	store, err := credStoreFromCommand(cmd)
	if err != nil {
		return err
	}

	env := normalizeEnvironment(cmd.String(envFlagName))
	domain, clientID, err := resolveEnvironment(env)
	if err != nil {
		return err
	}
	insecure := cmd.Bool(insecureStorageFlagName)
	backend := cmd.String(backendFlagName)

	if cmd.Bool(withTokenFlagName) {
		return loginWithToken(store, env, domain, insecure, backend)
	}

	return loginWithDeviceCode(ctx, cmd, domain, clientID, store, env, insecure, backend)
}

// loginWithToken implements `--with-token`: it reads a refresh token from
// stdin (one line, trimmed) for headless/CI use, e.g.
// `echo "$REFRESH_TOKEN" | lfx auth login --with-token`. No access token is
// cached; the next `lfx auth token` call exchanges the refresh token for
// one.
func loginWithToken(store credstore.Store, env authEnvironment, domain string, insecure bool, backend string) error {
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read refresh token from stdin: %w", err)
	}
	refreshToken := strings.TrimSpace(line)
	if refreshToken == "" {
		return errors.New("no refresh token provided on stdin")
	}

	if err := persistLogin(
		store,
		credstore.Credentials{RefreshToken: refreshToken},
		credstore.DeviceState{IDPDomain: domain, Environment: string(env), Insecure: insecure, Backend: backend},
	); err != nil {
		return err
	}

	fmt.Println("Logged in with a supplied refresh token.")
	return nil
}

// loginWithDeviceCode performs the interactive Auth0 Device Code flow:
// request a device code, show the user code and verification URL
// (optionally opening it in a browser), then poll until the user completes
// or the flow expires/is denied.
func loginWithDeviceCode(
	ctx context.Context,
	cmd *cli.Command,
	domain, clientID string,
	store credstore.Store,
	env authEnvironment,
	insecure bool,
	backend string,
) error {
	audience, err := defaultAudienceForEnvironment(env)
	if err != nil {
		return err
	}
	cfg := &oauth2.Config{
		ClientID: clientID,
		Scopes:   loginScopes,
		Endpoint: oauth2.Endpoint{
			DeviceAuthURL: "https://" + domain + "/oauth/device/code",
			TokenURL:      "https://" + domain + "/oauth/token",
			AuthStyle:     oauth2.AuthStyleInParams,
		},
	}
	opts := []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("audience", audience)}
	resp, err := cfg.DeviceAuth(ctx, opts...)
	if err != nil {
		return idpError("request device code", err)
	}

	if err := printDeviceCodeInstructions(os.Stdout, resp, cmd.Bool(webFlagName)); err != nil {
		return fmt.Errorf("display login instructions: %w", err)
	}
	fmt.Println("Waiting for authentication...")

	// DeviceAccessToken blocks until the user completes or rejects the
	// flow, polling at the interval Auth0 specified (honoring "slow_down"
	// backoff), bounded by the device code's own expiry.
	token, err := cfg.DeviceAccessToken(ctx, resp)
	if err != nil {
		// DeviceAccessToken derives its polling deadline from the device
		// code's expiry (RFC 8628 "expires_in") and, once that elapses,
		// returns a bare context.DeadlineExceeded instead of waiting for
		// one more poll where the server would otherwise answer
		// error=expired_token itself. Both mean the same thing -- the
		// device code's verification window ran out, not a token or
		// network timeout -- so both map to the same message.
		var retrieveErr *oauth2.RetrieveError
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return errors.New("timed out waiting for login")
		case errors.As(err, &retrieveErr) && retrieveErr.ErrorCode == "expired_token":
			return errors.New("timed out waiting for login")
		case errors.As(err, &retrieveErr) && retrieveErr.ErrorCode == "access_denied":
			return errors.New("login was denied")
		default:
			return idpError("unexpected error waiting for login", err)
		}
	}

	// offline_access was requested (see loginScopes), but Auth0 does not
	// guarantee a refresh_token is issued -- e.g. a custom API/audience
	// can have offline access disabled server-side regardless of the
	// scopes requested. Persisting an empty refresh token here would let
	// `lfx auth login` report success for a session that silently stops
	// working (or worse, is treated as logged-in with no way to refresh)
	// as soon as the cached access token expires, so fail loudly instead.
	if token.RefreshToken == "" {
		return errors.New("login did not receive a refresh token; offline access may be disabled for this API")
	}

	if err := persistLogin(
		store,
		credstore.Credentials{
			RefreshToken:      token.RefreshToken,
			AccessToken:       token.AccessToken,
			AccessTokenExpiry: token.Expiry,
		},
		credstore.DeviceState{IDPDomain: domain, Environment: string(env), Insecure: insecure, Backend: backend},
	); err != nil {
		return err
	}

	fmt.Println("Login successful.")
	if idToken, ok := token.Extra("id_token").(string); ok {
		if identity := identityFromIDToken(idToken); identity != "" {
			fmt.Printf("Logged in as %s.\n", identity)
		}
	}
	return nil
}

// loadDeviceStateForBackend loads the persisted device state and validates
// it against the current invocation before returning it:
//
//   - state.Insecure must match cmd's --insecure-storage flag. Device state
//     is namespaced per credential backend (see credstore.DeviceState),
//     but a leftover shared state.json or a tampered file can still
//     disagree with this invocation -- trusting it here would silently mix
//     a refresh token from one backend with IdP/environment metadata
//     written for the other.
//   - if state.Backend was pinned (non-empty; see
//     credstore.DeviceState.Backend), it must match cmd's --backend
//     flag. Unlike Insecure, an unpinned state.Backend ("") can't be
//     checked at all: keyring.Open can silently land on a different system
//     backend across invocations, and once it does there's no recorded
//     value to compare against.
//   - the IdP domain implied by state.Environment (via resolveEnvironment,
//     the source of truth) must match the persisted state.IDPDomain,
//     guarding against a tampered or corrupted state.json redirecting a
//     refresh request -- and its long-lived refresh token -- to another
//     host.
//
// On success it returns the state along with the trusted domain and client
// ID to use for any Auth0 request (always resolveEnvironment's values,
// never the persisted ones).
func loadDeviceStateForBackend(store credstore.Store, cmd *cli.Command) (state credstore.DeviceState, domain, clientID string, err error) {
	state, err = store.LoadDeviceState()
	if err != nil {
		return credstore.DeviceState{}, "", "", err
	}

	if state.Insecure != cmd.Bool(insecureStorageFlagName) {
		return credstore.DeviceState{}, "", "", fmt.Errorf(
			"stored login state belongs to %s; pass %s to match, or run `lfx auth login` again",
			backendDescription(state.Insecure), insecureStorageUsageHint(state.Insecure),
		)
	}
	if state.Backend != "" && state.Backend != cmd.String(backendFlagName) {
		return credstore.DeviceState{}, "", "", fmt.Errorf(
			"stored login was pinned to keyring backend %q; pass --%s=%s to match, or run `lfx auth login --%s=%s` again",
			state.Backend, backendFlagName, state.Backend, backendFlagName, state.Backend,
		)
	}

	domain, clientID, err = resolveEnvironment(normalizeEnvironment(state.Environment))
	if err != nil {
		return credstore.DeviceState{}, "", "", err
	}
	if domain != state.IDPDomain {
		return credstore.DeviceState{}, "", "", fmt.Errorf(
			"stored IdP domain %q does not match %q for environment %q; run `lfx auth login` again",
			state.IDPDomain, domain, state.Environment,
		)
	}

	return state, domain, clientID, nil
}

// backendDescription renders a human-readable name for a credential
// backend, for use in error messages.
func backendDescription(insecure bool) string {
	if insecure {
		return "the plain-file (--insecure-storage) backend"
	}
	return "the system backend"
}

// insecureStorageUsageHint renders the flag (or its absence) needed to
// select the given backend, for use in error messages.
func insecureStorageUsageHint(insecure bool) string {
	if insecure {
		return "--insecure-storage"
	}
	return "no --insecure-storage"
}

// stateMatchesInvocation reports whether state was written by an
// invocation using the same --insecure-storage and (if pinned)
// --backend as cmd, i.e. whether it's safe to trust this backend's
// device state for this invocation. See loadDeviceStateForBackend for the
// same checks used when actually consuming the state.
func stateMatchesInvocation(state credstore.DeviceState, cmd *cli.Command) bool {
	if state.Insecure != cmd.Bool(insecureStorageFlagName) {
		return false
	}
	return state.Backend == "" || state.Backend == cmd.String(backendFlagName)
}

// stateMismatchReason renders a human-readable explanation of why
// stateMatchesInvocation returned false for state and cmd, for use in the
// advisory notes `status` and `logout` print instead of erroring outright
// (unlike loadDeviceStateForBackend, which does treat this as fatal).
// Distinguishing the two causes matters: backendDescription(state.Insecure)
// alone describes only the Insecure mismatch and, for a --backend pin
// mismatch where Insecure actually matches, would misleadingly reuse the
// current invocation's own backend name and omit the --backend value
// needed to fix it.
func stateMismatchReason(state credstore.DeviceState, cmd *cli.Command) string {
	if state.Insecure != cmd.Bool(insecureStorageFlagName) {
		return fmt.Sprintf("%s (pass %s to match)", backendDescription(state.Insecure), insecureStorageUsageHint(state.Insecure))
	}
	return fmt.Sprintf("keyring backend %q pinned at login (pass --%s=%s to match)", state.Backend, backendFlagName, state.Backend)
}

// persistLogin saves creds and state as a pair. The two writes are not
// atomic: if SaveDeviceState fails after SaveCredentials succeeds, the
// just-saved credentials are rolled back (deleted) rather than left paired
// with stale or missing environment metadata, which could otherwise send a
// later refresh to the wrong Auth0 tenant.
//
// This rollback is a delete, not a restore: on a re-login (the user was
// already authenticated), SaveCredentials has already overwritten the
// prior working credentials before SaveDeviceState is attempted, so a
// SaveDeviceState failure here logs the user out rather than leaving the
// previous, still-valid session in place. This is considered acceptable:
// the failure mode requires the device-state write to fail (e.g. disk
// full or permissions) immediately after a credentials write succeeded,
// and the fix -- snapshotting and restoring prior credentials instead of
// deleting -- adds meaningful complexity for a narrow, easily-recovered
// case (rerun `lfx auth login`).
func persistLogin(store credstore.Store, creds credstore.Credentials, state credstore.DeviceState) error {
	if err := store.SaveCredentials(creds); err != nil {
		return fmt.Errorf("save credentials: %w", err)
	}
	if err := store.SaveDeviceState(state); err != nil {
		if delErr := store.DeleteCredentials(); delErr != nil {
			return fmt.Errorf("save device state: %w (and rollback of saved credentials also failed: %v)", err, delErr)
		}
		return fmt.Errorf("save device state: %w", err)
	}
	return nil
}

// loadStoredCredentials builds a credstore.Store for cmd and loads its
// credentials, returning (creds, false, nil) when none are stored
// (credstore.ErrNotFound) instead of treating that as an error, since
// callers report "not logged in" differently.
func loadStoredCredentials(cmd *cli.Command) (store credstore.Store, creds credstore.Credentials, found bool, err error) {
	store, err = credStoreFromCommand(cmd)
	if err != nil {
		return nil, credstore.Credentials{}, false, err
	}
	creds, err = store.LoadCredentials()
	if errors.Is(err, credstore.ErrNotFound) {
		return store, credstore.Credentials{}, false, nil
	}
	if err != nil {
		return nil, credstore.Credentials{}, false, err
	}
	return store, creds, true, nil
}

func newAuthTokenCommand() *cli.Command {
	return &cli.Command{
		Name:  "token",
		Usage: "Print a valid access token for the LFX platform",
		Action: func(ctx context.Context, cmd *cli.Command) error {
			token, _, err := resolveAccessToken(ctx, cmd)
			if err != nil {
				return err
			}
			fmt.Println(token)
			return nil
		},
	}
}

// resolveAccessToken returns a valid access token for the current login,
// refreshing it (and persisting the refreshed credentials) if the cached
// one is missing or expired. It also returns the login environment, so
// callers (e.g. `lfx api`) can compute the environment's compiled-in
// default audience (see defaultAudienceForEnvironment) themselves, rather
// than trusting anything persisted in device state. Both `lfx auth token`
// and `lfx api` share this single code path so their refresh, error, and
// credential-persistence behavior never drifts apart.
func resolveAccessToken(ctx context.Context, cmd *cli.Command) (token string, env authEnvironment, err error) {
	store, creds, found, err := loadStoredCredentials(cmd)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", errors.New("not logged in; run `lfx auth login` first")
	}

	// Validate the persisted device state (insecure-storage and
	// --backend pinning) before trusting or returning anything from
	// creds, including the ValidAccessToken fast path below -- otherwise
	// omitting a pinned --backend could still open some other
	// auto-detected backend and return its cached token, defeating the
	// pin.
	state, domain, clientID, err := loadDeviceStateForBackend(store, cmd)
	if err != nil {
		return "", "", fmt.Errorf("load device state: %w", err)
	}

	if creds.ValidAccessToken() {
		return creds.AccessToken, normalizeEnvironment(state.Environment), nil
	}

	if creds.RefreshToken == "" {
		return "", "", errors.New("no refresh token available; run `lfx auth login` again")
	}

	cfg := &oauth2.Config{
		ClientID: clientID,
		Endpoint: oauth2.Endpoint{
			DeviceAuthURL: "https://" + domain + "/oauth/device/code",
			TokenURL:      "https://" + domain + "/oauth/token",
			AuthStyle:     oauth2.AuthStyleInParams,
		},
	}

	refreshed, err := cfg.TokenSource(ctx, &oauth2.Token{RefreshToken: creds.RefreshToken}).Token()
	var retrieveErr *oauth2.RetrieveError
	if errors.As(err, &retrieveErr) && retrieveErr.ErrorCode == "invalid_grant" {
		return "", "", errors.New("session expired or revoked; run `lfx auth login` to log in again")
	}
	if err != nil {
		return "", "", idpError("refresh access token", err)
	}

	refreshToken := refreshed.RefreshToken
	if refreshToken == "" {
		// Auth0 may not rotate the refresh token on every exchange; keep
		// the existing one in that case.
		refreshToken = creds.RefreshToken
	}
	if err := store.SaveCredentials(credstore.Credentials{
		RefreshToken:      refreshToken,
		AccessToken:       refreshed.AccessToken,
		AccessTokenExpiry: refreshed.Expiry,
	}); err != nil {
		return "", "", fmt.Errorf("save refreshed credentials: %w", err)
	}

	return refreshed.AccessToken, normalizeEnvironment(state.Environment), nil
}

func newAuthStatusCommand() *cli.Command {
	return &cli.Command{
		Name:  "status",
		Usage: "Show the current authentication status",
		Action: func(_ context.Context, cmd *cli.Command) error {
			return runAuthStatus(cmd, os.Stdout)
		},
	}
}

// errAuthStatusStateMismatch is returned by `lfx auth status` when stored
// credentials exist but the loaded device state belongs to a different
// credential backend. Scripts must not treat that as a successful match.
var errAuthStatusStateMismatch = errors.New("stored login state does not belong to this credential backend")

// runAuthStatus implements `lfx auth status`. Credentials and device state
// are loaded for the invocation's selected backend; mismatched state is
// reported without presenting the other backend's environment as this
// login's, and the command exits non-zero.
func runAuthStatus(cmd *cli.Command, w io.Writer) error {
	store, creds, found, err := loadStoredCredentials(cmd)
	if err != nil {
		return err
	}
	if !found {
		_, err := fmt.Fprintln(w, "Not logged in.")
		return err
	}

	state, err := store.LoadDeviceState()
	if err != nil && !errors.Is(err, credstore.ErrNotFound) {
		return fmt.Errorf("load device state: %w", err)
	}

	return writeAuthStatus(w, cmd, creds, state, err)
}

// writeAuthStatus renders `lfx auth status` for an already-loaded
// credential set. stateErr is the result of LoadDeviceState
// (nil, credstore.ErrNotFound, or a real error already handled by the
// caller). When state is missing or does not match this invocation, the
// other backend's environment, audience, IdP domain, and pinned backend
// are omitted and Environment is reported as unknown.
func writeAuthStatus(w io.Writer, cmd *cli.Command, creds credstore.Credentials, state credstore.DeviceState, stateErr error) error {
	backend := "system backend"
	if cmd.Bool(insecureStorageFlagName) {
		backend = "plain file (--insecure-storage)"
	}

	if _, err := fmt.Fprintln(w, "Logged in."); err != nil {
		return err
	}

	stateFound := stateErr == nil
	mismatched := stateFound && !stateMatchesInvocation(state, cmd)
	if mismatched {
		if _, err := fmt.Fprintf(
			w,
			"  Note: stored login state belongs to %s, not this credential backend; "+
				"environment metadata for these credentials is unknown. Run `lfx auth login` to refresh it.\n",
			stateMismatchReason(state, cmd),
		); err != nil {
			return err
		}
	}

	if mismatched || !stateFound {
		if _, err := fmt.Fprintf(w, "  %-22s %s\n", "Environment:", "unknown"); err != nil {
			return err
		}
	} else {
		if state.Environment != "" {
			env := normalizeEnvironment(state.Environment)
			if _, err := fmt.Fprintf(w, "  %-22s %s\n", "Environment:", env); err != nil {
				return err
			}
			if audience, err := defaultAudienceForEnvironment(env); err == nil {
				if _, err := fmt.Fprintf(w, "  %-22s %s\n", "Audience:", audience); err != nil {
					return err
				}
			}
		}
		if state.IDPDomain != "" {
			if _, err := fmt.Fprintf(w, "  %-22s %s\n", "IdP domain:", state.IDPDomain); err != nil {
				return err
			}
		}
	}

	if _, err := fmt.Fprintf(w, "  %-22s %s\n", "Credential backend:", backend); err != nil {
		return err
	}
	if !mismatched && stateFound && state.Backend != "" {
		if _, err := fmt.Fprintf(w, "  %-22s %s\n", "Pinned backend:", state.Backend); err != nil {
			return err
		}
	}
	if creds.ValidAccessToken() {
		if _, err := fmt.Fprintf(w, "  %-22s %s\n", "Access token expires:", creds.AccessTokenExpiry.Format(time.RFC3339)); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(w, "  %-22s %s\n", "Access token:", "expired or not cached (will refresh on next `lfx auth token`)"); err != nil {
			return err
		}
	}

	if mismatched {
		return fmt.Errorf("%w: belongs to %s", errAuthStatusStateMismatch, stateMismatchReason(state, cmd))
	}
	return nil
}

func newAuthLogoutCommand() *cli.Command {
	return &cli.Command{
		Name:  "logout",
		Usage: "Remove stored LFX platform credentials",
		Action: func(_ context.Context, cmd *cli.Command) error {
			store, err := credStoreFromCommand(cmd)
			if err != nil {
				return err
			}

			// Validate any pinned backend/insecure-storage state before
			// the destructive DeleteCredentials call below -- otherwise
			// omitting a pinned --backend could still auto-detect and
			// delete (or no-op on) a different backend than the one the
			// credentials actually live in, while still reporting
			// success. Mirrors the guard newAuthTokenCommand applies via
			// loadDeviceStateForBackend before trusting cached creds.
			//
			// This guard only applies when the invocation is
			// auto-detecting its backend (no --backend value and
			// --insecure-storage not effectively true). An explicit
			// selection unambiguously names the store
			// credStoreFromCommand already opened, so a pinned-state
			// mismatch there just means the loaded device state
			// describes a different, untouched backend -- safe to
			// delete this backend's credentials without also clearing
			// that state.
			// Checking the effective values (rather than cmd.IsSet)
			// matters: --backend= or --insecure-storage=false are
			// indistinguishable from omitting the flag entirely and
			// still resolve to auto-detection, so they must not bypass
			// this guard.
			explicitBackend := cmd.String(backendFlagName) != "" || cmd.Bool(insecureStorageFlagName)

			state, err := store.LoadDeviceState()
			stateFound := true
			switch {
			case errors.Is(err, credstore.ErrNotFound):
				stateFound = false
			case err != nil:
				return fmt.Errorf("load device state: %w", err)
			}
			stateMatches := !stateFound || stateMatchesInvocation(state, cmd)
			if !stateMatches && !explicitBackend {
				return fmt.Errorf(
					"stored login belongs to %s; refusing to delete credentials from a different backend",
					stateMismatchReason(state, cmd),
				)
			}

			if err := store.DeleteCredentials(); err != nil {
				return fmt.Errorf("delete credentials: %w", err)
			}

			// Only clear device state when it actually describes this
			// invocation's backend; otherwise it belongs to a different,
			// still-populated backend and must be left alone.
			if stateFound && stateMatches {
				if err := store.DeleteDeviceState(); err != nil {
					return fmt.Errorf("delete device state: %w", err)
				}
			}

			fmt.Println("Logged out.")
			return nil
		},
	}
}

// newAuthBackendsCommand builds `lfx auth backends`, which lists the system
// credential-store backends compiled into this binary for the current OS
// (see credstore.AvailableBackends), in the priority order `lfx auth login`
// would try them. It does not attempt to open any backend, so a listed
// backend may still turn out to be unusable at runtime (e.g. no D-Bus
// session for Secret Service, `pass` not initialized).
func newAuthBackendsCommand() *cli.Command {
	return &cli.Command{
		Name:  "backends",
		Usage: "List the system credential-store backends available on this OS",
		Action: func(_ context.Context, _ *cli.Command) error {
			backends := credstore.AvailableBackends()
			if len(backends) == 0 {
				fmt.Println("No system credential-store backends are available on this OS; `lfx auth login` requires --insecure-storage.")
				return nil
			}

			fmt.Println("Available credential-store backends, in the order `lfx auth login` tries them:")
			for _, b := range backends {
				fmt.Printf("  %-15s %s\n", b.Name, b.DisplayName)
			}
			return nil
		},
	}
}

// newAuthEnvironmentsCommand builds `lfx auth environments`, which lists
// every canonical --env value accepted by `lfx auth login`, along with
// its aliases and default API audience. Kept out of --env's own usage
// text (and out of the main help listing, aside from the command itself)
// to keep that terser; full detail lives here for anyone who needs to
// look it up.
func newAuthEnvironmentsCommand() *cli.Command {
	return &cli.Command{
		Name:  "environments",
		Usage: "List --env values accepted by `lfx auth login`, including aliases and default audiences",
		Action: func(_ context.Context, _ *cli.Command) error {
			fmt.Println("Accepted --env values:")
			for _, env := range []authEnvironment{envProduction, envStaging, envDevelopment} {
				line := "  " + string(env)
				if aliases := environmentAliases(env); len(aliases) > 0 {
					line += fmt.Sprintf(" (aliases: %s)", strings.Join(aliases, ", "))
				}
				fmt.Println(line)
				fmt.Printf("      default audience: %s\n", defaultAudiences[env])
			}
			return nil
		},
	}
}

// lfidClaimsNamespace prefixes the custom LFID claims Auth0 adds to the ID
// token, namely username. Distinct from the shorter "http://lfx.dev/claims"
// LFX claims namespace used elsewhere.
const lfidClaimsNamespace = "https://sso.linuxfoundation.org/claims/"

// identityFromIDToken extracts a human-readable identity from an unverified
// decode of the ID token's JWT payload, for a friendly "Logged in as ..."
// message; the access token (verified server-side on every API call) is the
// actual credential. LFX usernames (the custom claim above) are the
// conventional identifier; email is included alongside it when present, and
// email or subject alone are used as fallbacks if the custom claim is
// unexpectedly missing.
func identityFromIDToken(idToken string) string {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return ""
	}

	payload, err := base64URLDecode(parts[1])
	if err != nil {
		return ""
	}

	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}

	username, _ := claims[lfidClaimsNamespace+"username"].(string)
	email, _ := claims["email"].(string)
	sub, _ := claims["sub"].(string)

	switch {
	case username != "" && email != "":
		return fmt.Sprintf("%s (%s)", username, email)
	case username != "":
		return username
	case email != "":
		return fmt.Sprintf("%s (no username)", email)
	default:
		return sub
	}
}

// base64URLDecode decodes a base64url-encoded JWT segment, tolerating the
// missing padding that JWTs conventionally omit.
func base64URLDecode(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(s)
}

// printDeviceCodeInstructions displays untrusted IdP fields safely, retaining
// manual instructions when automatic browser opening is refused or fails.
func printDeviceCodeInstructions(w io.Writer, resp *oauth2.DeviceAuthResponse, web bool) error {
	if _, err := fmt.Fprintf(w, "First copy your one-time code: %s\n", terminalSafeText(resp.UserCode)); err != nil {
		return err
	}
	// VerificationURIComplete is optional per RFC 8628 §3.2.
	verificationURI := resp.VerificationURIComplete
	if verificationURI == "" {
		verificationURI = resp.VerificationURI
	}
	displayURI := terminalSafeText(verificationURI)
	if web {
		if _, err := fmt.Fprintf(w, "Opening %s in your browser...\n", displayURI); err != nil {
			return err
		}
		if err := openBrowser(verificationURI); err != nil {
			if _, writeErr := fmt.Fprintf(w, "Couldn't open browser automatically: %v\n", err); writeErr != nil {
				return writeErr
			}
			_, writeErr := fmt.Fprintf(w, "Please visit: %s\n", displayURI)
			return writeErr
		}
	} else {
		_, err := fmt.Fprintf(w, "Then visit: %s\n", displayURI)
		return err
	}
	return nil
}

// terminalSafeText escapes control characters rather than letting IdP-supplied
// values execute terminal escape sequences or forge additional output lines.
func terminalSafeText(s string) string {
	if strings.ContainsFunc(s, unicode.IsControl) {
		return strconv.QuoteToASCII(s)
	}
	return s
}

// maxIDPErrorTextBytes caps how much of an identity provider's error code
// or description an error message shows, since both are server-supplied.
const maxIDPErrorTextBytes = 200

// idpError prefixes an error from an oauth2 device-code or token request.
// An *oauth2.RetrieveError is replaced rather than wrapped: when the
// response has no `error` code, its Error method embeds the raw response
// body after a newline, so a hostile IdP could forge output lines or inject
// escape sequences. The replacement message holds only the HTTP status code
// and, when present, the error code and description, truncated and escaped.
func idpError(prefix string, err error) error {
	var retrieveErr *oauth2.RetrieveError
	if !errors.As(err, &retrieveErr) {
		return fmt.Errorf("%s: %w", prefix, err)
	}
	msg := fmt.Sprintf("%s: identity provider returned HTTP %d", prefix, retrieveErr.Response.StatusCode)
	if retrieveErr.ErrorCode != "" {
		msg += ": " + idpErrorText(retrieveErr.ErrorCode)
		if retrieveErr.ErrorDescription != "" {
			msg += ": " + idpErrorText(retrieveErr.ErrorDescription)
		}
	}
	return errors.New(msg)
}

// idpErrorText truncates s to maxIDPErrorTextBytes without splitting a
// UTF-8 sequence, then escapes it with terminalSafeText. Invalid UTF-8 is
// quoted too: a form-encoded response can decode to raw bytes such as 0x9b
// (an 8-bit CSI), which terminalSafeText's control-rune check does not see.
func idpErrorText(s string) string {
	if len(s) > maxIDPErrorTextBytes {
		n := maxIDPErrorTextBytes
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	if !utf8.ValidString(s) {
		return strconv.QuoteToASCII(s)
	}
	return terminalSafeText(s)
}

// validateBrowserURL restricts OS launchers to absolute HTTPS URLs. These
// launchers also accept local files and custom schemes, so exec.Command alone
// is not sufficient to make an untrusted verification URI safe to launch.
func validateBrowserURL(uri string) error {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Opaque != "" || strings.ContainsFunc(uri, unicode.IsControl) {
		return errors.New("refusing to open verification URI: expected an absolute HTTPS URL with a hostname")
	}
	return nil
}

// openBrowser opens a validated HTTPS URL in the user's default browser,
// following the per-OS conventions used by tools like `gh`.
func openBrowser(uri string) error {
	if err := validateBrowserURL(uri); err != nil {
		return err
	}
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", uri).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", uri).Start()
	default:
		return exec.Command("xdg-open", uri).Start()
	}
}
