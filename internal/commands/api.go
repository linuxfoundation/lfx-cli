// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package commands implements the lfx CLI subcommands.
package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/urfave/cli/v3"
)

// Flag names for the `api` command.
const (
	apiMethodFlagName   = "method"
	apiHeaderFlagName   = "header"
	apiInputFlagName    = "input"
	apiFieldFlagName    = "field"
	apiRawFieldFlagName = "raw-field"
	apiQueryFlagName    = "query"
)

// maxAPIResponseBodyBytes caps how much of a --query response body `lfx api`
// buffers in memory, since gjson needs the whole body and an unbounded read
// could otherwise exhaust memory on a huge or misbehaving response.
const maxAPIResponseBodyBytes = 64 << 20 // 64 MiB

// apiAllowedMethods enumerates the HTTP methods `lfx api` accepts via
// --method. PATCH is supported for interim wrapper services, though LFX v2
// APIs generally favor PUT with ETag/If-Match concurrency control.
var apiAllowedMethods = map[string]bool{
	http.MethodGet:    true,
	http.MethodPost:   true,
	http.MethodPut:    true,
	http.MethodPatch:  true,
	http.MethodDelete: true,
}

// NewAPICommand builds the `lfx api` command for making raw authenticated
// calls against LFX platform APIs.
func NewAPICommand() *cli.Command {
	return &cli.Command{
		Name:      "api",
		Usage:     "Make an authenticated call to an LFX platform API endpoint",
		ArgsUsage: "<path>",
		// Deliver each -H/--field/--raw-field occurrence as exactly one
		// element. urfave/cli otherwise splits slice flag values on ","
		// (with no escape), so a single value such as
		// --raw-field 'note=a,role=admin' would silently become two body
		// fields (or -H 'X: a,Authorization: z' two headers). This must
		// be set on this command rather than the root: urfave/cli applies
		// the separator config of the command parsing the flag and does
		// not inherit it from parents.
		DisableSliceFlagSeparator: true,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    apiMethodFlagName,
				Aliases: []string{"X"},
				Usage:   "HTTP method: GET, POST, PUT, PATCH, or DELETE (default: GET, or POST if a body is explicitly supplied)",
				Value:   http.MethodGet,
			},
			&cli.StringSliceFlag{
				Name:    apiHeaderFlagName,
				Aliases: []string{"H"},
				Usage:   "Add an additional request header as 'key:value' (repeatable)",
			},
			&cli.StringFlag{
				Name:  apiInputFlagName,
				Usage: "Read the request body from a file, or '-' for stdin (Content-Type defaults to application/json for POST/PUT/PATCH unless overridden with -H)",
			},
			&cli.StringSliceFlag{
				Name:    apiFieldFlagName,
				Aliases: []string{"F"},
				Usage:   "Add a typed JSON body field as 'key=value' (repeatable)",
			},
			&cli.StringSliceFlag{
				Name:  apiRawFieldFlagName,
				Usage: "Add a string JSON body field as 'key=value' (repeatable)",
			},
			&cli.StringFlag{
				Name:    apiQueryFlagName,
				Aliases: []string{"q"},
				Usage:   "Filter the response body through a gjson expression before output",
			},
		},
		Action: runAPI,
	}
}

