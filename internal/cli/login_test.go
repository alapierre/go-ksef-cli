package cli

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go-ksef-cli/internal/app"

	"github.com/alecthomas/kong"
	"github.com/zalando/go-keyring"
)

type loginTransport func(*http.Request) (*http.Response, error)

func (f loginTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Synthetic 36-character reference for the mocked KSeF authentication response.
const authReference = "20260101-SO-0000000000-0000000000-00"

func TestCertificateLogin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test signer uses a POSIX shell")
	}
	const nip = "5260250274"
	const signer = `#!/bin/sh
set -eu
[ "$1" = keystore ]
[ "$2" = -c ]
[ "${3##*/}" = nowy.crt ]
[ "$4" = -k ]
[ "${5##*/}" = nowy.key ]
[ "$SIG_PIN" = "test password" ]
grep -q '<Nip>5260250274</Nip>' "$6"
grep -q '<SubjectIdentifierType>certificateSubject</SubjectIdentifierType>' "$6"
printf '<signed/>' > "${6%.xml}.signed.xml"
`
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("KSEF_TOKEN", "unrelated-token")
	t.Setenv("KSEF_KEY_PASSWORD", "test password")
	t.Setenv("KSEF_RAW", "false")
	t.Setenv("KSEF_PRINT_SESSION_TOKEN", "false")
	if err := os.WriteFile("godss", []byte(signer), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"nowy.crt", "nowy.key"} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name                 string
		flags                []string
		status               int
		wantClose, wantStore bool
	}{
		{"test only", []string{"--no-store"}, 200, true, false},
		{"return usable token", []string{"--no-store", "--raw"}, 200, false, false},
		{"print both tokens", []string{"--no-store", "--print-session-token"}, 200, false, false},
		{"save session", nil, 200, false, true},
		{"rejected", []string{"--no-store"}, 415, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			keyring.MockInit()
			if tc.wantStore {
				if err := app.InitEncryption(); err != nil {
					t.Fatal(err)
				}
			}
			// A stale session without a usable key must not affect certificate login.
			session := filepath.Join(home, ".go-ksef-cli", "DEMO", ".session_token_"+nip)
			if err := os.MkdirAll(filepath.Dir(session), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(session, []byte("previous"), 0600); err != nil {
				t.Fatal(err)
			}
			mockCertificateLogin(t, tc.status, tc.wantClose)
			args := []string{"--env", "DEMO", "login", "cert", "-i", nip, "--cert", "nowy.crt", "--key", "nowy.key"}
			output, err := runLogin(t, append(args, tc.flags...))
			if tc.status == 415 {
				if err == nil || !strings.Contains(err.Error(), authReference) || !strings.Contains(err.Error(), "415") {
					t.Fatalf("expected rejection with reference, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			switch {
			case slices.Contains(tc.flags, "--raw"):
				if output != "cert-session\n" {
					t.Fatalf("unexpected raw output %q", output)
				}
			case slices.Contains(tc.flags, "--print-session-token"):
				if !strings.Contains(output, "cert-session") || !strings.Contains(output, "cert-refresh") {
					t.Fatalf("missing tokens in %q", output)
				}
			default:
				if strings.Contains(output, "cert-session") || strings.Contains(output, "cert-refresh") ||
					strings.Contains(output, "login successful") != (tc.status == 200) {
					t.Fatalf("unexpected output %q", output)
				}
			}
			if tc.wantStore {
				tokens, err := app.LoadSessionToken("DEMO", nip)
				if err != nil || tokens.AccessToken.Token != "cert-session" || tokens.RefreshToken.Token != "cert-refresh" {
					t.Fatalf("session was not saved correctly: %v", err)
				}
			} else if data, err := os.ReadFile(session); err != nil || string(data) != "previous" {
				t.Fatal("previous session changed")
			}
		})
	}
}

func runLogin(t *testing.T, args []string) (string, error) {
	t.Helper()
	var cli CLI
	parser, err := kong.New(&cli, kong.Bind(&cli.Config))
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := parser.Parse(args)
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = stdout; out.Close() }()
	err = ctx.Run()
	output, readErr := os.ReadFile(out.Name())
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(output), err
}

func mockCertificateLogin(t *testing.T, status int, wantClose bool) {
	t.Helper()
	steps := []struct {
		method, path, bearer string
		code                 int
		body                 string
	}{
		{"POST", "/v2/auth/challenge", "", 200, `{"challenge":"20250514-CR-226FB7B000-3ACF9BE4C0-10","timestamp":"2026-07-01T12:00:00Z","timestampMs":1782907200000,"clientIp":"127.0.0.1"}`},
		{"POST", "/v2/auth/xades-signature", "", 202, `{"referenceNumber":"` + authReference + `","authenticationToken":{"token":"pending","validUntil":"2027-01-01T00:00:00Z"}}`},
		{"GET", "/v2/auth/" + authReference, "Bearer pending", 200, fmt.Sprintf(`{"startDate":"2026-07-01T00:00:00Z","authenticationMethod":"QualifiedSignature","authenticationMethodInfo":{"category":"XadesSignature","code":"QualifiedSignature","displayName":"Signature"},"status":{"code":%d,"description":"test"}}`, status)},
		{"POST", "/v2/auth/token/redeem", "Bearer pending", 200, `{"accessToken":{"token":"cert-session","validUntil":"2027-01-01T00:00:00Z"},"refreshToken":{"token":"cert-refresh","validUntil":"2027-02-01T00:00:00Z"}}`},
		{"DELETE", "/v2/auth/sessions/current", "Bearer cert-session", 204, ""},
	}
	if status != 200 {
		steps = steps[:3]
	} else if !wantClose {
		steps = steps[:4]
	}
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = loginTransport(func(r *http.Request) (*http.Response, error) {
		if len(steps) == 0 {
			t.Fatalf("unexpected request %s", r.URL)
		}
		s := steps[0]
		steps = steps[1:]
		if r.URL.Host != "api-demo.ksef.mf.gov.pl" || r.Method != s.method || r.URL.Path != s.path || r.Header.Get("Authorization") != s.bearer {
			t.Fatalf("unexpected request or credentials: %s %s", r.Method, r.URL)
		}
		if s.path == "/v2/auth/xades-signature" {
			if body, err := io.ReadAll(r.Body); err != nil || string(body) != "<signed/>" {
				t.Fatal("expected signed authentication request")
			}
		}
		return &http.Response{StatusCode: s.code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(s.body))}, nil
	})

	t.Cleanup(func() {
		if len(steps) != 0 {
			t.Errorf("missing request %s", steps[0].path)
		}
	})
}