func runAPI(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Len() != 1 {
		return errors.New("usage: lfx api <path>")
	}
	path := cmd.Args().First()

	method := strings.ToUpper(cmd.String(apiMethodFlagName))
	if !cmd.IsSet(apiMethodFlagName) && apiHasExplicitBody(cmd) {
		// No --method was passed, but the caller explicitly supplied a
		// body via --field/--raw-field/--input; a GET request wouldn't
		// carry it anywhere useful. Auto-promote to POST, matching the
		// conventional default `gh api` and `curl` both use when a body
		// is present. This never triggers for a body implicitly picked
		// up from piped stdin with no explicit body flag, since that's
		// not a clear enough signal of intent to override the GET
		// default.
		method = http.MethodPost
	}
	if !apiAllowedMethods[method] {
		return fmt.Errorf("invalid --%s %q (must be one of GET, POST, PUT, PATCH, DELETE)", apiMethodFlagName, method)
	}

	token, baseURL, err := resolveAuthenticatedBaseURL(ctx, cmd)
	if err != nil {
		return err
	}

	body, contentType, err := apiRequestBody(cmd)
	if err != nil {
		return err
	}

	endpoint, err := apiJoinURL(baseURL, path)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for _, h := range cmd.StringSlice(apiHeaderFlagName) {
		key, value, ok := strings.Cut(h, ":")
		if !ok {
			return fmt.Errorf("invalid --%s %q (expected 'key:value')", apiHeaderFlagName, h)
		}
		// Header.Set (rather than Add) is deliberate: it lets a
		// repeated -H for the same key (e.g. an explicit
		// "Authorization:" or "Content-Type:") cleanly override the
		// value set above, at the cost of not accumulating multiple
		// values for the same header name the way curl/gh api do.
		req.Header.Set(strings.TrimSpace(key), strings.TrimSpace(value))
	}
	if len(body) > 0 && req.Header.Get("Content-Type") == "" && (method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch) {
		// LFX platform APIs are overwhelmingly JSON, so default to that
		// for any POST/PUT/PATCH body unless the caller set Content-Type
		// explicitly (via --field/--raw-field, which already produce
		// JSON and set this above, or via -H, handled just above).
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := newNoRedirectHTTPClient().Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if query := cmd.String(apiQueryFlagName); query != "" {
		// --query needs the whole body in memory to run gjson against
		// it, so buffer and filter before writing.
		respBody, err := readLimitedBody(resp.Body, maxAPIResponseBodyBytes)
		if err != nil {
			return fmt.Errorf("read response body: %w", err)
		}
		if err := writeQueryOutput(respBody, query); err != nil {
			return err
		}
	} else {
		// Stream the body straight through rather than buffering it
		// all in memory first, since this command explicitly supports
		// redirecting its output for large or binary responses.
		if err := writeResponseOutput(resp.Body, true); err != nil {
			return err
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Use cli.Exit's message (rather than writing directly to
		// stderr) so main's generic `Error: <err>` handling only emits
		// one diagnostic line instead of two.
		return cli.Exit(fmt.Sprintf("HTTP %d", resp.StatusCode), 1)
	}

	return nil
}

// writeQueryOutput writes the result of a gjson query over body to stdout.
// Output is written verbatim with no added trailing newline, matching
// `gh api -q`, so a scalar result can be captured cleanly by a shell
// command substitution. On a terminal, control characters in the result
// (which gjson decodes from JSON escapes such as \u001b) are escaped; see
// writeResponseOutput.
func writeQueryOutput(body []byte, query string) error {
	output := gjson.GetBytes(body, query).String()
	return writeResponseOutput(strings.NewReader(output), false)
}

// apiHasExplicitBody reports whether cmd was given an explicit
// body-supplying flag (--input, --field, or --raw-field), as opposed to a
// body implicitly picked up from piped stdin with none of those flags set.
// Used to decide whether the default --method should be promoted from GET;
// see runAPI.
func apiHasExplicitBody(cmd *cli.Command) bool {
	return cmd.IsSet(apiInputFlagName) ||
		len(cmd.StringSlice(apiFieldFlagName)) > 0 ||
		len(cmd.StringSlice(apiRawFieldFlagName)) > 0
}

// apiRequestBody constructs the request body and its Content-Type from the
// command's --input, --field, and --raw-field flags (mutually exclusive:
// --input vs. --field/--raw-field), falling back to stdin when none are
// passed and stdin is piped (non-TTY).
func apiRequestBody(cmd *cli.Command) (body []byte, contentType string, err error) {
	inputSet := cmd.IsSet(apiInputFlagName)
	input := cmd.String(apiInputFlagName)
	fields := cmd.StringSlice(apiFieldFlagName)
	rawFields := cmd.StringSlice(apiRawFieldFlagName)

	if inputSet && (len(fields) > 0 || len(rawFields) > 0) {
		return nil, "", fmt.Errorf("--%s cannot be combined with --%s or --%s", apiInputFlagName, apiFieldFlagName, apiRawFieldFlagName)
	}

	if inputSet {
		if input == "" {
			return nil, "", fmt.Errorf("--%s was set to an empty value; omit the flag to read the body from stdin instead", apiInputFlagName)
		}
		if input == "-" {
			data, err := io.ReadAll(os.Stdin)
			if err != nil {
				return nil, "", fmt.Errorf("read stdin: %w", err)
			}
			return data, "", nil
		}
		data, err := os.ReadFile(input)
		if err != nil {
			return nil, "", fmt.Errorf("read --%s file: %w", apiInputFlagName, err)
		}
		return data, "", nil
	}

	if len(fields) > 0 || len(rawFields) > 0 {
		obj := make(map[string]any, len(fields)+len(rawFields))
		for _, f := range fields {
			key, value, ok := strings.Cut(f, "=")
			if !ok {
				return nil, "", fmt.Errorf("invalid --%s %q (expected 'key=value')", apiFieldFlagName, f)
			}
			obj[key] = coerceFieldValue(value)
		}
		for _, f := range rawFields {
			key, value, ok := strings.Cut(f, "=")
			if !ok {
				return nil, "", fmt.Errorf("invalid --%s %q (expected 'key=value')", apiRawFieldFlagName, f)
			}
			obj[key] = value
		}
		data, err := json.Marshal(obj)
		if err != nil {
			return nil, "", fmt.Errorf("build JSON body: %w", err)
		}
		return data, "application/json", nil
	}

	stat, err := os.Stdin.Stat()
	if err != nil {
		return nil, "", fmt.Errorf("stat stdin: %w", err)
	}
	if stat.Mode()&os.ModeCharDevice == 0 {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return nil, "", fmt.Errorf("read stdin: %w", err)
		}
		return data, "", nil
	}

	return nil, "", nil
}

// jsonNumberPattern matches valid JSON number syntax (RFC 8259), which is
// stricter than Go's strconv.ParseFloat: it rejects "NaN", "Inf", and
// hexadecimal floats (e.g. "0x1p2"), all of which ParseFloat accepts but
// which are not valid JSON numbers and would otherwise either fail
// json.Marshal outright or silently coerce a value the user likely meant
// as a literal string.
var jsonNumberPattern = regexp.MustCompile(`^-?(0|[1-9]\d*)(\.\d+)?([eE][+-]?\d+)?$`)

// coerceFieldValue applies gh-style type coercion to a --field value:
// "true"/"false" become booleans, "null" becomes nil, and values matching
// JSON number syntax become json.Number (preserving the original digits
// verbatim in the request body, rather than round-tripping through
// float64 and silently losing precision for integers beyond 2^53).
// Everything else stays a string.
func coerceFieldValue(value string) any {
	switch value {
	case "true":
		return true
	case "false":
		return false
	case "null":
		return nil
	}
	if jsonNumberPattern.MatchString(value) {
		return json.Number(value)
	}
	return value
}

// readLimitedBody reads r up to max bytes, returning a distinct error if the
// body is larger than that instead of silently truncating it. A plain
// io.LimitReader would return a truncated-but-valid-looking read with no
// error at the limit, which can surface downstream as a confusing decode
// failure instead of identifying the client-side size limit as the cause.
func readLimitedBody(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response body exceeds %d byte limit", limit)
	}
	return body, nil
}

// resolveAuthenticatedBaseURL resolves the access token and logged-in
// environment via `lfx auth`, then returns the token alongside the
// environment's compiled-in default API base URL, after checking that the
// base URL meets apiRequireHTTPS's transport requirements. Used by both
// `lfx api` and every Goa-backed service command, since they share the same
// authentication and base-URL resolution.
func resolveAuthenticatedBaseURL(ctx context.Context, cmd *cli.Command) (token, baseURL string, err error) {
	token, env, err := resolveAccessToken(ctx, cmd)
	if err != nil {
		return "", "", err
	}
	baseURL, err = defaultAudienceForEnvironment(env)
	if err != nil {
		return "", "", err
	}
	if err := apiRequireHTTPS(baseURL); err != nil {
		return "", "", err
	}
	return token, baseURL, nil
}

// apiJoinURL joins base and path into a single URL, ensuring exactly one
// slash separates them. path is passed through unmodified (aside from a
// leading-slash trim) rather than parsed/re-escaped: base is already
// trusted (env's compiled-in default audience; see
// defaultAudienceForEnvironment), and path is meant to be sent verbatim,
// including its query string, exactly as the caller wrote it -- a
// URL-parsing round trip risks subtly rewriting it (see the query string
// and escaped-slash regressions caught in review).
func apiJoinURL(base, path string) (string, error) {
	if base == "" {
		return "", errors.New("empty base URL")
	}
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(path, "/"), nil
}

// newNoRedirectHTTPClient returns an HTTP client that does not follow
// redirects. http.DefaultClient can preserve the Authorization header
// across a same-host redirect even when it downgrades from HTTPS to HTTP,
// which would bypass apiRequireHTTPS and leak the bearer token, so a 3xx
// response is instead returned to the caller like any other status.
func newNoRedirectHTTPClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// apiRequireHTTPS rejects base URLs that would send the bearer token over
// a non-HTTPS connection, since the request's Authorization header is
// otherwise transmitted in cleartext. Loopback hosts are exempted as a
// low-risk allowance for local mock servers during development.
func apiRequireHTTPS(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid base URL %q: %w", rawURL, err)
	}
	if strings.EqualFold(parsed.Scheme, "https") {
		return nil
	}
	switch parsed.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return nil
	}
	return fmt.Errorf("refusing to send credentials to non-HTTPS URL %q (use an https:// URL, or localhost/127.0.0.1 for local debugging)", rawURL)
}
